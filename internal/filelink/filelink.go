// Package filelink signs the links to the content of files (compiler plan
// 0028). A query that shows a file gives its link, /api/files/{id} with the
// tenant and a signature that expires: whoever may read the query may read
// the file, and nobody reads one by its id alone. A client passes a file it
// was shown back with the link's signature (id~signature), so a command
// takes it as it takes the caller's own upload.
package filelink

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// TTL is how long a link lives by default.
const TTL = time.Hour

// Links signs and checks the links of one engine; the processes of a
// deployment share the key.
type Links struct {
	key []byte
	// TTL is a link's lifetime; 0 — TTL.
	TTL time.Duration
	// Now is the clock; nil — time.Now.
	Now func() time.Time
}

// New returns the links signed with a key derived from secret: the same
// secret gives the same key in every process.
func New(secret []byte) *Links {
	m := hmac.New(sha256.New, []byte("reasonr file links"))
	m.Write(secret)
	return &Links{key: m.Sum(nil)}
}

// Random returns the links of a process with its own random key: they work
// only in that process.
func Random() *Links {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return New(b)
}

func (l *Links) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l *Links) mac(tenant port.Tenant, id, exp string) string {
	m := hmac.New(sha256.New, l.key)
	m.Write([]byte(string(tenant) + "\x00" + id + "\x00" + exp))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:18])
}

// Sign is the signature of a file's link: its expiry and the mac, exp.mac.
func (l *Links) Sign(tenant port.Tenant, id string) string {
	ttl := l.TTL
	if ttl <= 0 {
		ttl = TTL
	}
	exp := strconv.FormatInt(l.now().Add(ttl).Unix(), 36)
	return exp + "." + l.mac(tenant, id, exp)
}

// Valid reports whether sig signs file id of the tenant and has not expired.
func (l *Links) Valid(tenant port.Tenant, id, sig string) bool {
	exp, mac, ok := strings.Cut(sig, ".")
	if !ok {
		return false
	}
	at, err := strconv.ParseInt(exp, 36, 64)
	if err != nil || l.now().Unix() > at {
		return false
	}
	return hmac.Equal([]byte(mac), []byte(l.mac(tenant, id, exp)))
}

// URL is the link to a file's content: /api/files/{id}?tenant=…&t=….
func (l *Links) URL(tenant port.Tenant, id string) string {
	q := url.Values{"tenant": {string(tenant)}, "t": {l.Sign(tenant, id)}}
	return "/api/files/" + url.PathEscape(id) + "?" + q.Encode()
}
