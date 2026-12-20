package flags

import (
	"testing"
)

func TestFlags(t *testing.T) {
	f := Declare(&Flag{Name: "test.batch", Owner: "reasonr-engine", Since: "0.7.11", Doc: "a test flag"})
	on := Declare(&Flag{Name: "test.on", Owner: "reasonr-engine", Since: "0.7.10", On: "0.7.11"})
	if f.Enabled() || !on.Enabled() {
		t.Fatal("defaults: off until On, on after")
	}
	settings, err := parse("test.batch, -test.on, gone=true")
	if err != nil {
		t.Fatal(err)
	}
	if unknown := Apply(settings); len(unknown) != 1 || unknown[0] != "gone" {
		t.Fatalf("unknown %v", unknown)
	}
	if !f.Enabled() || on.Enabled() {
		t.Fatal("not applied")
	}
	t.Run("override", func(t *testing.T) {
		Override(t, f, false)
		if f.Enabled() {
			t.Fatal("not overridden")
		}
	})
	if !f.Enabled() {
		t.Fatal("not restored")
	}
	f.Reset()
	on.Reset()
	if _, err := parse("x=maybe"); err == nil {
		t.Fatal("a bad value parsed")
	}
	t.Setenv(Env, "test.batch")
	if unknown, err := FromEnv(); err != nil || len(unknown) != 0 || !f.Enabled() {
		t.Fatal("REASONR_FLAGS not read", unknown, err)
	}
	for _, name := range []string{"test.batch", "test.on"} {
		if g, _ := lookup(name); !g.Enabled() {
			t.Fatalf("%s is off", name)
		}
	}
	defer func() {
		if recover() == nil {
			t.Fatal("declared twice without a panic")
		}
	}()
	Declare(&Flag{Name: "test.on", Owner: "x", Since: "0.7.11"})
}
