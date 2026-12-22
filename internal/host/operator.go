package host

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/storekit"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The operator's tools (reasonrd entity correct, query and call, compiler
// plan 0051, G3): a record corrected by an event of its history, a search
// run as written, a command or a query sent as someone — each by a named
// operator, kept in the history or the log.

// CorrectOptions are a correction of one record.
type CorrectOptions struct {
	Tenant   port.Tenant
	Type, ID string            // Booking.Ride, its id as text
	Set      map[string]string // field → value: canonical JSON, or a string's text
	Reason   string
	Operator string
}

// Correct sets fields of a record by the event _corrected — the operator,
// the reason and the fields set — so its history stays the truth; a type
// marked @nocorrect has no such event. The synchronous projections the
// type's events feed are not changed: correct or rebuild them too.
func (e *Engine) Correct(ctx context.Context, o CorrectOptions) (port.Position, error) {
	if strings.TrimSpace(o.Reason) == "" || o.Operator == "" || len(o.Set) == 0 {
		return 0, errors.New("a correction names the operator, the reason and the fields set")
	}
	interp, err := e.Programs.Interpreter(o.Tenant)
	if err != nil {
		return 0, err
	}
	s := interp.Schema()
	ti := s.Lookup(o.Type)
	if ti == nil || !kind.StoredType(ti) {
		return 0, fmt.Errorf("%s is no aggregate or actor of the model", o.Type)
	}
	ev := ti.Method(reasonr.CorrectedEvent)
	if ev == nil || slices.Contains(ti.Marks, "nocorrect") {
		return 0, fmt.Errorf("%s is marked @nocorrect: an operator corrects none of its records", ti.Name)
	}
	vals := codecs.JSONOf(s, codecs.Options{})
	a := reasonr.NewArena()
	id, err := parseID(vals, a, ti.Ref, o.ID)
	if err != nil {
		return 0, fmt.Errorf("the id %q: %w", o.ID, err)
	}
	state, version, exists, err := e.Store.Load(ctx, o.Tenant, a, ti.Ref, id)
	if err != nil {
		return 0, err
	}
	if !exists {
		return 0, fmt.Errorf("%s:%s does not exist", ti.Name, o.ID)
	}
	names := make([]string, 0, len(o.Set))
	for n := range o.Set {
		names = append(names, n)
	}
	slices.Sort(names)
	next := slices.Clone(a.Elems(state.Value()))
	m := a.Mark()
	for _, name := range names {
		i := slices.IndexFunc(ti.Fields, func(f reasonr.FieldInfo) bool { return f.Name == name })
		if i < 0 {
			return 0, fmt.Errorf("%s has no field %s", ti.Name, name)
		}
		f := &ti.Fields[i]
		if f.Personal != nil {
			return 0, fmt.Errorf("%s.%s is sensitive data: its correction would be kept in the clear in the history", ti.Name, name)
		}
		raw := o.Set[name]
		v, err := vals.Decode(a, f.Type, []byte(raw))
		if err != nil {
			if v, err = vals.Decode(a, f.Type, []byte(strconv.Quote(raw))); err != nil {
				return 0, fmt.Errorf("%s.%s: %q is not a value of its type", ti.Name, name, raw)
			}
		}
		canon, err := vals.Append(nil, a, f.Type, v)
		if err != nil {
			return 0, err
		}
		next[i] = v
		a.Push(a.String(name))
		a.Push(a.String(string(canon)))
	}
	set := a.End(reasonr.KindMap, 0, m)
	args := a.Record(0, a.String(o.Operator), a.String(o.Reason), set)
	cx, _, _ := strings.Cut(ti.Name, ".")
	u := &kind.Unit{Arena: a, Now: time.Now().UTC(), FiredTimer: reasonr.None, Context: cx, By: "operator " + o.Operator,
		Work: &reasonr.UnitOfWork{Entities: []reasonr.EntityChange{{Type: ti.Ref, ID: id, Existed: true, Version: version,
			Events: []reasonr.Event{{Name: ev.Ref, Args: args}}, State: a.Record(ti.Ref, next...)}}}}
	pos, err := e.Store.Commit(ctx, o.Tenant, u)
	if err != nil {
		return 0, err
	}
	e.Log.Warn("an operator corrected a record", "tenant", string(o.Tenant), "record", ti.Name+":"+o.ID, "fields", strings.Join(names, ","),
		"operator", o.Operator, "reason", o.Reason, "position", int64(pos))
	return pos, nil
}

// An operator's search: [Type].where(field op value && …).sort(field,
// -field).limit(n) — the language's search, read as written, without an
// index (it scans), as the operator's.
var (
	searchRE = regexp.MustCompile(`^\s*\[\s*([A-Za-z][\w.]*)\s*\]((?:\s*\.\s*\w+\s*\([^)]*\))*)\s*$`)
	stepRE   = regexp.MustCompile(`\.\s*(\w+)\s*\(([^)]*)\)`)
	condRE   = regexp.MustCompile(`^\s*(\w+)\s*(==|!=|<=|>=|<|>)\s*(.+?)\s*$`)
	condOps  = map[string]reasonr.CondOp{"==": reasonr.OpEq, "!=": reasonr.OpNe, "<": reasonr.OpLt, "<=": reasonr.OpLe, ">": reasonr.OpGt, ">=": reasonr.OpGe}
)

// QueryRows runs an operator's search and gives its rows as canonical
// JSON, each with its id.
func (e *Engine) QueryRows(ctx context.Context, tenant port.Tenant, text, operator string) ([]string, error) {
	mt := searchRE.FindStringSubmatch(text)
	if mt == nil {
		return nil, errors.New(`a search: [Type].where(field == value && …).sort(field, -field).limit(n)`)
	}
	interp, err := e.Programs.Interpreter(tenant)
	if err != nil {
		return nil, err
	}
	s := interp.Schema()
	ti := s.Lookup(mt[1])
	if ti == nil {
		return nil, fmt.Errorf("the model has no type %s", mt[1])
	}
	vals := codecs.JSONOf(s, codecs.Options{})
	a := reasonr.NewArena()
	spec := &reasonr.FindSpec{Type: ti.Ref, Index: reasonr.NoIndex, Limit: 20, Cursor: reasonr.None}
	field := func(name string) (int, error) {
		if i := slices.IndexFunc(ti.Fields, func(f reasonr.FieldInfo) bool { return f.Name == name }); i >= 0 {
			return i, nil
		}
		return 0, fmt.Errorf("%s has no field %s", ti.Name, name)
	}
	for _, st := range stepRE.FindAllStringSubmatch(mt[2], -1) {
		switch st[1] {
		case "where":
			for _, part := range strings.Split(st[2], "&&") {
				c := condRE.FindStringSubmatch(part)
				if c == nil {
					return nil, fmt.Errorf("a condition %q: field op value", strings.TrimSpace(part))
				}
				i, err := field(c[1])
				if err != nil {
					return nil, err
				}
				ft := ti.Fields[i].Type
				ft.Optional = false
				v, err := vals.Decode(a, ft, []byte(c[3]))
				if err != nil {
					if v, err = vals.Decode(a, ft, []byte(strconv.Quote(strings.Trim(c[3], `"`)))); err != nil {
						return nil, fmt.Errorf("%s: %q is not a value of its type", c[1], c[3])
					}
				}
				spec.Where = append(spec.Where, reasonr.Cond{Field: reasonr.FieldPath{ti.Fields[i].Ref}, Op: condOps[c[2]], Value: v})
			}
		case "sort":
			for _, k := range strings.Split(st[2], ",") {
				k = strings.TrimSpace(k)
				desc := strings.HasPrefix(k, "-")
				i, err := field(strings.TrimPrefix(k, "-"))
				if err != nil {
					return nil, err
				}
				spec.Sort = append(spec.Sort, reasonr.SortKey{Field: reasonr.FieldPath{ti.Fields[i].Ref}, Desc: desc})
			}
		case "limit":
			n, err := strconv.Atoi(strings.TrimSpace(st[2]))
			if err != nil || n < 1 || n > 1000 {
				return nil, fmt.Errorf("limit %q: from 1 to 1000", st[2])
			}
			spec.Limit = n
		default:
			return nil, fmt.Errorf("a search step %s: where, sort or limit", st[1])
		}
	}
	rows, err := e.Store.Find(ctx, tenant, a, spec)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, rec := range a.Elems(rows.Records) {
		fields := a.Elems(rec)
		id := fields[len(fields)-1]
		state, err := vals.AppendFields(nil, a, ti.Fields, a.Record(ti.Ref, fields[:len(fields)-1]...))
		if err != nil {
			return nil, err
		}
		idJSON, err := vals.Append(nil, a, storekit.IDType(ti.Ref), id)
		if err != nil {
			return nil, err
		}
		out = append(out, `{"id":`+string(idJSON)+`,"state":`+string(state)+`}`)
	}
	e.Log.Warn("an operator searched", "tenant", string(tenant), "search", text, "rows", len(out), "operator", operator)
	return out, nil
}

// CallOptions are a command or a query an operator sends as someone.
type CallOptions struct {
	Tenant port.Tenant
	// As is the actor (Type:id); Roles the roles the caller holds.
	As    string
	Roles []string
	// Target is Type:id.Command or Type.Query; Args its arguments' JSON.
	Target   string
	Args     string
	Operator string
}

// CallAs sends a command or a query as someone (reasonrd call): the
// unit's history names the operator beside the actor, and the log keeps
// the call. It answers as the API does: a command's errors or position, a
// query's result.
func (e *Engine) CallAs(ctx context.Context, o CallOptions) (string, error) {
	if o.Operator == "" {
		return "", errors.New("a call names its operator")
	}
	if o.As == "" && len(o.Roles) == 0 {
		return "", errors.New("a call is someone's: --as Type:id or --role r")
	}
	interp, err := e.Programs.Interpreter(o.Tenant)
	if err != nil {
		return "", err
	}
	s := interp.Schema()
	vals := codecs.JSONOf(s, codecs.Options{})
	a := reasonr.NewArena()
	caller := reasonr.Caller{Kind: reasonr.CallerUser, Roles: o.Roles, Subject: reasonr.None, Tenant: string(o.Tenant)}
	if o.As != "" {
		typ, id, ok := strings.Cut(o.As, ":")
		at := s.Lookup(typ)
		if !ok || at == nil || at.Kind != reasonr.TypeActor {
			return "", fmt.Errorf("--as %q: an actor of the model, Type:id", o.As)
		}
		v, err := parseID(vals, a, at.Ref, id)
		if err != nil {
			return "", fmt.Errorf("--as %q: %w", o.As, err)
		}
		caller.Actor, caller.Subject = at.Ref, v
	}
	target, method, ok := cutLast(o.Target, ".")
	if !ok {
		return "", errors.New("the target: Type:id.Command or Type.Query")
	}
	typ, id, hasID := strings.Cut(target, ":")
	ti := s.Lookup(typ)
	if ti == nil {
		return "", fmt.Errorf("the model has no type %s", typ)
	}
	mi := ti.Method(method)
	if mi == nil || !mi.Public {
		return "", fmt.Errorf("%s has no public command or query %s", ti.Name, method)
	}
	raw := o.Args
	if strings.TrimSpace(raw) == "" {
		raw = "{}"
	}
	args, err := vals.DecodeArgs(a, mi.Params, []byte(raw))
	if err != nil {
		return "", fmt.Errorf("the arguments: %w", err)
	}
	e.Log.Warn("an operator sends a call as someone", "tenant", string(o.Tenant), "call", o.Target, "as", o.As, "roles", strings.Join(o.Roles, ","), "operator", o.Operator)
	ctx = kind.WithOperator(ctx, o.Operator)
	switch mi.Kind {
	case reasonr.MethodCommand:
		if !hasID {
			return "", errors.New("a command's target: Type:id.Command")
		}
		v, err := parseID(vals, a, ti.Ref, id)
		if err != nil {
			return "", err
		}
		res, err := e.Executor.Command(ctx, &kind.CommandRequest{Tenant: o.Tenant, Call: reasonr.CommandCall{Entity: ti.Ref, ID: v, Command: mi.Ref, Args: args, Arena: a, Caller: caller}})
		if err != nil {
			return "", err
		}
		defer res.Release()
		if len(res.Errors) > 0 {
			return businessErrors(res.Errors), nil
		}
		return fmt.Sprintf(`{"status":"accepted","position":%d}`, res.Position), nil
	case reasonr.MethodQuery:
		call := reasonr.QueryCall{Type: ti.Ref, Query: mi.Ref, Args: args, Arena: a, Caller: caller, Now: time.Now().UTC()}
		// A stream's items, a line each, as the API answers by default
		// (NDJSON).
		var lines []string
		if mi.Stream && mi.Result != nil {
			call.Stream = func(ia *reasonr.Arena, item reasonr.Value) error {
				b, err := vals.Append(nil, ia, *mi.Result, item)
				lines = append(lines, string(b))
				return err
			}
		}
		out, err := e.Executor.Query(ctx, &kind.QueryRequest{Tenant: o.Tenant, Call: call})
		if err != nil {
			return "", err
		}
		defer out.Release()
		if len(out.Errors) > 0 {
			return businessErrors(out.Errors), nil
		}
		if call.Stream != nil {
			return strings.Join(lines, "\n"), nil
		}
		if mi.Result == nil {
			return "null", nil
		}
		b, err := vals.Append(nil, out.Arena, *mi.Result, out.Result)
		return string(b), err
	}
	return "", fmt.Errorf("%s.%s is no command or query", ti.Name, mi.Name)
}

func businessErrors(errs []reasonr.BusinessError) string {
	names := make([]string, len(errs))
	for i, be := range errs {
		names[i] = strconv.Quote(be.Name)
	}
	return `{"status":"rejected","errors":[` + strings.Join(names, ",") + `]}`
}

// cutLast cuts s around the last sep.
func cutLast(s, sep string) (string, string, bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}
