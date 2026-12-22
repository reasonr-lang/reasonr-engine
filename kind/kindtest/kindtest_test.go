package kindtest_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memrows"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/kind/kindtest"
	"github.com/reasonr-lang/reasonr-engine/port"
	_ "github.com/reasonr-lang/reasonr-engine/server" // the reasonrd the server helpers run
)

// TestExecutorHistories: one history of calls gives the same answers on the
// stateless engine over one memory store, over tenants placed in a store of
// their own, and through two entry points of one engine — the suite an
// engine kind compares itself with.
func TestExecutorHistories(t *testing.T) {
	m := kindtest.Machine(t)
	want := kindtest.ExecutorHistory(t, kindtest.Start(t, "engine: stateless\n", m).Executor)
	if len(want) == 0 {
		t.Fatal("an empty history")
	}
	apart := kindtest.Start(t, "engine: stateless\nstores:\n  main: { type: memory }\n  big: { type: memory }\nstate: main\nevents: main\n"+
		"main_stores: [big]\ntenants:\n  default: { main: big }\n", m)
	kindtest.CompareHistories(t, want, kindtest.ExecutorHistory(t, apart.Executor))
	one := kindtest.Start(t, "engine: stateless\n", m)
	kindtest.CompareHistories(t, want, kindtest.ExecutorHistory(t, one.Executor, one.Executor))
	one.Stop()
	one.Stop() // a repeated stop does nothing
}

// TestModelTests: the tests of a model run on the stores a backend makes,
// here the rows layer over a row store in memory.
func TestModelTests(t *testing.T) {
	m, err := reasonr.Build(kindtest.ModelDir("bank"), reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	kms := kindtest.MemoryKMS()
	tests, failed, text, err := kindtest.RunModelTests(context.Background(), m, func(c kind.Catalog) kindtest.Backend {
		s := kindtest.Rows(memrows.New(), c, kms)
		sc, err := c.Schema(port.DefaultTenant)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.EnsureSchema(context.Background(), "base", sc, []port.Tenant{port.DefaultTenant}); err != nil {
			t.Fatal(err)
		}
		return s
	})
	if err != nil || tests == 0 || failed > 0 {
		t.Fatalf("%d tests, %d failed, %v:\n%s", tests, failed, err, text)
	}
	if tests, failed, _, err := kindtest.RunModelTests(context.Background(), m, func(c kind.Catalog) kindtest.Backend { return kindtest.MemoryStore(c) }); err != nil || tests == 0 || failed > 0 {
		t.Fatalf("on memory: %d tests, %d failed, %v", tests, failed, err)
	}
}

// loop is an in-process link between instances.
type loop struct {
	mu   sync.Mutex
	subs []func([]byte)
}

type end struct{ l *loop }

func (e end) Send(_ context.Context, msg []byte) error {
	e.l.mu.Lock()
	subs := append([]func([]byte){}, e.l.subs...)
	e.l.mu.Unlock()
	for _, s := range subs {
		s(msg)
	}
	return nil
}

func (e end) Listen(_ context.Context, deliver func([]byte)) error {
	e.l.mu.Lock()
	e.l.subs = append(e.l.subs, deliver)
	e.l.mu.Unlock()
	return nil
}

func (end) Close() error { return nil }

// TestLinkHub: the engine's hub over a link passes the hub suite a link
// adapter runs.
func TestLinkHub(t *testing.T) {
	kindtest.RunHub(t, func(*testing.T) kind.NotificationHub { return kindtest.LinkHub(end{&loop{}}) })
}

// TestHostAndClock: the host a kind's parts are built with, the suites'
// clock and kernel.
func TestHostAndClock(t *testing.T) {
	if h := kindtest.NewHost(t); h == nil {
		t.Fatal("no host")
	}
	c := kindtest.NewClock(kindtest.StartTime)
	if !c.Now(port.DefaultTenant).Equal(kindtest.StartTime) {
		t.Fatalf("the clock: %v", c.Now(port.DefaultTenant))
	}
	p := kindtest.NewPrograms()
	p.Set(port.DefaultTenant, kindtest.Machine(t))
	if _, err := kindtest.NewKernel(kind.KernelConfig{Programs: p, Store: kindtest.MemoryStore(p)}); err != nil {
		t.Fatal(err)
	}
}

// TestServer: the helpers of a kind's server tests — a reasonrd test
// server, the model's scenarios on it, a configuration opened as reasonrd
// opens it, a model that publishes to the bus, tokens.
func TestServer(t *testing.T) {
	dir := kindtest.ModelDir("bank")
	base, stop := kindtest.StartServer(t, "--model", dir, "--test")
	kindtest.Scenarios(t, base, dir, "")
	if code, body := kindtest.Call(t, base, "GET", "/healthz", "", ""); code != 200 {
		t.Fatalf("/healthz: %d %s", code, body)
	}
	stop()

	cfg := filepath.Join(t.TempDir(), "engine.yaml")
	if err := os.WriteFile(cfg, []byte("stores:\n  main: { type: memory }\nstate: main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := kindtest.OpenConfig(cfg, dir); err != nil {
		t.Fatal(err)
	}
	if err := kindtest.OpenConfig(cfg+".none", dir); err == nil {
		t.Fatal("a configuration that is not there")
	}
	if pub := kindtest.PublishedModel(t, "bank", "Accounts.Account"); pub == "" {
		t.Fatal("no published model")
	}
	if addr, err := kindtest.FreeAddr(); err != nil || addr == "" {
		t.Fatalf("FreeAddr: %q %v", addr, err)
	}
	tok, err := kindtest.SignToken(map[string]any{"sub": "u1"}, []byte("secret"))
	if err != nil || tok == "" {
		t.Fatalf("SignToken: %v", err)
	}
	v := kindtest.NewTokenVerifier(base+"/.well-known/jwks.json", "reasonr", "Bank")
	if _, err := v.Verify(t.Context(), "Bearer "+tok); err == nil {
		t.Fatal("a token the engine did not sign")
	}
	if _, _, err := kindtest.DialWebSocket(t.Context(), "ws"+strings.TrimPrefix(base, "http")+"/nowhere", nil); err == nil {
		t.Fatal("a WebSocket to a stopped server")
	}

	var out, errOut kindtest.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan struct{}, 1)
	done := make(chan int, 1)
	go func() {
		done <- kindtest.Serve(t, ctx, []string{"--model", dir, "--test", "--listen", "127.0.0.1:0"}, &out, &errOut, func() { ready <- struct{}{} })
	}()
	<-ready
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("Serve: %d %s", code, errOut.String())
	}
}

// closer counts its closes.
type closer struct{ n *int }

func (c closer) Close() error { *c.n++; return nil }

// TestHostAPI: the host a kind is built on gives the engine's
// configuration, its stores, a kernel over them, the metrics, in-memory
// stores and coordinators, the rollout and a local master key.
func TestHostAPI(t *testing.T) {
	closed := 0
	t.Run("host", func(t *testing.T) {
		h := kindtest.NewHost(t)
		if h.Config().Engine != "stateless" || h.Settings() != h.Config().Settings || !h.Test() || h.Log() == nil {
			t.Fatalf("the configuration: %+v", h.Config())
		}
		h.Counter("reasonr_commands_total").Add(1)
		h.Gauge("reasonr_query_live_subscribers").Set(1)
		h.Histogram("reasonr_command_seconds").Observe(0.1)
		if h.Models() == nil && h.Programs() == nil {
			t.Fatal("no models, no programs")
		}
		if h.Store("main") == nil || h.State() == nil || h.Hub() == nil {
			t.Fatalf("the stores: %v %v %v", h.Store("main"), h.State(), h.Hub())
		}
		_ = h.Timers()
		if _, all := h.TimerTenants(); all {
			t.Fatal("test mode runs the timers of every tenant")
		}
		if h.Coordinator() == nil || h.NewCoordinator() == nil || len(h.MainStores()) == 0 {
			t.Fatal("no coordinators or main stores")
		}
		h.OnRequests(func() {})
		p := h.NewPrograms()
		p.Set(port.DefaultTenant, kindtest.Machine(t))
		kc := h.KernelConfig()
		kc.Programs, kc.Store = p, h.NewMemoryStore(p, kind.MemoryOptions{})
		if _, err := h.NewKernel(kc); err != nil {
			t.Fatal(err)
		}
		if f := h.NewFeatures(nil); f == nil {
			t.Fatal("no rollout")
		}
		key := []byte("0123456789abcdef0123456789abcdef")
		k1, err := h.LocalKMS(key, strings.NewReader(strings.Repeat("n", 64)))
		if err != nil {
			t.Fatal(err)
		}
		k2, _ := h.LocalKMS(key, strings.NewReader(strings.Repeat("n", 64)))
		w1, _ := k1.Wrap(t.Context(), "t1", []byte("k"))
		w2, _ := k2.Wrap(t.Context(), "t1", []byte("k"))
		if string(w1) != string(w2) {
			t.Fatal("a deterministic rand gives other nonces")
		}
		if _, err := h.LocalKMS([]byte("short"), nil); err == nil {
			t.Fatal("a short master key")
		}
		h.AddCloser(closer{&closed})
	})
	if closed != 1 {
		t.Fatalf("the closer closed %d times with the engine", closed)
	}
}
