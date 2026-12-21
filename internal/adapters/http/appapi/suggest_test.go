package appapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"testing/fstest"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/appapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

const suggestModel = `role clerk
role geocoder

value Place
  label string

external(geocoder) Geocoder
  query Suggest(text string) list<Place>

aggregate Booking
  id uuid
  pickup string

  command(clerk) Book(address string)
    booked(at: address)

  event booked(at string)
    pickup = at

@title("Book")
screen BookRide
  Form([new Booking.Id].Book)
    address(SuggestInput(suggest: Geocoder.Suggest(text: text), key: label))

@title("Desk")
app(clerk) Desk
  Menu
    BookRide
`

// geocoder answers Geocoder.Suggest with one place, or fails.
type geocoder struct{ fail bool }

func (g geocoder) ExternalQuery(_ context.Context, _ port.Tenant, s *reasonr.Schema, a *reasonr.Arena, _ reasonr.TypeRef, _ reasonr.MethodRef, args reasonr.Record) (reasonr.Value, error) {
	if g.fail {
		return reasonr.None, errors.New("the geocoder is down")
	}
	place := s.Lookup("Place").Ref
	text := string(a.Data(a.Fields(args)[0]))
	return a.List(a.Record(place, a.String(text+", Austin")).Value()), nil
}

// TestSuggest: the app API proxies an external query that a SuggestInput
// binds (compiler plan 0026); a failure is unavailable(system), and the
// model API does not answer it.
func TestSuggest(t *testing.T) {
	m, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(suggestModel)}}, "m")
	if err != nil {
		t.Fatal(err)
	}
	mach, err := m.Build(reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	node := ""
	for _, n := range mach.UI().Screen("BookRide").Nodes[0].Children {
		if n.Field == "address" {
			node = strconv.Itoa(n.ID)
		}
	}
	for _, c := range []struct {
		name string
		ext  geocoder
		want string
	}{
		{"answered", geocoder{}, `"data":[{"label":"6th, Austin"}]`},
		{"unavailable", geocoder{fail: true}, `"unavailable"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			programs := kernel.NewPrograms()
			programs.Set(port.DefaultTenant, mach)
			store := memory.NewStore(programs)
			k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: memory.NewHub(false),
				Clock: memory.NewClock(memory.DefaultNow), External: c.ext})
			if err != nil {
				t.Fatal(err)
			}
			cat := catalog{mach.Schema(): mach}
			app := func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
				return appapi.New(x, deps, appapi.Options{Catalog: cat}).Handler()
			}
			s := httpapi.New(k, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}},
				httpapi.Options{AllPublic: true, Handlers: map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": app}})
			srv := httptest.NewServer(s.Handler())
			defer srv.Close()
			get := func(path string) (int, string) {
				req, _ := http.NewRequest("GET", srv.URL+path, nil)
				req.Header.Set("Authorization", "Test role=clerk")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(resp.Body)
				return resp.StatusCode, string(b)
			}
			code, body := get("/app/Desk/BookRide/" + node + "?param=suggest&args=" + url.QueryEscape(`{"text":"6th"}`))
			if !json.Valid([]byte(body)) || !contains(body, c.want) {
				t.Fatalf("suggest: %d %s, want %s", code, body, c.want)
			}
			if code, body := get("/api/Geocoder/Suggest?text=6th"); code == http.StatusOK {
				t.Fatalf("the model API answered an external query: %s", body)
			}
		})
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
