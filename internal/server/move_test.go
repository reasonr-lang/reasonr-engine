package server

import (
	"os"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memrows"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// withStore adds a shared store to the environment's stores and the lines
// extra at the end of its engine.yaml; it returns the configuration's text.
func (e *env) withStore(name, extra string) string {
	e.t.Helper()
	data, err := os.ReadFile(e.config)
	if err != nil {
		e.t.Fatal(err)
	}
	shared := e.name + "-" + name
	e.t.Cleanup(func() { sharedDelete(shared) })
	text := strings.Replace(string(data), "state: main", "  "+name+": { type: shared, name: \""+shared+"\" }\nstate: main", 1) + extra
	e.write(text)
	return text
}

func (e *env) write(text string) {
	e.t.Helper()
	if err := os.WriteFile(e.config, []byte(text), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func sharedDelete(name string) { shared.Delete(name) }

// other is the environment's store added by withStore.
func (e *env) other(name string) *memrows.Store {
	s, _ := shared.LoadOrStore(e.name+"-"+name, memrows.New())
	return s.(*memrows.Store)
}

// TestTenantMove: reasonrd tenant move copies a tenant into another main
// store while the engine serves it; once engine.yaml places it there its
// records are read from it, and --drop-old drops them from the one it left.
func TestTenantMove(t *testing.T) {
	e := newEnv(t, testmodels.Dir("bank"), servedBank)
	text := e.withStore("big", "main_stores: [big]\n")
	e.serving()
	const ann = "00000000-0000-4000-8000-0000000000a1"
	as := "Accounts.Client:" + ann
	e.ok("call", "--as", as, as+".Join", `{"clientName": "Ann"}`)
	e.events(1)
	has(t, e.ok("tenant", "move", "--tenant", "default", "--main", "big"), "tenants.default.main: big")
	e.write(strings.Replace(text, "  default: {}", "  default: { main: big }", 1))
	has(t, e.ok("call", "--as", as, "Accounts.Client.Profile"), `"fullName":"Ann"`)
	has(t, e.ok("tenant", "move", "--tenant", "default", "--drop-old", "main"), "rows dropped from main")
	has(t, e.ok("call", "--as", as, "Accounts.Client.Profile"), `"fullName":"Ann"`)

	e.fails(2, "reasonrd tenant move --config", "tenant")
	e.fails(2, "(--main store | --drop-old store)", "tenant", "move", "--tenant", "default")
	e.fails(1, "reasonrd tenant move:", "tenant", "move", "--tenant", "default", "--main", "nowhere")
}

// TestContextMove: reasonrd context move copies a bounded context into a
// main store of its own while the engine serves it; once engine.yaml
// places it there its records are read from it, and --drop-old drops them
// from the store it left.
func TestContextMove(t *testing.T) {
	e := newEnv(t, testmodels.Dir("taxi"), servedBank)
	text := e.withStore("own", "context_stores: [own]\n")
	e.serving()
	const d1 = "00000000-0000-4000-8000-0000000000d1"
	as := "Dispatch.Driver:" + d1
	e.ok("call", "--role", "admin", as+".Register", `{"driverName": "Dan", "driverCar": {"plate": "A1", "model": "Lada", "carClass": "economy"}}`)
	e.events(1)
	has(t, e.ok("context", "move", "--context", "Dispatch", "--main", "own"), "contexts.Dispatch.main: own")
	e.write(text + "contexts:\n  Dispatch: { main: own }\n")
	has(t, e.ok("call", "--as", as, "Dispatch.Driver.MyState"), `"status":"offline"`)
	has(t, e.ok("context", "move", "--context", "Dispatch", "--drop-old", "main"), "Dispatch's rows dropped from main")
	has(t, e.ok("call", "--as", as, "Dispatch.Driver.MyState"), `"status":"offline"`)

	e.fails(2, "reasonrd context move --config", "context")
	e.fails(2, "reasonrd context move --config", "context", "move", "--context", "Dispatch")
	e.fails(1, "reasonrd context move:", "context", "move", "--context", "Dispatch", "--main", "own")
}
