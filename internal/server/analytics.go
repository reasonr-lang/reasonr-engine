package server

import (
	"context"
	"errors"
	"fmt"
	"io"

	reasonr "github.com/tycheg/reasonr-compiler"
	"github.com/tycheg/reasonr-engine/kind"
	"github.com/tycheg/reasonr-engine/port"
)

// analyticsCommand is reasonrd analytics rebuild (compiler plan 0047): the
// analytics rows of a tenant, or of every tenant, taken anew from the
// event store — its own events and the archived history of an import.
func analyticsCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "rebuild" {
		fmt.Fprintln(stderr, "reasonrd analytics rebuild --config engine.yaml --model <dir> [--tenant t]: the analytics rows taken anew from the event store")
		return 2
	}
	f, ok := parseBackup("analytics rebuild", args[1:], stderr, "")
	if !ok {
		return 2
	}
	t, code := openTool(ctx, "analytics rebuild", f.config, f.model, false, stderr)
	if t == nil {
		return code
	}
	defer t.Engine.Close()
	tenants := []port.Tenant{port.Tenant(f.tenant)}
	if f.tenant == "" {
		tenants = t.Programs.Tenants()
	}
	for _, tenant := range tenants {
		n, err := rebuildAnalytics(ctx, t, tenant)
		if err != nil {
			fmt.Fprintf(stderr, "reasonrd analytics rebuild: tenant %s: %v\n", tenant, err)
			return 1
		}
		fmt.Fprintf(stdout, "reasonrd analytics rebuild: tenant %s: %d rows\n", tenant, n)
	}
	return 0
}

// rebuildAnalytics takes a tenant's analytics rows anew from its history
// and returns their number.
func rebuildAnalytics(ctx context.Context, t *tool, tenant port.Tenant) (int, error) {
	if t.Engine.Analytics == nil {
		return 0, errors.New("no analytics store: set analytics in engine.yaml")
	}
	rb, ok := t.Engine.Analytics.(kind.AnalyticsRebuilder)
	if !ok {
		return 0, errors.New("the analytics store cannot be rebuilt")
	}
	hist, ok := t.Engine.History.(kind.HistoryImporter)
	if !ok {
		return 0, errors.New("the store of the events keeps no history to rebuild from: set events in engine.yaml")
	}
	sc, err := t.Programs.Schema(tenant)
	if err != nil {
		return 0, err
	}
	vals := codecOf(sc)
	a := reasonr.NewArena()
	var events []kind.AnalyticsEvent
	var upto port.Position
	err = hist.ExportHistory(ctx, tenant, func(r port.EventRecord) error {
		ti := sc.Lookup(r.Type)
		if ti == nil {
			return nil // a type the model no longer has: its events have no columns
		}
		mi := ti.Method(r.Name)
		if mi == nil {
			return nil
		}
		id, err := vals.Decode(a, idType(ti.Ref), r.ID)
		if err != nil {
			return fmt.Errorf("%s: the id: %w", ti.Name, err)
		}
		args, err := vals.DecodeArgs(a, mi.Params, r.Args)
		if err != nil {
			return fmt.Errorf("%s.%s: %w", ti.Name, mi.Name, err)
		}
		events = append(events, kind.AnalyticsEvent{Type: ti.Ref, ID: id, Event: mi.Ref, Args: args, At: r.At, Position: r.Position, Seq: r.Seq})
		upto = max(upto, r.Position)
		return nil
	})
	if err != nil {
		return 0, err
	}
	if err := rb.ReplaceRows(ctx, tenant, a, events, upto); err != nil {
		return 0, err
	}
	return len(events), nil
}
