package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/host"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestTraces (compiler plan 0048, O4): a call with an app's traceparent
// continues its trace through the command's spans and the effect
// stream's deliveries, exported by OTLP; a call of a tenant without a
// switch and without a sampled parent is not traced.
func TestTraces(t *testing.T) {
	var mu sync.Mutex
	spans := map[string][]map[string]any{} // by trace
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Spans []map[string]any `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/traces" || json.Unmarshal(b, &body) != nil {
			http.Error(w, "bad", 400)
			return
		}
		mu.Lock()
		for _, rs := range body.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					id, _ := s["traceId"].(string)
					spans[id] = append(spans[id], s)
				}
			}
		}
		mu.Unlock()
	}))
	defer collector.Close()
	cfg := filepath.Join(t.TempDir(), "engine.yaml")
	if err := os.WriteFile(cfg, []byte(`
stores:
  main: { type: memory }
ingress:
  - { type: http, listen: "127.0.0.1:0" }
tenants:
  default: {}
telemetry:
  traces: { type: otlp, endpoint: "`+collector.URL+`", sample: "0" }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		done <- runWith(ctx, []string{"--config", cfg, "--model", testmodels.Dir("taxi"), "--test"}, io.Discard, io.Discard,
			func(e *host.Engine) { e.Listeners[0].(*httpapi.Listener).Listen = ln })
	}()
	defer func() { cancel(); <-done }()
	post := func(path, traceparent, body string) int {
		t.Helper()
		for range 100 {
			req, _ := http.NewRequest("POST", base+path, strings.NewReader(body))
			req.Header.Set("Authorization", "Test role=admin")
			if traceparent != "" {
				req.Header.Set("traceparent", traceparent)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			resp.Body.Close()
			return resp.StatusCode
		}
		t.Fatal("the server does not answer")
		return 0
	}
	car := `{"driverName":"John","driverCar":{"plate":"A001AA77","model":"Kia Rio","carClass":"economy"}}`
	const trace = "0af7651916cd43dd8448eb211c80319c"
	if code := post("/api/Driver/00000000-0000-4000-8000-0000000000d1/Register", "00-"+trace+"-b7ad6b7169203331-01", car); code != 200 {
		t.Fatalf("Register: %d", code)
	}
	if code := post("/api/Driver/00000000-0000-4000-8000-0000000000d2/Register", "", strings.Replace(car, "A001", "A002", 1)); code != 200 {
		t.Fatalf("Register without a trace: %d", code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		got := spans[trace]
		n := len(spans)
		mu.Unlock()
		names := map[string]map[string]any{}
		for _, s := range got {
			names[s["name"].(string)] = s
		}
		root, run, commit := names["Dispatch.Driver.Register"], names["run"], names["commit"]
		var deliver map[string]any
		for name, s := range names {
			if strings.HasPrefix(name, "deliver ") {
				deliver = s
			}
		}
		if root != nil && run != nil && commit != nil && deliver != nil {
			if root["parentSpanId"] != "b7ad6b7169203331" || run["parentSpanId"] != root["spanId"] || commit["parentSpanId"] != root["spanId"] ||
				deliver["parentSpanId"] != commit["spanId"] {
				t.Fatalf("the spans' parents: %v", got)
			}
			if n != 1 {
				t.Fatalf("a call without a switch or a sampled parent is traced: %d traces", n)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the spans of the trace: %v", names)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
