package session_test

import (
	"context"
	"net/http"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/session"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestSignedIn: after a sign-in the engine calls Auth.User.SignedIn as the
// person, with the profile from the token's claims.
func TestSignedIn(t *testing.T) {
	srv, p, s := engine(t)
	mach, err := reasonr.Build(testmodels.Dir("portal"), reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	programs := kernel.NewPrograms()
	programs.Set("acme", mach)
	store := memory.NewStore(programs)
	k, err := kernel.New(kernel.Config{Programs: programs, Store: store, Timers: store, Hub: memory.NewHub(false),
		Clock: memory.NewClock(memory.DefaultNow)})
	if err != nil {
		t.Fatal(err)
	}
	s.OIDC.Catalog, s.OIDC.Claims = programs, auth.Claims{FixedActor: "Auth.User"}
	s.OnSignIn = (&session.SignedIn{X: k, Auth: s.OIDC}).Call
	p.claims = map[string]any{"phone_number": "+15125550101", "email_verified": true}

	b := browser(t)
	if code, _ := get(t, b, srv.URL+"/auth/login?app=Rider&tenant=acme"); code != http.StatusOK {
		t.Fatalf("sign-in: %d", code)
	}
	a := reasonr.NewArena()
	sc := mach.Schema()
	ti := sc.Lookup("Auth.User")
	id, err := codecs.JSONOf(sc, codecs.Options{}).DecodeIDText(a, ti.Ref, emma)
	if err != nil {
		t.Fatal(err)
	}
	st, _, ok, err := store.Load(context.Background(), port.Tenant("acme"), a, ti.Ref, id)
	if err != nil || !ok {
		t.Fatalf("the user after the sign-in: %v %v", ok, err)
	}
	f := a.Fields(st)
	if a.Text(f[0]) != "Emma Moore" || a.Text(f[1]) != "+15125550101" || f[2].Kind != reasonr.KindBool || !f[2].Bool() {
		t.Fatalf("the profile: %s", a.Format(st.Value()))
	}

	// A model without the command, or a token of another actor: nothing, no error.
	none := &session.SignedIn{X: k, Auth: s.OIDC, Command: "Auth.User.Nope"}
	if err := none.Call(context.Background(), p.sign(p.accessClaims("acme")), nil); err != nil {
		t.Fatalf("no such command: %v", err)
	}
}
