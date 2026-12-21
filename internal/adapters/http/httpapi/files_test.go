package httpapi_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/files"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/filelink"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestFiles: an upload gives a token a command takes; the kernel replaces
// the token's metadata with the stored ones and rejects an unknown file and
// another caller's upload; a query gives a file the signed link to its
// content, which serves it without credentials, and a file passed back with
// its link is taken (compiler plan 0028).
func TestFiles(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("files"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	programs := kernel.NewPrograms()
	programs.Set(port.DefaultTenant, m)
	store := memory.NewStore(programs)
	fs := files.NewMemory()
	links := filelink.New([]byte("secret"))
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Clock: memory.NewClock(memory.DefaultNow), Files: fs, FileLinks: links})
	if err != nil {
		t.Fatal(err)
	}
	s := httpapi.New(k, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}}, httpapi.Options{AllPublic: true, Files: fs, FileLinks: links})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	who := "Test role=admin"
	do := func(method, path, ctype, body string) (int, string) {
		t.Helper()
		r, _ := http.NewRequestWithContext(context.Background(), method, srv.URL+path, strings.NewReader(body))
		if who != "" {
			r.Header.Set("Authorization", who)
		}
		if ctype != "" {
			r.Header.Set("Content-Type", ctype)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	code, body := do("POST", "/api/files?name=license.jpg", "image/jpeg", "JPEGDATA")
	if code != http.StatusCreated {
		t.Fatalf("upload: %d %s", code, body)
	}
	var up struct{ File, ID string }
	_ = json.Unmarshal([]byte(body), &up)
	// A client claims another size: the stored metadata win.
	forged := strings.Replace(up.File, "|8|", "|1|", 1)
	d1 := "00000000-0000-0000-0000-0000000000d1"
	if code, body := do("POST", "/api/Driver/"+d1+"/Upload", "application/json", `{"doc":`+strconvQuote(forged)+`}`); code != 200 {
		t.Fatalf("Upload: %d %s", code, body)
	}
	_, view := do("GET", "/api/Driver/License?driverId="+d1, "", "")
	if !strings.Contains(view, `"size":"8"`) && !strings.Contains(view, `"size":8`) {
		t.Fatalf("License: %s", view)
	}
	if code, body := do("POST", "/api/Driver/"+d1+"/Upload", "application/json", `{"doc":"ffffffffffffffffffffffffffffffff|image/png|1|x.png"}`); !strings.Contains(body, "invalidArgument") {
		t.Fatalf("an unknown file: %d %s", code, body)
	}
	// Files in a list are checked one by one.
	if code, body := do("POST", "/api/Driver/"+d1+"/AddPhotos", "application/json", `{"more":[`+strconvQuote(forged)+`]}`); code != 200 {
		t.Fatalf("AddPhotos: %d %s", code, body)
	}
	if _, view := do("GET", "/api/Driver/License?driverId="+d1, "", ""); !strings.Contains(view, `"photos":[{"id":"`+up.ID+`","name":"license.jpg","media":"image/jpeg","size":8,"url":"/api/files/`+up.ID+`?`) {
		t.Fatalf("photos: %s", view)
	}
	if code, body := do("POST", "/api/Driver/"+d1+"/AddPhotos", "application/json", `{"more":[`+strconvQuote(forged)+`,"ffffffffffffffffffffffffffffffff|image/png|1|x.png"]}`); !strings.Contains(body, "invalidArgument") {
		t.Fatalf("an unknown file in a list: %d %s", code, body)
	}
	// The id alone reads nothing; the link the query gave reads the
	// content, without credentials.
	if code, got := do("GET", "/api/files/"+up.ID, "", ""); code != http.StatusForbidden {
		t.Fatalf("a download by id: %d %q", code, got)
	}
	var shown struct {
		License struct{ URL string } `json:"license"`
		Photos  []json.RawMessage    `json:"photos"`
	}
	_, view = do("GET", "/api/Driver/License?driverId="+d1, "", "")
	if err := json.Unmarshal([]byte(view), &shown); err != nil || shown.License.URL == "" {
		t.Fatalf("a file without its link: %s %v", view, err)
	}
	who = ""
	if code, got := do("GET", shown.License.URL, "", ""); code != 200 || got != "JPEGDATA" {
		t.Fatalf("a download by the link: %d %q", code, got)
	}
	// Another caller may not pass the upload by its token, but may pass the
	// file the query showed them, with its link.
	who = "Test role=admin, role=clerk" // another caller
	d2 := "00000000-0000-0000-0000-0000000000d2"
	if code, body := do("POST", "/api/Driver/"+d2+"/Upload", "application/json", `{"doc":`+strconvQuote(up.File)+`}`); !strings.Contains(body, "invalidArgument") {
		t.Fatalf("another caller's upload: %d %s", code, body)
	}
	if code, body := do("POST", "/api/Driver/"+d2+"/AddPhotos", "application/json", `{"more":[`+string(shown.Photos[0])+`]}`); code != 200 {
		t.Fatalf("a shown file passed back: %d %s", code, body)
	}
	if _, view := do("GET", "/api/Driver/License?driverId="+d2, "", ""); !strings.Contains(view, `"photos":[{"id":"`+up.ID+`","name":"license.jpg"`) {
		t.Fatalf("the shown file's id is kept without its signature: %s", view)
	}
}

// TestFileLimits: an upload for a parameter or a field (?for=…) takes its
// @file limits — the kind by the header and by the content, the largest
// size — and the command checks the stored file by them (plan 0049).
func TestFileLimits(t *testing.T) {
	m, err := reasonr.Build(testmodels.Dir("files"), reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	programs := kernel.NewPrograms()
	programs.Set(port.DefaultTenant, m)
	store := memory.NewStore(programs)
	fs := files.NewMemory()
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Clock: memory.NewClock(memory.DefaultNow), Files: fs})
	if err != nil {
		t.Fatal(err)
	}
	s := httpapi.New(k, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}}, httpapi.Options{AllPublic: true, Files: fs})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	do := func(method, path, ctype, body string) (int, string) {
		t.Helper()
		r, _ := http.NewRequestWithContext(context.Background(), method, srv.URL+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Test role=admin")
		r.Header.Set("Content-Type", ctype)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	png := "\x89PNG\r\n\x1a\n" + strings.Repeat("x", 100)
	if code, body := do("POST", "/api/files?name=a.png&for=Driver.SetAvatar.picture", "image/png", png); code != http.StatusCreated {
		t.Fatalf("an image for the parameter: %d %s", code, body)
	}
	if code, body := do("POST", "/api/files?name=a.pdf&for=Driver.SetAvatar.picture", "application/pdf", "%PDF-1.7 x"); code != http.StatusUnsupportedMediaType {
		t.Fatalf("a pdf for an image: %d %s", code, body)
	}
	if code, body := do("POST", "/api/files?name=a.png&for=Driver.avatar", "image/png", "%PDF-1.7 x"); code != http.StatusUnsupportedMediaType {
		t.Fatalf("a pdf claimed an image: %d %s", code, body)
	}
	if code, body := do("POST", "/api/files?name=big.png&for=Driver.SetAvatar.picture", "image/png", png+strings.Repeat("x", 1<<20)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over the parameter's max: %d %s", code, body)
	}
	if code, body := do("POST", "/api/files?name=a.png&for=Driver.nothing", "image/png", png); code != http.StatusBadRequest {
		t.Fatalf("for names no file: %d %s", code, body)
	}
	// Uploaded without for, the command checks the stored file.
	code, body := do("POST", "/api/files?name=a.pdf", "application/pdf", "%PDF-1.7 x")
	if code != http.StatusCreated {
		t.Fatalf("upload: %d %s", code, body)
	}
	var up struct{ File string }
	_ = json.Unmarshal([]byte(body), &up)
	d1 := "00000000-0000-0000-0000-0000000000d1"
	if code, body := do("POST", "/api/Driver/"+d1+"/SetAvatar", "application/json", `{"picture":`+strconvQuote(up.File)+`}`); !strings.Contains(body, "invalidArgument") || !strings.Contains(body, "limits") {
		t.Fatalf("a pdf as an avatar: %d %s", code, body)
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
