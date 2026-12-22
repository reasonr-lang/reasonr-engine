package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
)

// rekeyed is the environment's engine.yaml with another master key: the
// same store, crypto.kms a local key of its own.
func (e *env) rekeyed(name, keyB64 string) string {
	e.t.Helper()
	key := filepath.Join(e.dir, name+".key")
	if err := os.WriteFile(key, []byte(keyB64+"\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	data, err := os.ReadFile(e.config)
	if err != nil {
		e.t.Fatal(err)
	}
	cfg := filepath.Join(e.dir, name+".yaml")
	text := strings.Replace(string(data), filepath.Join(e.dir, "kms.key"), key, 1)
	if err := os.WriteFile(cfg, []byte(text), 0o644); err != nil {
		e.t.Fatal(err)
	}
	return cfg
}

// TestSensitiveRotate: reasonrd sensitive rotate rewraps the tenant keys
// with the new master key, the old one named by --from; the personal data
// is read with the new key after it, and not with the old one.
func TestSensitiveRotate(t *testing.T) {
	e := newEnv(t, testmodels.Dir("bank"), "")
	const ann = "00000000-0000-4000-8000-0000000000a1"
	as := "Accounts.Client:" + ann
	e.ok("call", "--as", as, as+".Join", `{"clientName": "Ann"}`)
	has(t, e.ok("call", "--as", as, "Accounts.Client.Profile"), `"fullName":"Ann"`)
	old := e.config
	e.config = e.rekeyed("new", "ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA=")
	if code, out, _ := e.run("call", "--as", as, "Accounts.Client.Profile"); code == 0 && strings.Contains(out, "Ann") {
		t.Fatalf("read with a master key that did not wrap the tenant's: %s", out)
	}
	e.ok("sensitive", "rotate", "--from", old)
	has(t, e.ok("call", "--as", as, "Accounts.Client.Profile"), `"fullName":"Ann"`)
	// the same key again: a rewrap with the same KMS
	e.ok("sensitive", "rotate")
	has(t, e.ok("call", "--as", as, "Accounts.Client.Profile"), `"fullName":"Ann"`)

	e.fails(2, "no such file", "sensitive", "rotate", "--from", filepath.Join(e.dir, "none.yaml"))
	noKMS := filepath.Join(e.dir, "nokms.yaml")
	if err := os.WriteFile(noKMS, []byte("stores:\n  main: { type: memory }\nstate: main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.fails(2, "has no crypto.kms", "sensitive", "rotate", "--from", noKMS)
	e.fails(2, "sensitive rotate — rewrap", "sensitive")
	e.fails(2, "sensitive rotate — rewrap", "sensitive", "fly")
	e.fails(2, "now reasonrd sensitive", "pii")
}

// TestSensitiveReplay: after a restore from a backup reasonrd sensitive
// replay repeats the forgets of the journal written since the backup's
// time; without a journal, or without the time, it is refused.
func TestSensitiveReplay(t *testing.T) {
	// the extra lines first continue crypto:
	e := newEnv(t, testmodels.Dir("bank"), "  forget_log: main\n"+servedBank+"telemetry:\n  logs: { level: info }\n")
	e.serving()
	const ann = "00000000-0000-4000-8000-0000000000a1"
	as := "Accounts.Client:" + ann
	backup := time.Now().UTC()
	e.ok("call", "--as", as, as+".Join", `{"clientName": "Ann"}`)
	e.ok("call", "--as", as, as+".Forget")
	waitForgotten(t, e, backup)
	code, _, log := e.run("sensitive", "replay", "--since", backup.Format(time.RFC3339Nano))
	if code != 0 || !strings.Contains(log, "forget repeated from the journal") || !strings.Contains(log, "subjects=1") {
		t.Fatalf("replay: %d\n%s", code, log)
	}
	_, _, log = e.run("sensitive", "replay", "--since", time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	has(t, log, "subjects=0")
	e.fails(2, "--since: set the backup time", "sensitive", "replay", "--since", "yesterday")

	plain := newEnv(t, testmodels.Dir("bank"), "")
	plain.fails(2, "crypto.forget_log is not set", "sensitive", "replay", "--since", backup.Format(time.RFC3339))
}

func waitForgotten(t *testing.T, e *env, since time.Time) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		got, err := e.store.Forgotten(context.Background(), since)
		if err == nil && len(got) > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the forget journal: %v %v", got, err)
		}
	}
}
