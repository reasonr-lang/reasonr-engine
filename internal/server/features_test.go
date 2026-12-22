package server

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/host"
	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
)

const tipsModel = `role admin

## Tips for the driver
feature tips(since: date"2026-11-07")

aggregate Order
  id uuid
  tip int

  error tipsDisabled()

  command(admin) LeaveTip(amount int)
    if tips
      tipped(amount: amount)
    else
      tipsDisabled()

  event tipped(amount int)
    tip = amount

@feature(tips)
test "Tips"
  let o1 = new Order.Id
  when
    [o1].LeaveTip(amount: 10).as(admin)

test "Without the flag"
  let o1 = new Order.Id
  when
    [o1].LeaveTip(amount: 10).as(admin)
  then
    error(tipsDisabled)
`

// TestFeatureDev: reasonrd feature on|off|list|log --url rolls a flag out in
// the reasonrd dev engine without a restart (RFC §23.4).
func TestFeatureDev(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "m.rr"), []byte(tipsModel), 0o644); err != nil {
		t.Fatal(err)
	}
	addr, err := testrun.FreeAddr()
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + addr
	ctx, cancel := context.WithCancel(context.Background())
	var log syncBuffer
	started := make(chan struct{}, 1)
	done := make(chan int, 1)
	go func() {
		done <- runWith(ctx, []string{"dev", "--listen", addr, dir}, os.Stdout, &log, func(*host.Engine) { started <- struct{}{} })
	}()
	defer func() {
		cancel()
		<-done
		if t.Failed() {
			t.Log(log.String())
		}
	}()
	select {
	case <-started:
	case <-time.After(15 * time.Second):
		t.Fatal("the engine did not start")
	}
	call := func() int {
		t.Helper()
		req, _ := http.NewRequest("POST", base+"/api/Order/00000000-0000-0000-0000-0000000000a1/LeaveTip", strings.NewReader(`{"amount": 5}`))
		req.Header.Set("Authorization", "Test role=admin")
		var resp *http.Response
		for range 50 { // the HTTP ingress starts together with the roles
			if resp, err = http.DefaultClient.Do(req); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	feature := func(args ...string) string {
		t.Helper()
		var out, errs bytes.Buffer
		if code := Run(ctx, append([]string{"feature"}, append(args, "--url", base)...), &out, &errs); code != 0 {
			t.Fatalf("reasonrd feature %v: code %d: %s", args, code, errs.String())
		}
		return out.String()
	}
	if got := call(); got != http.StatusUnprocessableEntity {
		t.Fatalf("the flag is off: %d", got)
	}
	feature("on", "tips", "--role", "admin", "--tenant", "default")
	if got := call(); got != http.StatusOK {
		t.Fatalf("the flag is on for the role: %d", got)
	}
	if list := feature("list"); !strings.Contains(list, "role=admin tenant=default") || !strings.Contains(list, "2026-11-07") {
		t.Errorf("feature list:\n%s", list)
	}
	feature("off", "tips")
	if got := call(); got != http.StatusUnprocessableEntity {
		t.Fatalf("the flag is off everywhere: %d", got)
	}
	if l := feature("log", "tips"); strings.Count(l, "tips") != 2 || !strings.Contains(l, "off at every level") {
		t.Errorf("feature log:\n%s", l)
	}
	var errs bytes.Buffer
	if code := Run(ctx, []string{"feature", "on", "nope", "--all", "--url", base}, &bytes.Buffer{}, &errs); code != 1 {
		t.Errorf("unknown flag: code %d: %s", code, errs.String())
	}
}

// TestFeatureTest: reasonrd test switches flags on with a feature line on
// the memory and api drivers.
func TestFeatureTest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "m.rr"), []byte(tipsModel), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := Run(context.Background(), []string{"test", "--driver", "memory,api", dir}, &out, &errs); code != 0 {
		t.Fatalf("code %d:\n%s\n%s", code, out.String(), errs.String())
	}
}

// TestFeatureStore: reasonrd feature on|off|list|log rolls a flag out in
// the store engine.yaml names (features:), at each level; the next process
// reads it; a flag, a level, a tenant or an actor the environment has not
// is refused.
func TestFeatureStore(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "m.rr"), []byte(tipsModel), 0o644); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, dir, "features: main\n")
	const o1 = "00000000-0000-4000-8000-0000000000a1"
	tip := func() string { return e.ok("call", "--role", "admin", "Order:"+o1+".LeaveTip", `{"amount": 5}`) }
	has(t, tip(), "tipsDisabled")
	has(t, e.ok("feature", "on", "tips", "--role", "admin", "--tenant", "default"), "tips on: role=admin tenant=default")
	has(t, tip(), `"status":"accepted"`)
	has(t, e.ok("feature", "on", "tips", "--tenant", "default"), "tips on: tenant=default")
	has(t, e.ok("feature", "on", "tips", "--all"), "tips on:")
	list := e.ok("feature", "list")
	has(t, list, "FLAG", "tips", "2026-11-07", "role=admin tenant=default", "Tips for the driver")
	has(t, e.ok("feature", "list", "--format", "json"), `"tips"`)
	has(t, e.ok("feature", "off", "tips"), "tips off: every level")
	has(t, tip(), "tipsDisabled")
	if l := e.ok("feature", "log", "tips"); strings.Count(l, "tips") != 4 || !strings.Contains(l, "off at every level") {
		t.Fatalf("feature log:\n%s", l)
	}
	has(t, e.ok("feature", "log"), "tips")

	e.fails(2, "feature on <flag>", "feature", "on")
	e.fails(1, `no feature flag "nope"`, "feature", "on", "nope", "--all")
	e.fails(2, "set a level", "feature", "on", "tips")
	e.fails(2, "set one level", "feature", "on", "tips", "--all", "--tenant", "default")
	e.fails(2, "--role is a role in a tenant", "feature", "on", "tips", "--role", "admin")
	e.fails(2, `tenant "acme" is not in tenants`, "feature", "on", "tips", "--tenant", "acme")
	e.fails(2, "--actor:", "feature", "on", "tips", "--actor", "Nobody:1")
	e.fails(2, `unknown format "xml"`, "feature", "list", "--format", "xml")
	e.fails(2, "reasonrd: feature list", "feature")
	e.fails(2, "reasonrd: feature list", "feature", "fly")

	// without features: the main store keeps them
	has(t, newEnv(t, dir, "").ok("feature", "list"), "tips  2026-11-07")
}
