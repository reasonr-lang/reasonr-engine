package httpapi_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// A stopping server drains (compiler plan 0046, Z1): /readyz answers 503
// at once, so that a balancer takes the process out, while the API still
// serves until the drain ends; then the server closes.
func TestDrain(t *testing.T) {
	m := taxi(t)
	programs := kernel.NewPrograms()
	programs.Set(port.DefaultTenant, m)
	store := memory.NewStore(programs)
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: memory.NewHub(false),
		Clock: memory.NewClock(memory.DefaultNow)})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	l := &httpapi.Listener{Options: httpapi.Options{AllPublic: true, Drain: 400 * time.Millisecond}, Listen: ln}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- l.Serve(ctx, k, ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: programs}}})
	}()
	get := func(path string) (int, bool, error) {
		req, _ := http.NewRequest("GET", base+path, nil)
		req.Header.Set("Authorization", as("Customer", c1))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, false, err
		}
		defer resp.Body.Close()
		_, _ = io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Close, nil
	}
	for i := 0; ; i++ {
		if code, _, err := get("/readyz"); err == nil && code == 200 {
			break
		} else if i == 100 {
			t.Fatalf("not ready: %d %v", code, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	time.Sleep(50 * time.Millisecond)
	if code, _, err := get("/readyz"); err != nil || code != 503 {
		t.Fatalf("/readyz while draining: %d %v, want 503", code, err)
	}
	if code, closed, err := get("/api/Order/Card?orderId=" + c1); err != nil || code == 0 || code >= 500 || !closed {
		t.Fatalf("a request while draining: %d closed=%v %v, want it served with Connection: close", code, closed, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not close after the drain")
	}
	if _, _, err := get("/readyz"); err == nil {
		t.Fatal("the server answers after it closed")
	}
}
