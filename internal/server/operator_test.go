package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// TestOperatorCommands: reasonrd call sends a command as an actor or as a
// role and answers as the API does, reasonrd query searches the records,
// reasonrd entity correct sets a field by the record's history, which the
// next search sees; reasonrd usage report lists what never ran.
func TestOperatorCommands(t *testing.T) {
	e := newEnv(t, testmodels.Dir("bank"), "")
	const (
		ann = "00000000-0000-4000-8000-0000000000a1"
		acc = "00000000-0000-4000-8000-0000000000b1"
	)
	as := "Accounts.Client:" + ann
	has(t, e.ok("call", "--as", as, "--operator", "bob", as+".Join", `{"clientName": "Ann"}`), `"status":"accepted"`)
	has(t, e.ok("call", "--as", as, "Accounts.Account:"+acc+".Open"), `"status":"accepted"`, `"position":2`)
	has(t, e.ok("call", "--role", "compliance", "Accounts.Account:"+acc+".SetOverdraft", `{"limit": "100"}`), `"status":"accepted"`)
	// a command's error is its answer, as the API gives it
	has(t, e.ok("call", "--role", "compliance", "Accounts.Account:"+acc+".SetOverdraft", `{"limit": "-1"}`), "invalidSum")
	has(t, e.ok("call", "--as", as, "Accounts.Account.Details", `{"accountId": "`+acc+`"}`), `"balance":"0"`, `"frozen":false`)

	rows := e.ok("query", "--operator", "bob", `[Accounts.Account].where(owner == "`+ann+`").sort(-balance).limit(5)`)
	if strings.Count(rows, "\n") != 1 || !strings.Contains(rows, `"overdraft":"100"`) {
		t.Fatalf("query: %s", rows)
	}
	has(t, e.ok("entity", "correct", "Accounts.Account", acc, "--set", "balance=25", "--set", "frozen=true", "--reason", "the ledger's count", "--operator", "bob"),
		"Accounts.Account:"+acc+" corrected at", "by bob")
	has(t, e.ok("query", `[Accounts.Account].where(frozen == true).limit(5)`), `"balance":"25"`)
	if out := e.ok("query", `[Accounts.Account].where(frozen == false).limit(5)`); out != "" {
		t.Fatalf("the corrected record found as before: %s", out)
	}

	rep := e.ok("usage", "report", "--window", "30d")
	has(t, rep, "Never ran in the last")
	var js struct {
		Window string
		Unused []struct{ Kind, Name string }
	}
	if err := json.Unmarshal([]byte(e.ok("usage", "report", "--window", "12h", "--format", "json")), &js); err != nil {
		t.Fatalf("usage report json: %v", err)
	}

	e.fails(2, "reasonrd call --config", "call", as+".Join")
	e.fails(1, "reasonrd call:", "call", "--as", as, "Accounts.Nothing:1.Do")
	e.fails(2, "reasonrd query --config", "query")
	e.fails(1, "reasonrd query:", "query", "Accounts.Account")
	e.fails(1, "reasonrd query:", "query", "[Accounts.Nothing].limit(1)")
	e.fails(2, "reasonrd entity correct --config", "entity")
	e.fails(2, "reasonrd entity correct --config", "entity", "correct", "Accounts.Account", acc, "--set", "balance=1")
	e.fails(2, "field=value", "entity", "correct", "Accounts.Account", acc, "--set", "balance", "--reason", "r")
	e.fails(1, "reasonrd entity correct:", "entity", "correct", "Accounts.Account", acc, "--set", "nothing=1", "--reason", "r")
	e.fails(2, "--window: 30d, 12h", "usage", "report", "--window", "soon")
	e.fails(2, "--window: 30d, 12h", "usage", "report", "--window", "xd")
	e.fails(2, "reasonrd usage report --config", "usage")
}
