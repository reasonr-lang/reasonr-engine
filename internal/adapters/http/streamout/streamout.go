// Package streamout writes a query's stream<T> (compiler plan 0047) as
// its items come: NDJSON by default, CSV or XLSX for a download
// (?format=csv|xlsx or the Accept header). The answer is written a chunk at
// a time: when the client reads slowly the writes block, the engine stops
// reading the store, and the database's answer waits in its connection —
// the engine's memory stays the same however long the stream. The model API
// and the apps' screens both answer with it.
package streamout

import (
	"archive/zip"
	"bufio"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
)

// flushEvery is how many items go out before the answer is flushed.
const flushEvery = 256

// ErrFormat is a format the request asks for that no writer has.
var ErrFormat = errors.New("streamout: unknown format")

// Format is the stream's format a request asks for.
func Format(r *http.Request) string {
	if f := r.URL.Query().Get("format"); f != "" {
		return f
	}
	switch accept := r.Header.Get("Accept"); {
	case strings.Contains(accept, "text/csv"):
		return "csv"
	case strings.Contains(accept, "spreadsheetml"):
		return "xlsx"
	}
	return "ndjson"
}

// itemWriter writes a stream's items in a format.
type itemWriter interface {
	item(fields []string, values []json.RawMessage) error
	close() error
}

// Writer is a stream's answer under way.
type Writer struct {
	w       http.ResponseWriter
	bw      *bufio.Writer
	rc      *http.ResponseController
	out     itemWriter
	format  string
	headers [][2]string // set when the answer starts: an error before it is no file
	row     *reasonr.TypeInfo
	fields  []string
	vals    *codecs.Values
	started bool
	n       int
}

// New prepares the answer of a query named name whose items are rows of
// type row, in the format the request asks for; nothing is written yet.
// It returns ErrFormat for a format it does not know.
func New(w http.ResponseWriter, r *http.Request, name string, row *reasonr.TypeInfo, vals *codecs.Values) (*Writer, error) {
	fields := make([]string, len(row.Fields))
	for i, f := range row.Fields {
		fields[i] = f.Name
	}
	x := &Writer{w: w, bw: bufio.NewWriterSize(w, 64<<10), rc: http.NewResponseController(w), format: Format(r), row: row, fields: fields, vals: vals}
	switch x.format {
	case "ndjson":
		x.headers = [][2]string{{"Content-Type", "application/x-ndjson"}}
		x.out = &ndjsonWriter{w: x.bw}
	case "csv":
		x.headers = [][2]string{{"Content-Type", "text/csv; charset=utf-8"}, {"Content-Disposition", `attachment; filename="` + name + `.csv"`}}
		x.out = &csvWriter{w: csv.NewWriter(x.bw), fields: fields}
	case "xlsx":
		x.headers = [][2]string{{"Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
			{"Content-Disposition", `attachment; filename="` + name + `.xlsx"`}}
		xw, err := newXLSX(x.bw, fields)
		if err != nil {
			return nil, err
		}
		x.out = xw
	default:
		return nil, ErrFormat
	}
	return x, nil
}

// start sends the answer's status and headers once.
func (x *Writer) start() {
	if x.started {
		return
	}
	x.started = true
	for _, h := range x.headers {
		x.w.Header().Set(h[0], h[1])
	}
	x.w.WriteHeader(http.StatusOK)
}

// Started reports whether the answer's status is sent: an error after it
// can no longer be a rejection.
func (x *Writer) Started() bool { return x.started }

// Sink is the query's stream sink: it writes an item.
func (x *Writer) Sink(ia *reasonr.Arena, item reasonr.Value) error {
	x.start()
	elems := ia.Elems(item)
	values := make([]json.RawMessage, len(x.row.Fields))
	for i, f := range x.row.Fields {
		if i >= len(elems) {
			break
		}
		b, err := x.vals.Append(nil, ia, f.Type, elems[i])
		if err != nil {
			return err
		}
		values[i] = b
	}
	if err := x.out.item(x.fields, values); err != nil {
		return err
	}
	if x.n++; x.n%flushEvery == 0 {
		if err := x.bw.Flush(); err != nil {
			return err
		}
		return x.rc.Flush()
	}
	return nil
}

// Fail ends an answer under way after an error: it ends without its end,
// so the client does not take a part for the whole.
func (x *Writer) Fail(err error) {
	if x.format == "ndjson" {
		fmt.Fprintf(x.bw, "{\"error\":%q}\n", err.Error())
		_ = x.bw.Flush()
		return
	}
	panic(http.ErrAbortHandler)
}

// Close ends the answer: an empty stream is an empty answer.
func (x *Writer) Close() {
	x.start()
	if err := x.out.close(); err == nil {
		_ = x.bw.Flush()
	}
}

type ndjsonWriter struct{ w io.Writer }

func (n *ndjsonWriter) item(fields []string, values []json.RawMessage) error {
	var b strings.Builder
	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(f)
		b.Write(k)
		b.WriteByte(':')
		if values[i] == nil {
			b.WriteString("null")
		} else {
			b.Write(values[i])
		}
	}
	b.WriteString("}\n")
	_, err := io.WriteString(n.w, b.String())
	return err
}

func (n *ndjsonWriter) close() error { return nil }

type csvWriter struct {
	w      *csv.Writer
	fields []string
	head   bool
}

func (c *csvWriter) item(fields []string, values []json.RawMessage) error {
	if !c.head {
		c.head = true
		if err := c.w.Write(fields); err != nil {
			return err
		}
	}
	rec := make([]string, len(values))
	for i, v := range values {
		rec[i] = cellText(v)
	}
	return c.w.Write(rec)
}

func (c *csvWriter) close() error {
	if !c.head {
		_ = c.w.Write(c.fields)
	}
	c.w.Flush()
	return c.w.Error()
}

// cellText is a JSON value as a cell's text: a string unquoted, none empty.
func cellText(v json.RawMessage) string {
	if v == nil || string(v) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(v, &s) == nil {
		return s
	}
	return string(v)
}

// xlsxWriter streams a workbook of one sheet: the zip's entries written in
// order, the sheet's rows as they come (inline strings, numbers as numbers).
type xlsxWriter struct {
	z     *zip.Writer
	sheet io.Writer
	row   int
}

func newXLSX(w io.Writer, fields []string) (*xlsxWriter, error) {
	z := zip.NewWriter(w)
	files := []struct{ name, body string }{
		{"[Content_Types].xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
			`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` +
			`<Default Extension="xml" ContentType="application/xml"/>` +
			`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
			`<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>` +
			`</Types>`},
		{"_rels/.rels", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
			`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>` +
			`</Relationships>`},
		{"xl/workbook.xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` +
			`<sheets><sheet name="Report" sheetId="1" r:id="rId1"/></sheets></workbook>`},
		{"xl/_rels/workbook.xml.rels", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
			`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>` +
			`</Relationships>`},
	}
	for _, f := range files {
		fw, err := z.Create(f.name)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(fw, f.body); err != nil {
			return nil, err
		}
	}
	sheet, err := z.Create("xl/worksheets/sheet1.xml")
	if err != nil {
		return nil, err
	}
	x := &xlsxWriter{z: z, sheet: sheet}
	if _, err := io.WriteString(sheet, `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`+
		`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`); err != nil {
		return nil, err
	}
	head := make([]json.RawMessage, len(fields))
	for i, f := range fields {
		head[i], _ = json.Marshal(f)
	}
	return x, x.item(fields, head)
}

func (x *xlsxWriter) item(_ []string, values []json.RawMessage) error {
	x.row++
	var b strings.Builder
	b.WriteString(`<row r="` + strconv.Itoa(x.row) + `">`)
	for _, v := range values {
		text := cellText(v)
		if v != nil && string(v) != "null" && len(v) > 0 && v[0] != '"' && v[0] != '{' && v[0] != '[' && v[0] != 't' && v[0] != 'f' {
			b.WriteString(`<c t="n"><v>` + xmlEscape(text) + `</v></c>`)
			continue
		}
		b.WriteString(`<c t="inlineStr"><is><t>` + xmlEscape(text) + `</t></is></c>`)
	}
	b.WriteString(`</row>`)
	_, err := io.WriteString(x.sheet, b.String())
	return err
}

func (x *xlsxWriter) close() error {
	if _, err := io.WriteString(x.sheet, `</sheetData></worksheet>`); err != nil {
		return err
	}
	return x.z.Close()
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}
