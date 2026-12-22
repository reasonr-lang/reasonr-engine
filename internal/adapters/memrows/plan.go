package memrows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

var _ port.SchemaPlanner = (*Store)(nil)

// PlanSchema is what EnsureSchema would do, without doing it
// (port.SchemaPlanner): the rows a schema change rewrites by table, each
// unique index checked; the store's one lock makes every write wait while
// the rows are rewritten.
func (s *Store) PlanSchema(ctx context.Context, l *port.Layout, tenants []port.Tenant, rewrite port.Rewriter) (*port.SchemaPlan, error) {
	sum := sha256.Sum256(l.Schema)
	hash := hex.EncodeToString(sum[:])
	s.mu.Lock()
	vs := s.schemas[l.Model]
	changed := len(vs) == 0 || vs[len(vs)-1].hash != hash
	type stored struct {
		tenant port.Tenant
		table  *port.Table
		row    port.Row
	}
	var rows []stored
	sizes := map[string]int64{}
	if changed {
		for i := range l.Tables {
			t := &l.Tables[i]
			for _, tn := range tenants {
				for _, r := range s.tbl(tn, t.Type).rows {
					sizes[t.Type]++
					if len(vs) > 0 && rewrite != nil {
						rows = append(rows, stored{tn, t, clone(r)})
					}
				}
			}
		}
	}
	s.mu.Unlock()
	plan := &port.SchemaPlan{Rewrite: map[string]int64{}}
	if !changed {
		return plan, nil
	}
	start := time.Now()
	for _, r := range rows {
		_, ch, err := rewrite(ctx, r.tenant, r.table, r.row)
		if err != nil {
			return nil, err
		}
		if ch {
			plan.Rewrite[r.table.Type]++
		}
	}
	took := time.Since(start)
	for i := range l.Tables {
		t := &l.Tables[i]
		for j := range t.Indexes {
			if ix := &t.Indexes[j]; ix.Unique {
				plan.Steps = append(plan.Steps, port.SchemaStep{Statement: "check the unique index " + t.Type + "." + ix.Name, Times: 1})
			}
		}
		if n := plan.Rewrite[t.Type]; n > 0 {
			plan.Steps = append(plan.Steps, port.SchemaStep{Statement: "rewrite the rows of " + t.Type, Times: int(n), Took: took,
				Blocks: []port.TableLock{{Table: t.Type, Mode: "the store's lock", Reads: true, Rows: sizes[t.Type]}}})
		}
	}
	return plan, nil
}
