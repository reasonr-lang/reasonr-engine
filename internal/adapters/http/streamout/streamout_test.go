package streamout_test

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/streamout"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
)

const model = `value Row
  name string
  rides int
  note string?
  vip bool
`

func rowType(t *testing.T) (*reasonr.Schema, *reasonr.TypeInfo) {
	t.Helper()
	mod, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(model)}}, "m")
	if err != nil {
		t.Fatal(err)
	}
	m, err := mod.Build(reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := m.Schema()
	return s, s.Lookup("Row")
}

// write answers a request with the rows n times over: Ann's with a note
// that needs escaping, Bob's without.
func write(t *testing.T, r *http.Request, n int) (*httptest.ResponseRecorder, error) {
	t.Helper()
	s, row := rowType(t)
	w := httptest.NewRecorder()
	x, err := streamout.New(w, r, "report", row, codecs.JSONOf(s, codecs.Options{}))
	if err != nil {
		return w, err
	}
	if x.Started() {
		t.Fatal("started before the first item")
	}
	a := reasonr.NewArena()
	for range n {
		for _, item := range []reasonr.Value{
			a.Record(0, a.String("Ann"), reasonr.Int(3), a.String(`a <b> & "c"`), reasonr.Bool(true)).Value(),
			a.Record(0, a.String("Bob"), reasonr.Int(1), reasonr.None, reasonr.Bool(false)).Value(),
		} {
			if err := x.Sink(a, item); err != nil {
				t.Fatal(err)
			}
		}
	}
	x.Close()
	return w, nil
}

// TestFormats: a stream's items as NDJSON by default, CSV or XLSX by the
// format or the Accept header, each with its headers; an unknown format
// refused.
func TestFormats(t *testing.T) {
	w, _ := write(t, httptest.NewRequest("GET", "/q", nil), 1)
	if w.Header().Get("Content-Type") != "application/x-ndjson" ||
		w.Body.String() != "{\"name\":\"Ann\",\"rides\":3,\"note\":\"a <b> & \\\"c\\\"\",\"vip\":true}\n{\"name\":\"Bob\",\"rides\":1,\"note\":null,\"vip\":false}\n" {
		t.Fatalf("ndjson: %s %q", w.Header(), w.Body.String())
	}

	r := httptest.NewRequest("GET", "/q", nil)
	r.Header.Set("Accept", "text/csv")
	w, _ = write(t, r, 1)
	if w.Header().Get("Content-Disposition") != `attachment; filename="report.csv"` ||
		w.Body.String() != "name,rides,note,vip\nAnn,3,\"a <b> & \"\"c\"\"\",true\nBob,1,,false\n" {
		t.Fatalf("csv: %s %q", w.Header(), w.Body.String())
	}

	r = httptest.NewRequest("GET", "/q", nil)
	r.Header.Set("Accept", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w, _ = write(t, r, 1)
	z, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("xlsx: %v", err)
	}
	var sheet string
	for _, f := range z.File {
		if f.Name == "xl/worksheets/sheet1.xml" {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			sheet = string(b)
		}
	}
	for _, want := range []string{`<row r="1">`, `<t>name</t>`, `<c t="n"><v>3</v></c>`, `<t>a &lt;b&gt; &amp; &quot;c&quot;</t>`, `<row r="3">`, `</sheetData></worksheet>`} {
		if !strings.Contains(sheet, want) {
			t.Fatalf("the sheet has no %s:\n%s", want, sheet)
		}
	}

	if _, err := write(t, httptest.NewRequest("GET", "/q?format=pdf", nil), 1); !errors.Is(err, streamout.ErrFormat) {
		t.Fatalf("an unknown format: %v", err)
	}
	// An empty CSV is its header.
	w, _ = write(t, httptest.NewRequest("GET", "/q?format=csv", nil), 0)
	if w.Body.String() != "name,rides,note,vip\n" {
		t.Fatalf("an empty csv: %q", w.Body.String())
	}
	// Many items go out a chunk at a time.
	w, _ = write(t, httptest.NewRequest("GET", "/q", nil), 300)
	if n := strings.Count(w.Body.String(), "\n"); n != 600 || !w.Flushed {
		t.Fatalf("a long stream: %d lines, flushed %v", n, w.Flushed)
	}
}

// TestFail: an NDJSON answer under way ends with the error's line; a file
// is aborted, so a part is never taken for the whole.
func TestFail(t *testing.T) {
	s, row := rowType(t)
	w := httptest.NewRecorder()
	x, _ := streamout.New(w, httptest.NewRequest("GET", "/q", nil), "report", row, codecs.JSONOf(s, codecs.Options{}))
	x.Fail(errors.New("the store went away"))
	if w.Body.String() != "{\"error\":\"the store went away\"}\n" {
		t.Fatalf("ndjson: %q", w.Body.String())
	}
	x, _ = streamout.New(httptest.NewRecorder(), httptest.NewRequest("GET", "/q?format=csv", nil), "report", row, codecs.JSONOf(s, codecs.Options{}))
	defer func() {
		if r := recover(); r != http.ErrAbortHandler {
			t.Fatalf("a file's failure: %v", r)
		}
	}()
	x.Fail(errors.New("the store went away"))
}
