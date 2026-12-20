// Package flags holds the framework's run-time feature flags (compiler plan
// 0056, F1): a change that breaks a contract between repositories — a
// port's method, a store's table, a format — ships to main switched off,
// and the release that every repository is ready in turns it on by
// default. Each flag is declared once, by the repository that owns it, with
// the releases it shipped in, turned on in and loses its old path in:
//
//	var LoadRows = flags.Declare(&flags.Flag{
//		Name: "port.loadRows", Owner: "reasonr-engine", Since: "0.7.11",
//		Doc: "Load a batch of rows in one round trip (port.RowBatchReader)",
//	})
//
//	if port.LoadRows.Enabled() { … the new path … } else { … the old one … }
//
// A flag is on by default once On names a release. The process sets flags
// from the engine configuration (framework.flags in engine.yaml) and from
// REASONR_FLAGS ("port.loadRows,-other": on, off), the environment last.
// The old path of a flag goes at most two releases after On (D3); the
// release plan lists the flags due (reasonr-release plan).
//
// Code that must not even compile in — a writer of a format older engines
// cannot read — takes a build tag reasonr_<name> instead, which reasonr-build
// sets from its manifest's flags.
package flags

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Flag is a declared flag. Its fields are literals (the release plan reads
// them from the source).
type Flag struct {
	// Name is the flag's name: the owner's area and a lower camel case
	// word, port.loadRows.
	Name string
	// Owner is the repository that declares the flag and removes it.
	Owner string
	// Doc says what the new path does.
	Doc string
	// Since is the release the flag shipped in, switched off.
	Since string
	// On is the release that turned it on by default; "" — still off.
	On string
	// Remove is the release whose code no longer has the old path: at
	// most two releases after On.
	Remove string

	set atomic.Int32 // 0 the default, 1 on, 2 off
}

var (
	mu       sync.Mutex
	declared = map[string]*Flag{}
)

// Declare registers a flag; a name declared twice panics.
func Declare(f *Flag) *Flag {
	if f.Name == "" || f.Owner == "" || f.Since == "" {
		panic("flags: a flag needs a name, an owner and the release it shipped in")
	}
	mu.Lock()
	defer mu.Unlock()
	if _, dup := declared[f.Name]; dup {
		panic("flags: " + f.Name + " declared twice")
	}
	declared[f.Name] = f
	return f
}

// Default reports whether the flag is on unless set: since its On release.
func (f *Flag) Default() bool { return f.On != "" }

// Enabled reports whether the new path is on in this process.
func (f *Flag) Enabled() bool {
	switch f.set.Load() {
	case 1:
		return true
	case 2:
		return false
	}
	return f.Default()
}

// Set switches the flag on or off in this process.
func (f *Flag) Set(on bool) {
	if on {
		f.set.Store(1)
	} else {
		f.set.Store(2)
	}
}

// Reset returns the flag to its default.
func (f *Flag) Reset() { f.set.Store(0) }

// Override sets the flag for a test and restores it at its end:
// flags.Override(t, port.LoadRows, true).
func Override(t interface{ Cleanup(func()) }, f *Flag, on bool) {
	prev := f.set.Load()
	f.Set(on)
	t.Cleanup(func() { f.set.Store(prev) })
}

// Lookup returns a declared flag by name.
func Lookup(name string) (*Flag, bool) {
	mu.Lock()
	defer mu.Unlock()
	f, ok := declared[name]
	return f, ok
}

// All returns the flags declared in this binary, by name.
func All() []*Flag {
	mu.Lock()
	out := make([]*Flag, 0, len(declared))
	for _, f := range declared {
		out = append(out, f)
	}
	mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Apply sets flags by name; it returns the names no flag of this binary
// has (a flag removed since, or a typo), which it leaves.
func Apply(settings map[string]bool) (unknown []string) {
	for name, on := range settings {
		if f, ok := Lookup(name); ok {
			f.Set(on)
		} else {
			unknown = append(unknown, name)
		}
	}
	sort.Strings(unknown)
	return unknown
}

// Parse reads a list of settings: "a,-b,c=false" — a and the others named
// bare on, -b off, name=bool as written.
func Parse(s string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		on := true
		if name, v, ok := strings.Cut(item, "="); ok {
			b, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				return nil, fmt.Errorf("flags: %q: on or off is true or false", item)
			}
			item, on = strings.TrimSpace(name), b
		} else if name, ok := strings.CutPrefix(item, "-"); ok {
			item, on = name, false
		}
		out[item] = on
	}
	return out, nil
}

// Env is the variable a process reads its flags from, after its
// configuration.
const Env = "REASONR_FLAGS"

// FromEnv applies REASONR_FLAGS; it returns the names no flag has.
func FromEnv() (unknown []string, err error) {
	settings, err := Parse(os.Getenv(Env))
	if err != nil {
		return nil, err
	}
	return Apply(settings), nil
}

// Settings are the flags' states in this process, by name: what a report
// or a test server's configuration carries.
func Settings() map[string]bool {
	out := map[string]bool{}
	for _, f := range All() {
		out[f.Name] = f.Enabled()
	}
	return out
}
