package builtin

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/telemetry"
	"github.com/reasonr-lang/reasonr-engine/internal/config"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/registry"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// signer is the engine's key for the tests of the sign-in: tokens and
// client assertions.
type signer struct{}

func (signer) Token(string, port.Tenant, string) (string, error) { return "t", nil }
func (signer) JWKS() []byte                                      { return []byte(`{"keys":[]}`) }
func (signer) Assertion(string, string) (string, error)          { return "a", nil }

// fakes is test mode's fake transport.
type fakes struct{ ports.Transport }

func node(t *testing.T, yaml string) *config.Node {
	t.Helper()
	n, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatalf("%s: %v", yaml, err)
	}
	return n
}

// configCase is a component's configuration and the error it gives ("" —
// none).
type configCase struct {
	yaml, err string
}

func check(t *testing.T, what string, cases []configCase, build func(*config.Node) error) {
	t.Helper()
	for _, c := range cases {
		err := build(node(t, c.yaml))
		switch {
		case c.err == "" && err != nil:
			t.Errorf("%s %s: %v", what, c.yaml, err)
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s %s: %v; want %q", what, c.yaml, err, c.err)
		}
	}
}

// TestAuthConfig: jwt, oidc and keys authentications from their
// configuration, and each mistake named.
func TestAuthConfig(t *testing.T) {
	dir := t.TempDir()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	pub := filepath.Join(dir, "pub.pem")
	_ = os.WriteFile(pub, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600)
	notPEM := filepath.Join(dir, "not.pem")
	_ = os.WriteFile(notPEM, []byte("nothing"), 0o600)
	badKey := filepath.Join(dir, "bad.pem")
	_ = os.WriteFile(badKey, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("x")}), 0o600)
	d := registry.Deps{Logger: telemetry.Discard()}
	for _, typ := range []string{"jwt", "oidc", "keys"} {
		f, err := registry.Auth(typ)
		if err != nil {
			t.Fatal(err)
		}
		var cases []configCase
		switch typ {
		case "jwt":
			cases = []configCase{
				{"{ type: jwt, secret: s, issuer: i, audience: a, leeway: 5s, tenant: { claim: org, default: main, any: \"*\" }, actor: { claim: sub, type: { claim: kind } }, roles: { claim: groups } }", ""},
				{"{ type: jwt, public_key: " + pub + ", actor: { type: Driver } }", ""},
				{"{ type: jwt, jwks: https://id.example/jwks }", ""},
				{"{ type: jwt }", "set secret, secret_env, public_key or jwks"},
				{"{ type: jwt, public_key: " + filepath.Join(dir, "none.pem") + " }", "no such file"},
				{"{ type: jwt, public_key: " + notPEM + " }", "is not PEM"},
				{"{ type: jwt, public_key: " + badKey + " }", "bad.pem"},
				{"{ type: jwt, secret: s, tenant: { any: \"*\" } }", "tenant.any without tenant.claim"},
				{"{ type: jwt, secret: s, tenant: { other: x } }", "other"},
				{"{ type: jwt, secret: s, roles: { other: x } }", "other"},
				{"{ type: jwt, secret: s, leeway: soon }", "leeway"},
				{"{ type: jwt, nope: 1 }", "nope"},
			}
		case "oidc":
			cases = []configCase{
				{"{ type: oidc, issuer: \"https://id.example/realms/{tenant}\", internal: http://keycloak:8080, machine: client_id, audience: a, leeway: 1s, actor: { type: Rider }, roles: { claim: r } }", ""},
				{"{ type: oidc }", "issuer is needed"},
				{"{ type: oidc, issuer: \"https://x/{tenant}/{tenant}\" }", "{tenant} at most once"},
				{"{ type: oidc, issuer: x, leeway: soon }", "leeway"},
				{"{ type: oidc, issuer: x, roles: { nope: 1 } }", "nope"},
				{"{ type: oidc, nope: 1 }", "nope"},
			}
		case "keys":
			cases = []configCase{
				{"{ type: keys, keys: [ { key: k1, tenant: acme, roles: [admin], actor: { type: Driver, id: d1 } } ] }", ""},
				{"{ type: keys }", "a list of keys is needed"},
				{"{ type: keys, keys: [ { tenant: acme } ] }", "set key or key_env"},
				{"{ type: keys, keys: [ { key: k, nope: 1 } ] }", "nope"},
				{"{ type: keys, keys: [ { key: k, actor: { nope: 1 } } ] }", "nope"},
			}
		}
		check(t, typ, cases, func(n *config.Node) error { _, _, err := f(n, d); return err })
	}
	// findOIDC finds the oidc authentication among the engine's.
	o := &auth.OIDC{}
	if findOIDC(auth.Chain{"Bearer": auth.Either{&auth.JWT{}, o}}) != o || findOIDC(o) != o || findOIDC(&auth.JWT{}) != nil {
		t.Error("findOIDC")
	}
}

// TestIntegrationConfig: the http, fake and push transports, and the
// publishers, from their configuration.
func TestIntegrationConfig(t *testing.T) {
	d := registry.Deps{Logger: telemetry.Discard()}
	test := registry.Deps{Logger: telemetry.Discard(), Test: true, Fakes: fakes{}}
	build := func(typ string, d registry.Deps) func(*config.Node) error {
		f, err := registry.Integration(typ)
		if err != nil {
			t.Fatal(err)
		}
		return func(n *config.Node) error { _, err := f(n, d); return err }
	}
	check(t, "http", []configCase{
		{"{ type: http, url: http://pay:8080/, timeout: 2s }", ""},
		{"{ type: http }", "set url"},
		{"{ type: http, url: x, codec: nope }", "nope"},
		{"{ type: http, url: x, timeout: soon }", "timeout"},
		{"{ type: http, nope: 1 }", "nope"},
	}, build("http", d))
	check(t, "fake", []configCase{
		{"{ type: fake }", ""},
		{"{ type: fake, delay: 1ms..3ms }", ""},
		{"{ type: fake, delay: 5ms }", ""},
		{"{ type: fake, delay: soon }", `delay "soon"`},
		{"{ type: fake, delay: 1ms..soon }", `delay "1ms..soon"`},
		{"{ type: fake, delay: 3ms..1ms }", "from the shorter to the longer"},
		{"{ type: fake, nope: 1 }", "nope"},
	}, build("fake", test))
	check(t, "fake", []configCase{{"{ type: fake }", "only for reasonrd --test"}}, build("fake", d))
	check(t, "push", []configCase{
		{"{ type: push, vapid: { subject: \"mailto:ops@example.org\" }, expo: https://exp.host, fields: { token: t, title: ti, body: b, link: l }, ttl: 1h, timeout: 5s }", ""},
		{"{ type: push, vapid: { private: nonsense } }", "integrations push"},
		{"{ type: push, vapid: { nope: 1 } }", "nope"},
		{"{ type: push, fields: { nope: 1 } }", "nope"},
		{"{ type: push, ttl: soon }", "ttl"},
		{"{ type: push, timeout: soon }", "timeout"},
		{"{ type: push, nope: 1 }", "nope"},
	}, build("push", test))

	// the fake's delay: the request waits, a cancelled one does not
	f, _ := registry.Integration("fake")
	tr, err := f(node(t, "{ type: fake, delay: 20ms..30ms }"), registry.Deps{Fakes: sent{}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := tr.Send(context.Background(), &kind.LeasedRequest{}); err != nil || time.Since(start) < 20*time.Millisecond {
		t.Fatalf("a delayed send: %v after %s", err, time.Since(start))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := tr.Send(ctx, &kind.LeasedRequest{}); err == nil {
		t.Fatal("a cancelled send")
	}

	for _, typ := range []string{"log", "memory"} {
		p, err := registry.Publisher(typ)
		if err != nil {
			t.Fatal(err)
		}
		check(t, typ, []configCase{{"{ type: " + typ + " }", ""}, {"{ type: " + typ + ", nope: 1 }", "nope"}}, func(n *config.Node) error {
			pub, err := p(n, d)
			if err == nil {
				err = pub.Publish(context.Background(), []port.Message{{Subject: "s", Data: []byte("{}")}})
			}
			return err
		})
	}
	hub, _ := registry.Hub("memory")
	check(t, "hub", []configCase{{"{ type: memory }", ""}, {"{ type: memory, nope: 1 }", "nope"}}, func(n *config.Node) error { _, err := hub(n, d); return err })
	kms, _ := registry.KMS("memory")
	check(t, "kms", []configCase{{"{ type: memory }", ""}, {"{ type: memory, nope: 1 }", "nope"}}, func(n *config.Node) error { _, err := kms(n, d); return err })
	store, _ := registry.Store("memory")
	check(t, "store", []configCase{{"{ type: memory }", ""}, {"{ type: memory, nope: 1 }", "nope"}, {"{ type: memory, plans: 1 }", "memory:"}},
		func(n *config.Node) error { _, err := store(n, d); return err })
	pres, _ := registry.Recognizer("presidio")
	t.Setenv("REASONR_TEST_PRESIDIO", "http://presidio:3000")
	check(t, "presidio", []configCase{
		{"{ type: presidio, url: http://presidio:3000, languages: [en, de], timeout: 2s }", ""},
		{"{ type: presidio, url_env: REASONR_TEST_PRESIDIO }", ""},
		{"{ type: presidio }", "url, the analyzer's address"},
		{"{ type: presidio, url: x, timeout: soon }", "timeout"},
		{"{ type: presidio, nope: 1 }", "nope"},
	}, func(n *config.Node) error { _, err := pres(n, d); return err })
}

// sent is a transport that sends nothing.
type sent struct{ ports.Transport }

func (sent) Send(context.Context, *kind.LeasedRequest) error { return nil }

// TestListenerConfig: the HTTP ingress from its configuration — TLS, live
// queries, codecs, the log, the assistant, the UI with its sign-in — and
// each mistake named.
func TestListenerConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "help.md"), []byte("# Help\n\nThe help.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := registry.Listener("http")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REASONR_TEST_NO_KEY", "")
	ui := registry.Deps{Logger: telemetry.Discard(), UI: uiCatalog{}, Signer: signer{}, Test: true}
	plain := registry.Deps{Logger: telemetry.Discard(), Signer: signer{}, Delivery: []string{"longpoll"}, TrainingTenants: true}
	build := func(d registry.Deps) func(*config.Node) error {
		return func(n *config.Node) error {
			l, err := f(n, d)
			if err == nil {
				if _, ok := l.(*httpapi.Listener); !ok {
					t.Fatalf("not the HTTP listener: %T", l)
				}
			}
			return err
		}
	}
	check(t, "http", []configCase{
		{"{ type: http, listen: \":0\", drain: 1s, live: { debounce: 50ms, poll: 2s, max: 10 }, codecs: [json], mcp: true, log: { requests: true }, assistant: { model: m, keyEnv: REASONR_TEST_NO_KEY, monthlyTokens: 1000, instructions: " + dir + ", instructionsURL: https://docs.example, lang: en } }", ""},
		{"{ type: http, codec: nope }", "codec"},
		{"{ type: http, codecs: json }", "a list of codec names"},
		{"{ type: http, codecs: [nope] }", "codecs"},
		{"{ type: http, tls: { cert: " + filepath.Join(dir, "none.crt") + ", key: k } }", "ingress tls"},
		{"{ type: http, tls: { nope: 1 } }", "nope"},
		{"{ type: http, live: { nope: 1 } }", "nope"},
		{"{ type: http, live: { debounce: soon } }", "debounce"},
		{"{ type: http, log: { nope: 1 } }", "nope"},
		{"{ type: http, drain: soon }", "drain"},
		{"{ type: http, assistant: { nope: 1 } }", "nope"},
		{"{ type: http, assistant: { instructions: " + filepath.Join(dir, "none") + " } }", "assistant.instructions"},
		{"{ type: http, nope: 1 }", "nope"},
	}, build(plain))
	check(t, "http ui", []configCase{
		{"{ type: http, ui: { dir: /ui, proxy: http://vite:5173, receipts: true, push_key: k, auth: { oidc: { issuer: https://id.example, client_id: app, scopes: [openid] } } } }", ""},
		{"{ type: http, ui: { auth: { session: { public: https://app.example, signed_in: \"\", phone: { client: keycloak } } } } }", ""},
		{"{ type: http, ui: { auth: { session: { public: https://app.example, key: MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=, phone: { verify: { type: twilio, account: a, token: t, service: s, url: http://twilio } } } } } }", ""},
		{"{ type: http, ui: { auth: { session: { public: https://app.example, phone: { verify: { type: twilio, account: a } } } } } }", "account, token and service are needed"},
		{"{ type: http, ui: { auth: { session: { public: https://app.example, phone: { verify: { type: sms } } } } } }", "verify: twilio, or test"},
		{"{ type: http, ui: { auth: { session: { public: https://app.example, phone: { verify: { type: twilio, nope: 1 } } } } } }", "nope"},
		{"{ type: http, ui: { auth: { session: { public: https://app.example, phone: { nope: 1 } } } } }", "nope"},
		{"{ type: http, ui: { auth: { session: { public: https://app.example, key: short } } } }", "32 bytes in base64"},
		{"{ type: http, ui: { auth: { session: {} } } }", "public (the engine's address"},
		{"{ type: http, ui: { auth: { session: { nope: 1 } } } }", "nope"},
		{"{ type: http, ui: { auth: { oidc: { issuer: x } } } }", "issuer and client_id are needed"},
		{"{ type: http, ui: { auth: { oidc: { nope: 1 } } } }", "nope"},
		{"{ type: http, ui: { auth: { nope: 1 } } }", "nope"},
		{"{ type: http, ui: { nope: 1 } }", "nope"},
		{"{ type: http, ui: { themes: x } }", "a map name → tokens"},
		{"{ type: http, ui: { themes: { a: { primary: { x: 1 } } } } }", "a value"},
		{"{ type: http, ui: { map: { nope: 1 } } }", "nope"},
	}, build(ui))
	noKey := ui
	noKey.Test = false
	check(t, "http ui", []configCase{
		{"{ type: http, ui: { auth: { session: { public: https://app.example } } } }", "key or key_env is needed"},
	}, build(noKey))
	noSigner := ui
	noSigner.Signer = nil
	check(t, "http ui", []configCase{
		{"{ type: http, ui: { auth: { session: { public: https://app.example } } } }", "the engine's key is needed"},
	}, build(noSigner))
}

// uiCatalog is a catalog of no interfaces.
type uiCatalog struct{ ports.UICatalog }
