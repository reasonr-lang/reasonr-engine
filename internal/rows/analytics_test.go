package rows

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// A model of two entities with events, one with an inner entity numbered
// by a sequence.
const analyticsModel = `role admin

aggregate Job
  id uuid
  n int

  command(admin) Go()
    went()

  event went()
    n = n + 1

entity Job.Offer
  id sequence
  round int

  command open(inRound int)
    opened(inRound: inRound)

  event opened(inRound int)
    round = inRound

value DayKey
  person string
  day date

aggregate Day
  id DayKey
  beats int

  command(admin) Beat()
    beat()

  event beat()
    beats = beats + 1

aggregate Desk
  id uuid
  pings int

  command(admin) Ping()
    pinged()

  event pinged()
    pings = pings + 1
`

func analyticsSchema(t *testing.T) *reasonr.Schema {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "model.rr"), []byte(analyticsModel), 0o644); err != nil {
		t.Fatal(err)
	}
	mach, err := reasonr.Build(dir, reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	return mach.Schema()
}

// catalogOf is the model of every tenant but the deleted ones.
type catalogOf struct {
	sc      *reasonr.Schema
	deleted map[port.Tenant]bool
}

func (c catalogOf) Schema(t port.Tenant) (*reasonr.Schema, error) {
	if c.deleted[t] {
		return nil, port.ErrDeletedTenant
	}
	return c.sc, nil
}

// ensuring records the tables a store is asked to create and the batches.
type ensuring struct {
	port.AnalyticsStore
	tables  map[port.Tenant][]string
	batches []*port.AnalyticsBatch
}

func (e *ensuring) EnsureAnalytics(_ context.Context, l *port.AnalyticsLayout, tenants []port.Tenant) error {
	for _, t := range tenants {
		if t == "dropping" {
			return errors.New("database an_dropping does not exist")
		}
		for _, tb := range l.Tables {
			e.tables[t] = append(e.tables[t], tb.Type)
		}
	}
	return nil
}

func (e *ensuring) AppendAnalytics(_ context.Context, b *port.AnalyticsBatch) error {
	e.batches = append(e.batches, b)
	return nil
}

func (e *ensuring) AnalyticsApplied(context.Context, port.Tenant) (port.Position, error) {
	return 0, nil
}

// TestInnerSequenceID: an inner entity's identifier is its number, as the
// column of its kind keeps it, not a uuid.
func TestInnerSequenceID(t *testing.T) {
	sc := analyticsSchema(t)
	offer := sc.Lookup("Job.Offer")
	if offer == nil || offer.ID != reasonr.IDSequence {
		t.Fatalf("Job.Offer: %+v", offer)
	}
	got, err := idScalar(sc, reasonr.NewArena(), reasonr.ID(offer.Ref, reasonr.Bigint(7)))
	if err != nil || got != int64(7) {
		t.Fatalf("an inner sequence id: %#v, %v", got, err)
	}
}

// TestCompositeID: an entity of a composite key has its table, the key
// kept as its JSON text and read back the same.
func TestCompositeID(t *testing.T) {
	sc := analyticsSchema(t)
	day := sc.Lookup("Day")
	if day == nil {
		t.Fatal("no Day")
	}
	l := newAnalyticsLayout("m", sc)
	if tb := l.byType[day.Ref]; tb == nil || tb.ID != port.AString {
		t.Fatalf("the table of Day: %+v", tb)
	}
	a := reasonr.NewArena()
	typ := reasonr.Type{Kind: reasonr.KindID, Ref: day.Ref}
	id, err := codecOf(sc).Decode(a, typ, []byte(`{"person":"anna","day":"2026-12-17"}`))
	if err != nil {
		t.Fatal(err)
	}
	text, err := idScalar(sc, a, id)
	if err != nil {
		t.Fatal(err)
	}
	back, err := fromScalar(sc, a, typ, text)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := codecOf(sc).Append(nil, a, typ, back)
	if string(again) != text.(string) {
		t.Fatalf("the key %s read back as %s", text, again)
	}
}

// TestLazyTables: a tenant's first rows create the tables of their types
// only; a tenant deleted while the batch is written is left out of it.
func TestLazyTables(t *testing.T) {
	sc := analyticsSchema(t)
	desk := sc.Lookup("Desk")
	pinged := -1
	for i, m := range desk.Methods {
		if m.Name == "pinged" {
			pinged = i
		}
	}
	db := &ensuring{tables: map[port.Tenant][]string{}}
	cat := catalogOf{sc: sc, deleted: map[port.Tenant]bool{"gone": true}}
	x := NewAnalytics(db, cat)
	unit := func(tenant port.Tenant, pos port.Position) kind.CommittedUnit {
		a := reasonr.NewArena()
		return kind.CommittedUnit{Tenant: tenant, Position: pos, Arena: a, Entities: []kind.EntityEvents{{
			Type: desk.Ref, ID: reasonr.ID(desk.Ref, reasonr.UUID([16]byte{1})),
			Events: []reasonr.Event{{Name: reasonr.MethodRef(pinged), Args: a.Record(0)}},
		}}}
	}
	// "dropping" is deleted while its tables are made: the store refuses
	// them, and the catalog then says it is gone.
	dropping := &deleting{catalogOf: cat}
	x.catalog = dropping
	if err := x.AppendRows(context.Background(), []kind.CommittedUnit{unit("t1", 1), unit("gone", 2), unit("dropping", 3), unit("t1", 4)}); err != nil {
		t.Fatal(err)
	}
	if got := db.tables["t1"]; !slices.Equal(got, []string{"Desk"}) {
		t.Errorf("t1's tables: %v, want only Desk's", got)
	}
	if len(db.batches) != 1 {
		t.Fatalf("batches: %d", len(db.batches))
	}
	b := db.batches[0]
	if _, ok := b.Applied["gone"]; ok || b.Applied["t1"] != 4 || len(b.Applied) != 1 {
		t.Errorf("applied: %v", b.Applied)
	}
	if len(b.Rows) != 1 || len(b.Rows[0].Rows) != 2 {
		t.Errorf("rows: %+v", b.Rows)
	}
}

// deleting is a catalog where "dropping" exists until a store refused it.
type deleting struct {
	catalogOf
	asked int
}

func (d *deleting) Schema(t port.Tenant) (*reasonr.Schema, error) {
	if t == "dropping" {
		if d.asked++; d.asked > 1 {
			return nil, port.ErrDeletedTenant
		}
	}
	return d.catalogOf.Schema(t)
}

// TestNoneTakesItsCounterpartsKind: a query's value that is none has no
// type of its own; compared with a column, it is of the column's kind, so
// a store types its parameter as the column (ofRole == none || role ==
// ofRole).
func TestNoneTakesItsCounterpartsKind(t *testing.T) {
	tb := &port.AnalyticsTable{Type: "Day", ID: port.AUUID, Columns: []port.AnalyticsColumn{{Name: "roleName", Kind: port.AString}}}
	c := &aggConv{sc: analyticsSchema(t), a: reasonr.NewArena(), t: tb, nones: map[*port.AggExpr]bool{}}
	none := &reasonr.AggExpr{Op: reasonr.AggValue, Value: reasonr.None}
	where := &reasonr.AggExpr{Op: reasonr.AggOp(port.AggOr), Args: []*reasonr.AggExpr{
		{Op: reasonr.AggOp(port.AggIsNone), Args: []*reasonr.AggExpr{none}},
		{Op: reasonr.AggOp(port.AggEq), Args: []*reasonr.AggExpr{{Op: reasonr.AggColumn, Column: "roleName"}, none}},
	}}
	got, err := c.expr(where)
	if err != nil {
		t.Fatal(err)
	}
	if v := got.Args[1].Args[1]; v.Op != port.AggValue || v.Kind != port.AString || v.Value != nil {
		t.Fatalf("the none compared with roleName: %+v", v)
	}
}
