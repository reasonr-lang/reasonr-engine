package host

import (
	"context"
	"fmt"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
)

// CensusEvery is how often the files the rows reference are counted
// (compiler plan 0049): a taken file no row references any more is released
// and swept FileKeep later. The interval is shorter than FileKeep, so a file
// a row took while a census ran is taken again before it is swept.
const CensusEvery = 6 * time.Hour

// CensusFiles runs a census of the files now (censusFiles): it returns how
// many it released.
func (e *Engine) CensusFiles(ctx context.Context) (int, error) { return e.censusFiles(ctx) }

// censusFiles counts the files the stores' rows reference, tenant by
// tenant: the entities' and the actors' in the main store, the
// projections' in theirs. The file store releases the taken files none
// references and takes again those a row references.
func (e *Engine) censusFiles(ctx context.Context) (int, error) {
	census, ok := e.Files.(kind.FileCensus)
	if !ok {
		return 0, nil
	}
	main, ok := e.Store.(kind.Reader)
	if !ok {
		return 0, nil
	}
	released := 0
	for _, tenant := range e.Programs.Tenants() {
		sc, err := e.Programs.Schema(tenant)
		if err != nil {
			return released, err
		}
		refs := map[string]bool{}
		for i := range sc.Types {
			ti := &sc.Types[i]
			var src kind.Reader
			switch {
			case kind.StoredType(ti):
				src = main
			case ti.Kind == reasonr.TypeProjection:
				src = main
				if ps, ok := e.projections[ti.Name]; ok {
					src = ps
				}
			default:
				continue
			}
			if !hasFiles(sc, ti.Fields, map[reasonr.TypeRef]bool{}) {
				continue
			}
			a := reasonr.NewArena()
			rows, err := src.Find(ctx, tenant, a, &reasonr.FindSpec{Type: ti.Ref, Index: reasonr.NoIndex, Limit: -1, Cursor: reasonr.None})
			if err != nil {
				return released, fmt.Errorf("files: the census of %s: %w", ti.Name, err)
			}
			for _, rec := range a.Elems(rows.Records) {
				fields := a.Elems(rec)
				for j := range ti.Fields {
					if j < len(fields) {
						valueRefs(sc, a, &ti.Fields[j].Type, fields[j], refs)
					}
				}
			}
		}
		n, err := census.Census(ctx, tenant, refs)
		released += n
		if err != nil {
			return released, err
		}
	}
	return released, nil
}

// hasFiles reports whether fields hold a file, directly or in a value.
func hasFiles(sc *reasonr.Schema, fields []reasonr.FieldInfo, seen map[reasonr.TypeRef]bool) bool {
	for i := range fields {
		if typeHasFiles(sc, &fields[i].Type, seen) {
			return true
		}
	}
	return false
}

func typeHasFiles(sc *reasonr.Schema, t *reasonr.Type, seen map[reasonr.TypeRef]bool) bool {
	switch {
	case t == nil:
		return false
	case t.Format == reasonr.FormatFile:
		return true
	case t.Kind == reasonr.KindRecord:
		if seen[t.Ref] {
			return false
		}
		seen[t.Ref] = true
		ti := sc.Type(t.Ref)
		return ti != nil && hasFiles(sc, ti.Fields, seen)
	}
	return typeHasFiles(sc, t.Elem, seen) || typeHasFiles(sc, t.Key, seen)
}

// valueRefs collects the identifiers of the files in a value of type t.
func valueRefs(sc *reasonr.Schema, a *reasonr.Arena, t *reasonr.Type, v reasonr.Value, out map[string]bool) {
	switch v.Kind {
	case reasonr.KindNone:
	case reasonr.KindString:
		if t.Format == reasonr.FormatFile {
			if f, ok := reasonr.ParseFile(a.Text(v)); ok {
				out[f.ID] = true
			}
		}
	case reasonr.KindRecord:
		if ti := sc.Type(v.Type); ti != nil {
			for i, x := range a.Elems(v) {
				if i < len(ti.Fields) {
					valueRefs(sc, a, &ti.Fields[i].Type, x, out)
				}
			}
		}
	case reasonr.KindList, reasonr.KindSet:
		if t.Elem != nil {
			for _, x := range a.Elems(v) {
				valueRefs(sc, a, t.Elem, x, out)
			}
		}
	case reasonr.KindMap:
		if t.Elem != nil && t.Key != nil {
			xs := a.Elems(v)
			for i := 0; i+1 < len(xs); i += 2 {
				valueRefs(sc, a, t.Key, xs[i], out)
				valueRefs(sc, a, t.Elem, xs[i+1], out)
			}
		}
	}
}
