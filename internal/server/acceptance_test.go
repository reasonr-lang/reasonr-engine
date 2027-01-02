package server

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// acceptanceModel has a command whose repeat raises no event again, a
// test of each event check, one that fails and tests marked @pending.
var acceptanceModel = map[string]string{
	"member.rr": `role manager

aggregate Member
  id uuid
  groups set<string>

  @create
  @mcp(hidden)
  command(manager) Admit()
    admitted()

  @mcp(hidden)
  command(manager) Grant(group string)
    if group in groups
      return
    granted(group: group)

  event admitted()
  event granted(group string)
    groups = groups + [group]
`,
	"member.test.rr": `let m1 = new Member.Id
let m2 = new Member.Id

test "A first grant raises the event once"
  given
    [m1].Admit().as(manager)
    [m2].Admit().as(manager)
  when
    [m1].Grant(group: "a").as(manager)
  then
    event([m1].granted(group: "a"), count: 1)
    event(Member.granted())
    event([m1].admitted(), count: 0)
    event([m2].granted(), count: 0)

test "A grant again raises none"
  given
    [m1].Admit().as(manager)
    [m1].Grant(group: "a").as(manager)
  when
    [m1].Grant(group: "a").as(manager)
  then
    event([m1].granted(), count: 0)

test "A wrong count fails"
  given
    [m1].Admit().as(manager)
  when
    [m1].Grant(group: "a").as(manager)
  then
    event([m1].granted(group: "a"), count: 2)

@pending("a blocked member is not made yet")
test "A blocked member gets no group"
  given
    [m1].Admit().as(manager)
  when
    [m1].Grant(group: "a").as(manager)
  then
    event([m1].granted(), count: 0)
`,
}

// TestEventChecksAndPending: then event holds on the memory and api
// drivers alike; a wrong count fails with the counts; a @pending test is
// listed and not run, runs with --pending keeping its mark, and fails
// --no-pending whatever --run chooses.
func TestEventChecksAndPending(t *testing.T) {
	dir := t.TempDir()
	for name, text := range acceptanceModel {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (int, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := testCommand(append(args, dir), &out, &errOut)
		return code, out.String() + errOut.String()
	}
	code, out := run("--driver", "memory,api", "-v")
	for _, want := range []string{
		"--- PASS: A first grant raises the event once",
		"--- PASS: A grant again raises none",
		"--- FAIL: A wrong count fails",
		`event [m1].granted(group: "a") raised 1 times, expected 2; raised: [m1].granted(group: "a")`,
		"--- PENDING: A blocked member gets no group (a blocked member is not made yet,",
		"FAIL\t" + dir + "\tfailed: 1 of 3, pending: 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if code != 1 || strings.Count(out, "raised 1 times") != 2 { // a failure on each driver
		t.Errorf("code %d\n%s", code, out)
	}
	code, out = run("--run", "first grant|blocked", "--pending")
	if code != 1 || !strings.Contains(out, "--- FAIL: A blocked member gets no group") || !strings.Contains(out, "raised 1 times, expected 0") ||
		!strings.Contains(out, "failed: 1 of 2") {
		t.Errorf("--pending: %d\n%s", code, out)
	}
	code, out = run("--run", "blocked")
	if code != 0 || !strings.Contains(out, "PENDING\t"+dir+"\ttests: 0, pending: 1") {
		t.Errorf("only a pending test: %d\n%s", code, out)
	}
	code, out = run("--run", "first grant", "--no-pending")
	if code != 1 || !strings.Contains(out, "1 of 4 tests are @pending (--no-pending)") || !strings.Contains(out, "A blocked member gets no group — a blocked member is not made yet") {
		t.Errorf("--no-pending: %d\n%s", code, out)
	}
	code, out = run("--run", "first grant", "--format", "json")
	if code != 0 || !strings.Contains(out, `"declared": 4`) || !strings.Contains(out, `"pendingAll": 1`) {
		t.Errorf("json: %d\n%s", code, out)
	}
}
