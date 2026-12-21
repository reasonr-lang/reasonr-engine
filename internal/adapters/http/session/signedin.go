package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
)

// DefaultSignedIn is the command the engine calls after a sign-in: the
// authentication module's (reasonr-auth plan 0035, §4.4).
const DefaultSignedIn = "Auth.User.SignedIn"

// SignedIn calls the model's command after each sign-in with the profile
// from the provider's token: the person's own command (command(self)), one
// parameter of a value type whose fields take the token's claims by name
// (emailVerified — email_verified, phone — phone_number). A model without
// the command is left alone; a command that fails does not stop the
// sign-in.
type SignedIn struct {
	X       kind.Executor
	Auth    ports.Authenticator
	Command string // Type.Method; DefaultSignedIn when ""
}

// Call runs the command as the person the access token names.
func (n *SignedIn) Call(ctx context.Context, token string, claims map[string]any) error {
	a := reasonr.GetArena()
	defer reasonr.PutArena(a)
	tenant, caller, err := n.Auth.Authenticate(ctx, ports.Credentials{Scheme: "Bearer", Token: token}, a)
	if err != nil {
		return err
	}
	sc, err := n.X.Schema(tenant)
	if err != nil {
		return err
	}
	name := n.Command
	if name == "" {
		name = DefaultSignedIn
	}
	cut := strings.LastIndexByte(name, '.')
	ti := sc.Lookup(name[:max(cut, 0)])
	if ti == nil || cut < 0 || caller.Subject.Kind != reasonr.KindID || caller.Actor != ti.Ref {
		return nil // the model has no such command, or the token names no such actor
	}
	var mi *reasonr.MethodInfo
	for i := range ti.Methods {
		if m := &ti.Methods[i]; m.Kind == reasonr.MethodCommand && m.Name == name[cut+1:] {
			mi = m
		}
	}
	if mi == nil || len(mi.Params) != 1 || mi.Params[0].Type.Kind != reasonr.KindRecord {
		return nil
	}
	profile := sc.Type(mi.Params[0].Type.Ref)
	if profile == nil {
		return nil
	}
	args := map[string]any{}
	for _, f := range profile.Fields {
		args[f.Name] = claimFor(claims, f)
	}
	data, err := json.Marshal(map[string]any{mi.Params[0].Name: args})
	if err != nil {
		return err
	}
	rec, err := codecs.JSONOf(sc, codecs.Options{}).DecodeArgs(a, mi.Params, data)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	res, err := n.X.Command(ctx, &kind.CommandRequest{Tenant: tenant, Schema: sc,
		Call: reasonr.CommandCall{Entity: ti.Ref, ID: caller.Subject, Command: mi.Ref, Args: rec, Arena: a, Caller: caller}})
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	defer res.Release()
	if len(res.Errors) > 0 {
		return fmt.Errorf("%s: %s", name, res.Errors[0].Name)
	}
	return nil
}

// claimFor is a profile field's value from the token: the claim of its
// name in snake case; a missing one is none, false or "".
func claimFor(claims map[string]any, f reasonr.FieldInfo) any {
	key := snake(f.Name)
	v, ok := claims[key]
	if !ok && key == "phone" {
		v, ok = claims["phone_number"]
	}
	if ok && v != nil {
		return v
	}
	switch {
	case f.Type.Optional:
		return nil
	case f.Type.Kind == reasonr.KindBool:
		return false
	case f.Type.Kind == reasonr.KindString:
		return ""
	}
	return nil
}

func snake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}
