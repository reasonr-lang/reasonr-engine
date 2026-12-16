package httpapi

import (
	"archive/zip"
	"bufio"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	reasonr "github.com/tycheg/reasonr-compiler"
	"github.com/tycheg/reasonr-engine/kind"
	"github.com/tycheg/reasonr-engine/port"
)

// A query that answers stream<T> (compiler plan 0047) sends its items as
// the store reads the groups: NDJSON by default, CSV or XLSX for a
// download (?format=csv|xlsx or the Accept header). The answer is written
// a chunk at a time: when the client reads slowly the writes block, the
// engine stops reading the store, and the database's answer waits in its
// connection — the engine's memory stays the same however long the stream.

// streamFlush is how many items go out before the answer is flushed.
const streamFlush = 256

// streamFormat is the stream's format a request asks for.
func streamFormat(r *http.Request) string {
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

func (s *Server) stream(w http.ResponseWriter, r *http.Request, c *call, tenant port.Tenant, caller reasonr.Caller, a *reasonr.Arena,
	sc, schema *reasonr.Schema, ti *reasonr.TypeInfo, mi *reasonr.MethodInfo, args reasonr.Record, after port.Position) {
	row := sc.Type(mi.Result.Ref)
	if row == nil {
		http.NotFound(w, r)
		return
	}
	fields := make([]string, len(row.Fields))
	for i, f := range row.Fields {
		fields[i] = f.Name
	}
	format := streamFormat(r)
	bw := bufio.NewWriterSize(w, 64<<10)
	var out itemWriter
	switch format {
	case "ndjson":
		w.Header().Set("Content-Type", "application/x-ndjson")
		out = &ndjsonWriter{w: bw}
	case "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+mi.Name+`.csv"`)
		out = &csvWriter{w: csv.NewWriter(bw), fields: fields}
	case "xlsx":
		w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
		w.Header().Set("Content-Disposition", `attachment; filename="`+mi.Name+`.xlsx"`)
		xw, err := newXLSX(bw, fields)
		if err != nil {
			s.fail(w, r, c, err)
			return
		}
		out = xw
	default:
		invalid(w, "format", "enum")
		return
	}
	vals := s.values(sc, nil, tenant)
	rc := http.NewResponseController(w)
	started, n := false, 0
	sink := func(ia *reasonr.Arena, item reasonr.Value) error {
		if !started {
			started = true
			w.WriteHeader(http.StatusOK)
		}
		elems := ia.Elems(item)
		values := make([]json.RawMessage, len(row.Fields))
		for i, f := range row.Fields {
			if i >= len(elems) {
				break
			}
			b, err := vals.Append(nil, ia, f.Type, elems[i])
			if err != nil {
				return err
			}
			values[i] = b
		}
		if err := out.item(fields, values); err != nil {
			return err
		}
		if n++; n%streamFlush == 0 {
			if err := bw.Flush(); err != nil {
				return err
			}
			return rc.Flush()
		}
		return nil
	}
	res, err := s.x.Query(r.Context(), &kind.QueryRequest{Tenant: tenant, After: after, Schema: schema,
		Call: reasonr.QueryCall{Type: ti.Ref, Query: mi.Ref, Args: args, Arena: a, Caller: caller, Stream: sink}})
	if err == nil && len(res.Errors) > 0 && !started {
		defer res.Release()
		s.rejected(w, r, c, sc, res.Arena, res.Errors)
		return
	}
	if res != nil {
		defer res.Release()
	}
	if err != nil {
		if !started {
			s.failCommand(w, r, c, err)
			return
		}
		// The answer is under way: it ends without its end, so the client
		// does not take a part for the whole.
		if format == "ndjson" {
			fmt.Fprintf(bw, "{\"error\":%q}\n", err.Error())
			_ = bw.Flush()
			return
		}
		panic(http.ErrAbortHandler)
	}
	if !started {
		w.WriteHeader(http.StatusOK)
	}
	if err := out.close(); err == nil {
		_ = bw.Flush()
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
