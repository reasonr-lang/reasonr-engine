package host

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/rows"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The usage of the program (compiler plan 0051, G6): every process records
// which parts of its program ran — a bit per command, query, reaction,
// rule, apply, event, error and branch arm — and ORs them hourly into the
// main store's table by program and day; past the window the days merge
// into months. reasonrd usage report lists what never ran in the window.

// UsageFlush is how often a process ORs its usage bits into the store.
var UsageFlush = time.Hour

// usageProgram is an interpreter that records its usage.
type usageProgram interface {
	EnableUsage() *reasonr.Usage
	ProgramHash() string
}

// usageStore is the main store's usage table; nil — none.
func (e *Engine) usageStore() port.UsageStore {
	if e.usageOff || e.state == nil {
		return nil
	}
	us, _ := rows.As[port.UsageStore](e.state)
	return us
}

// enableUsage starts recording the usage of every tenant's program.
func (e *Engine) enableUsage() {
	if e.usageStore() == nil {
		return
	}
	for _, t := range e.Programs.Tenants() {
		if interp, err := e.Programs.Interpreter(t); err == nil {
			if up, ok := interp.(usageProgram); ok {
				up.EnableUsage()
			}
		}
	}
}

// FlushUsage ORs the usage bits of every program into the store now.
func (e *Engine) FlushUsage(ctx context.Context) error {
	us := e.usageStore()
	if us == nil {
		return nil
	}
	seen := map[string]bool{}
	var errs []error
	now := time.Now().UTC()
	for _, t := range e.Programs.Tenants() {
		interp, err := e.Programs.Interpreter(t)
		if err != nil {
			continue
		}
		up, ok := interp.(usageProgram)
		if !ok {
			continue
		}
		hash := up.ProgramHash()
		if seen[hash] {
			continue
		}
		seen[hash] = true
		u := up.EnableUsage()
		bits := u.Take()
		if !slices.ContainsFunc(bits, func(b byte) bool { return b != 0 }) {
			continue
		}
		units, _ := json.Marshal(u.Units())
		if err := us.PutUsageBits(ctx, hash, now, units, bits); err != nil {
			errs = append(errs, err)
		}
	}
	if err := us.MergeUsageBits(ctx, now.Add(-e.usageWindow)); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// flushUsage flushes the bits every UsageFlush, and once more at the end.
func (e *Engine) flushUsage(ctx context.Context) error {
	e.enableUsage()
	t := time.NewTicker(UsageFlush)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := e.FlushUsage(context.WithoutCancel(ctx)); err != nil {
				e.Log.Warn("usage: the last flush", "err", err)
			}
			return nil
		case <-t.C:
			e.enableUsage() // a program loaded since
			if err := e.FlushUsage(ctx); err != nil {
				e.Log.Warn("usage: flushing the bits", "err", err)
			}
		}
	}
}

// UsageReport is what never ran in an environment's window.
type UsageReport struct {
	Window string `json:"window"`
	// Unused never ran in the whole window on any process or program
	// version; Young are younger than the window, too young to tell;
	// Rarely are marked @rarely, with their reasons.
	Unused []reasonr.UsageUnit `json:"unused"`
	Young  []reasonr.UsageUnit `json:"young"`
	Rarely []RarelyUnit        `json:"rarely"`
}

// RarelyUnit is a unit marked @rarely.
type RarelyUnit struct {
	reasonr.UsageUnit
	Reason string `json:"reason"`
	Used   bool   `json:"used"`
}

// Usage reports the units of the tenant's program that never ran in the
// window: by their names, merged across the program's versions.
func (e *Engine) Usage(ctx context.Context, tenant port.Tenant, window time.Duration) (*UsageReport, error) {
	us := e.usageStore()
	if us == nil {
		return nil, errors.New("no usage bits: telemetry.usage is off, or the main store keeps none")
	}
	if window <= 0 {
		window = e.usageWindow
	}
	interp, err := e.Programs.Interpreter(tenant)
	if err != nil {
		return nil, err
	}
	up, ok := interp.(usageProgram)
	if !ok {
		return nil, errors.New("the tenant's program records no usage")
	}
	start := time.Now().UTC().Add(-window)
	rowsOf, unitsOf, err := us.UsageBits(ctx, start)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	since := map[string]time.Time{} // the earliest day a program with the unit recorded anything
	names := map[string][]reasonr.UsageUnit{}
	for _, r := range rowsOf {
		units, ok := names[r.Program]
		if !ok {
			_ = json.Unmarshal(unitsOf[r.Program], &units)
			names[r.Program] = units
		}
		for i, u := range units {
			if t, ok := since[u.Name]; !ok || r.Day.Before(t) {
				since[u.Name] = r.Day
			}
			if i/8 < len(r.Bits) && r.Bits[i/8]&(1<<(i%8)) != 0 {
				used[u.Name] = true
			}
		}
	}
	rarely := map[string]string{}
	sc := interp.Schema()
	for i := range sc.Types {
		for _, m := range sc.Types[i].Methods {
			if m.Rarely != "" {
				rarely[sc.Types[i].Name+"."+m.Name] = m.Rarely
			}
		}
	}
	rep := &UsageReport{Window: window.String()}
	for _, u := range up.EnableUsage().Units() {
		decl := u.Name
		if i := strings.Index(decl, "#"); i >= 0 {
			decl = decl[:i] // an arm's declaration
		}
		if reason, ok := rarely[decl]; ok {
			if u.Kind != "arm" {
				rep.Rarely = append(rep.Rarely, RarelyUnit{UsageUnit: u, Reason: reason, Used: used[u.Name]})
			}
			continue
		}
		if used[u.Name] {
			continue
		}
		if t, ok := since[u.Name]; !ok || t.After(start.Add(24*time.Hour)) {
			rep.Young = append(rep.Young, u)
			continue
		}
		rep.Unused = append(rep.Unused, u)
	}
	for _, l := range [][]reasonr.UsageUnit{rep.Unused, rep.Young} {
		sort.SliceStable(l, func(i, j int) bool { return l[i].File+l[i].Name < l[j].File+l[j].Name })
	}
	return rep, nil
}
