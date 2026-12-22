package filelink

import (
	"net/url"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestLinks: a link is valid for its tenant and file until it expires; the
// same secret signs alike in another process, another secret does not.
func TestLinks(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := New([]byte("secret"))
	l.Now = func() time.Time { return now }
	sig := l.Sign("t1", "f1")
	if !l.Valid("t1", "f1", sig) {
		t.Fatal("a fresh link is not valid")
	}
	for _, c := range []struct{ tenant, id, sig string }{
		{"t2", "f1", sig}, {"t1", "f2", sig}, {"t1", "f1", sig + "x"}, {"t1", "f1", "nonsense"},
	} {
		if l.Valid(port.Tenant(c.tenant), c.id, c.sig) {
			t.Errorf("%+v is valid", c)
		}
	}
	other := New([]byte("secret"))
	other.Now = l.Now
	if !other.Valid("t1", "f1", sig) {
		t.Error("another process with the same secret does not take the link")
	}
	if Random().Valid("t1", "f1", sig) {
		t.Error("another key takes the link")
	}
	now = now.Add(TTL + time.Second)
	if l.Valid("t1", "f1", sig) {
		t.Error("an expired link is valid")
	}
	u, _ := url.Parse(l.URL("t1", "f1"))
	if u.Path != "/api/files/f1" || u.Query().Get("tenant") != "t1" || !l.Valid("t1", "f1", u.Query().Get("t")) {
		t.Errorf("URL: %s", u)
	}
}
