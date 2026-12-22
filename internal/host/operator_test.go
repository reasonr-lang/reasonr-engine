package host_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/host"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

const operatorModel = `role admin

aggregate Note
  id uuid
  text string
  size int

  @mcp(hidden)
  command(admin) Write(body string)
    written(body: body)

  event written(body string)
    text = body
    size = size + 1

@nocorrect
aggregate Ledger
  id uuid
  sum int

  @mcp(hidden)
  command(admin) Add(n int)
    added(n: n)

  event added(n int)
    sum = sum + n
`

// TestOperatorTools: a record corrected by its history's _corrected event
// (compiler plan 0051, G3), which a later fold applies; a type marked
// @nocorrect refused; an operator's search; a command sent as a role,
// named the operator's in its history.
func TestOperatorTools(t *testing.T) {
	mod, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(operatorModel)}}, "m")
	if err != nil {
		t.Fatal(err)
	}
	m, err := mod.Build(reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p := kernel.NewPrograms()
	p.Set(port.DefaultTenant, m)
	e, err := build(t, "stores:\n  main: { type: memory }\nstate: main\nevents: main\n", p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()
	const note = "11111111-1111-1111-1111-111111111111"
	call := func(target, args string) string {
		t.Helper()
		out, err := e.CallAs(ctx, host.CallOptions{Tenant: port.DefaultTenant, Roles: []string{"admin"}, Target: target, Args: args, Operator: "ann"})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := call("Note:"+note+".Write", `{"body":"draft"}`); !strings.Contains(out, "accepted") {
		t.Fatalf("Write: %s", out)
	}
	if _, err := e.Correct(ctx, host.CorrectOptions{Tenant: port.DefaultTenant, Type: "Note", ID: note, Set: map[string]string{"text": "final"},
		Reason: "a typo", Operator: "ann"}); err != nil {
		t.Fatal(err)
	}
	rows, err := e.QueryRows(ctx, port.DefaultTenant, `[Note].where(text == "final").limit(5)`, "ann")
	if err != nil || len(rows) != 1 || !strings.Contains(rows[0], `"size":1`) {
		t.Fatalf("the search: %v %v", rows, err)
	}
	// The history folds to the corrected record, the later events on it.
	call("Note:"+note+".Write", `{"body":"final, again"}`)
	s := m.Schema()
	ti := s.Lookup("Note")
	reader := e.Store.(kind.EventReader)
	a := reasonr.NewArena()
	id := reasonr.ID(ti.Ref, reasonr.UUID([16]byte{0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11}))
	evs, err := reader.EntityEvents(ctx, port.DefaultTenant, a, ti.Ref, id, 0, true)
	if err != nil || len(evs) != 3 || ti.Methods[evs[1].Event.Name].Name != reasonr.CorrectedEvent {
		t.Fatalf("the history: %d %v", len(evs), err)
	}
	events := []reasonr.Event{evs[0].Event, evs[1].Event}
	st, err := m.Fold(ctx, a, a, ti.Ref, id, events)
	if err != nil || a.Text(a.Elems(st.Value())[0]) != "final" || a.Elems(st.Value())[1].Int() != 1 {
		t.Fatalf("the folded record: %v %v", a.Format(st.Value()), err)
	}
	if _, err := e.Correct(ctx, host.CorrectOptions{Tenant: port.DefaultTenant, Type: "Ledger", ID: note, Set: map[string]string{"sum": "5"},
		Reason: "no", Operator: "ann"}); err == nil || !strings.Contains(err.Error(), "@nocorrect") {
		t.Errorf("a @nocorrect type corrected: %v", err)
	}
}

// TestUsageReport: the parts of the program that ran are flushed to the
// store (compiler plan 0051, G6); in the window a part that never ran is
// unused, one younger than the window too young to tell.
func TestUsageReport(t *testing.T) {
	mod, err := reasonr.LoadFS(fstest.MapFS{"m.rr": {Data: []byte(operatorModel)}}, "m")
	if err != nil {
		t.Fatal(err)
	}
	m, err := mod.Build(reasonr.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p := kernel.NewPrograms()
	p.Set(port.DefaultTenant, m)
	e, err := build(t, "stores:\n  main: { type: memory }\nstate: main\n", p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()
	m.EnableUsage()
	if _, err := e.CallAs(ctx, host.CallOptions{Tenant: port.DefaultTenant, Roles: []string{"admin"}, Target: "Note:11111111-1111-1111-1111-111111111111.Write",
		Args: `{"body":"x"}`, Operator: "ann"}); err != nil {
		t.Fatal(err)
	}
	if err := e.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	rep, err := e.Usage(ctx, port.DefaultTenant, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	has := func(us []reasonr.UsageUnit, name string) bool {
		for _, u := range us {
			if u.Name == name {
				return true
			}
		}
		return false
	}
	if has(rep.Unused, "Note.Write") || has(rep.Young, "Note.Write") || !has(rep.Young, "Ledger.Add") {
		t.Fatalf("today: %+v", rep)
	}
	// The program has run for the whole window: what never ran is unused.
	us := e.Store.(port.UsageStore)
	units, _ := json.Marshal(m.EnableUsage().Units())
	if err := us.PutUsageBits(ctx, m.ProgramHash(), time.Now().AddDate(0, 0, -29), units, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if rep, err = e.Usage(ctx, port.DefaultTenant, 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if !has(rep.Unused, "Ledger.Add") || !has(rep.Unused, "Ledger.added") || has(rep.Unused, "Note.Write") {
		t.Fatalf("after a month: %+v", rep)
	}
}
