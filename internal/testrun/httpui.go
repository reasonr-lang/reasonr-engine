package testrun

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	"github.com/reasonr-lang/reasonr-engine/internal/testwatch"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// For UI drivers (web/driver, RFC §27.3): given, time offset and the
// answers of external systems go through the test API with this driver;
// steps through the UI parse API responses with the same code.

// Tenant is the test's ephemeral tenant.
func (d *HTTPDriver) Tenant() string { return d.tenant }

// Codec is canonical JSON by the model schema.
func (d *HTTPDriver) Codec() *codecs.Values { return d.codec }

// AppendJSON appends the canonical JSON of a value (port.TestAPI).
func (d *HTTPDriver) AppendJSON(dst []byte, a *reasonr.Arena, t reasonr.Type, v reasonr.Value) ([]byte, error) {
	return d.codec.Append(dst, a, t, v)
}

// DecodeJSON decodes a value from canonical JSON (port.TestAPI).
func (d *HTTPDriver) DecodeJSON(a *reasonr.Arena, t reasonr.Type, data []byte) (reasonr.Value, error) {
	return d.codec.Decode(a, t, data)
}

// Auth is the caller's Authorization value in the ephemeral tenant.
func (d *HTTPDriver) Auth(src *reasonr.Arena, c reasonr.Caller) (string, error) {
	return d.auth(src, c)
}

// IDText is the text form of an identifier.
func (d *HTTPDriver) IDText(a *reasonr.Arena, id reasonr.Value) (string, error) {
	return d.idText(a, id)
}

// NewStep is an empty step result in the driver arena.
func (d *HTTPDriver) NewStep() *reasonr.Step { return d.step() }

// Response parses a command response into the step result: errors and
// notifications to the initiator; it remembers the position for after.
func (d *HTTPDriver) Response(st *reasonr.Step, status int, data []byte, caller reasonr.Caller, src *reasonr.Arena) error {
	return d.response(st, status, data, caller, src)
}

// Captured adds to the step the notifications to other actors and external requests.
func (d *HTTPDriver) Captured(ctx context.Context, st *reasonr.Step) error {
	return d.captured(ctx, st)
}

// After is the position of the last command.
func (d *HTTPDriver) After() string { return d.after }

// SetAfter sets the position of the last command (the command went through the UI).
func (d *HTTPDriver) SetAfter(p string) {
	if p != "" {
		d.after = p
	}
}

// DecodeError decodes a business error from an API response into the driver arena.
func (d *HTTPDriver) DecodeError(raw []byte) (reasonr.BusinessError, error) {
	return d.decodeError(raw)
}

// Commands gives the commands people sent through the apps' places in the
// test's tenant from number from, waiting up to wait for one (plan 0036).
func (d *HTTPDriver) Commands(ctx context.Context, from int, wait time.Duration) ([]testwatch.Entry, error) {
	// Its own client: the wait is longer than the driver's timeout, and a
	// step the tester runs meanwhile uses the driver's.
	req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/_test/%s/commands?from=%d&wait=%s", d.base, d.tenant, from, wait), nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: wait + 30*time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /_test/%s/commands: HTTP %d", d.tenant, resp.StatusCode)
	}
	var res struct{ Commands []testwatch.Entry }
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, err
	}
	return res.Commands, nil
}

// Expect sets the identifier the next create command of a type by an actor
// takes in the test's tenant: the entity a step done by hand creates is the
// test's (plan 0036).
func (d *HTTPDriver) Expect(ctx context.Context, a *reasonr.Arena, t reasonr.TypeRef, command, actor string, id reasonr.Value) error {
	raw, err := d.codec.Append(nil, a, reasonr.Type{Kind: reasonr.KindID, Ref: t}, id)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"type": d.s.Type(t).Name, "command": command, "actor": actor, "id": json.RawMessage(raw)})
	return d.call(ctx, "POST", "/_test/"+d.tenant+"/targets", "", body, http.StatusNoContent, nil)
}

// Actor is a caller's actor as Type:id, as the server's journal names it;
// "" — a caller by roles only.
func (d *HTTPDriver) Actor(a *reasonr.Arena, c reasonr.Caller) string {
	if c.Subject.Kind != reasonr.KindID {
		return ""
	}
	id, err := d.idText(a, c.Subject)
	if err != nil {
		return ""
	}
	return d.s.Type(c.Subject.Type).Name + ":" + id
}

// ArgsJSON is a call's arguments as the API takes them: an object of the
// arguments given.
func (d *HTTPDriver) ArgsJSON(a *reasonr.Arena, params []reasonr.FieldInfo, args reasonr.Record) ([]byte, error) {
	return d.args(a, params, args)
}
