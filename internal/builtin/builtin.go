// Package builtin registers the core adapters (without external
// dependencies): the in-memory store and hub, the HTTP transport, jwt and
// keys authentication. The package is imported for its init, like
// database/sql drivers.
package builtin

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"log/slog"
	"maps"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/appapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/integration"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/livehub"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/session"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/presidio"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/push"
	"github.com/reasonr-lang/reasonr-engine/internal/bus"
	_ "github.com/reasonr-lang/reasonr-engine/internal/codecs" // the built-in json
	"github.com/reasonr-lang/reasonr-engine/internal/config"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/internal/pii"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/registry"
	"github.com/reasonr-lang/reasonr-engine/internal/training"
	"github.com/reasonr-lang/reasonr-engine/port"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

func init() {
	registry.RegisterStore("memory", func(n *config.Node, d registry.Deps) (any, error) {
		if err := n.Only("type", "plans"); err != nil {
			return nil, err
		}
		plans, err := port.ParsePlans(n) // memory applies the hash plan (compiler plan 0049)
		if err != nil {
			return nil, fmt.Errorf("memory: %w", err)
		}
		st := memory.NewStore(d.Catalog)
		if d.KMS != nil {
			st = memory.NewStoreKMS(d.Catalog, d.KMS)
		}
		st.SetPlans(plans)
		return st, nil
	}, registry.PersonalData)
	registry.RegisterHub("memory", func(n *config.Node, _ registry.Deps) (port.HubLink, error) {
		return nil, n.Only("type")
	})
	registry.RegisterKMS("memory", func(n *config.Node, _ registry.Deps) (port.KMS, error) {
		if err := n.Only("type"); err != nil {
			return nil, err
		}
		return pii.NewMemoryKMS(), nil
	})
	registry.RegisterKMS("local", localKMS)
	// Presidio's analyzer finds personal data in free text (compiler plan
	// 0054): a service in the perimeter.
	registry.RegisterRecognizer("presidio", func(n *config.Node, d registry.Deps) (ports.PIIRecognizer, error) {
		if err := n.Only("type", "url", "url_env", "languages", "timeout"); err != nil {
			return nil, err
		}
		u, err := n.String("url", "")
		if err != nil {
			return nil, err
		}
		if env, err := n.String("url_env", ""); err != nil {
			return nil, err
		} else if env != "" {
			u = os.Getenv(env)
		}
		if u == "" {
			return nil, fmt.Errorf("presidio: url, the analyzer's address (http://presidio:3000)")
		}
		r := &presidio.Recognizer{URL: u}
		if r.Languages, err = n.Strings("languages"); err != nil {
			return nil, err
		}
		timeout, err := n.Duration("timeout", 5*time.Second)
		if err != nil {
			return nil, err
		}
		r.Client = &http.Client{Timeout: timeout}
		return r, nil
	})
	registry.RegisterListener("http", httpListener)
	registry.RegisterAuth("jwt", jwtAuth)
	registry.RegisterAuth("oidc", oidcAuth)
	registry.RegisterAuth("keys", keysAuth)
	registry.RegisterIntegration("http", func(n *config.Node, d registry.Deps) (ports.Transport, error) {
		if err := n.Only("type", "url", "timeout", "codec"); err != nil {
			return nil, err
		}
		c, err := codecOf(n)
		if err != nil {
			return nil, err
		}
		u, err := n.String("url", "")
		if err != nil || u == "" {
			return nil, fmt.Errorf("integrations http: set url")
		}
		timeout, err := n.Duration("timeout", 10*time.Second)
		if err != nil {
			return nil, err
		}
		// A connection per concurrent send: by default two per host stay
		// idle, and the other sends would open new ones.
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConns, tr.MaxIdleConnsPerHost = 0, cmp.Or(d.Workers, 64)
		return &integration.HTTP{URL: strings.TrimRight(u, "/"), Signer: d.Signer, Catalog: d.Catalog, Codec: c,
			Client: &http.Client{Timeout: timeout, Transport: tr}}, nil
	})
	registry.RegisterIntegration("fake", func(n *config.Node, d registry.Deps) (ports.Transport, error) {
		if err := n.Only("type", "delay"); err != nil {
			return nil, err
		}
		if d.Fakes == nil { // C0010
			return nil, fmt.Errorf("the fake transport is only for reasonrd --test")
		}
		// delay: 50ms..200ms — the fake answers after a pause in the range,
		// as the real system would (compiler plan 0052, P4).
		raw, err := n.String("delay", "")
		if err != nil || raw == "" {
			return d.Fakes, err
		}
		lo, hi, err := delayRange(raw)
		if err != nil {
			return nil, fmt.Errorf("delay %q: %w", raw, err)
		}
		return &delayed{Transport: d.Fakes, lo: lo, hi: hi}, nil
	})
	// A request as a push notification (compiler plan 0053, U4): Web Push
	// to a browser's subscription, Expo's service to a phone.
	registry.RegisterIntegration("push", func(n *config.Node, d registry.Deps) (ports.Transport, error) {
		if err := n.Only("type", "vapid", "expo", "fields", "ttl", "timeout"); err != nil {
			return nil, err
		}
		t := &push.Transport{Catalog: d.Catalog}
		if v := n.Get("vapid"); v != nil {
			if err := v.Only("private", "private_env", "subject"); err != nil {
				return nil, err
			}
			key, err := secret(v, "private")
			if err != nil {
				return nil, fmt.Errorf("integrations push: vapid: %w", err)
			}
			subject, err := v.String("subject", "")
			if err != nil {
				return nil, err
			}
			if key == "" && d.Test {
				if key, _, err = push.NewVAPID(); err != nil {
					return nil, err
				}
			}
			if t.VAPID, err = push.ParseVAPID(key, subject); err != nil {
				return nil, fmt.Errorf("integrations push: %w", err)
			}
		}
		var err error
		if t.Expo, err = n.String("expo", ""); err != nil {
			return nil, err
		}
		if f := n.Get("fields"); f != nil {
			if err := f.Only("token", "title", "body", "link"); err != nil {
				return nil, err
			}
			t.Fields = map[string]string{}
			for i, k := range f.Keys {
				t.Fields[k] = f.Values[i].Value
			}
		}
		if t.TTL, err = n.Duration("ttl", 24*time.Hour); err != nil {
			return nil, err
		}
		timeout, err := n.Duration("timeout", 10*time.Second)
		if err != nil {
			return nil, err
		}
		t.Client = &http.Client{Timeout: timeout}
		return t, nil
	})
	registry.RegisterPublisher("log", func(n *config.Node, d registry.Deps) (port.Publisher, error) {
		if err := n.Only("type", "notifications"); err != nil {
			return nil, err
		}
		return &logPublisher{log: d.Logger}, nil
	})
	registry.RegisterPublisher("memory", func(n *config.Node, d registry.Deps) (port.Publisher, error) {
		if err := n.Only("type", "notifications"); err != nil {
			return nil, err
		}
		return &memory.Bus{}, nil
	})
}

// logPublisher is a bus for debugging: messages are written to the log.
type logPublisher struct{ log *slog.Logger }

func (p *logPublisher) Publish(_ context.Context, msgs []port.Message) error {
	for i := range msgs {
		m := &msgs[i]
		p.log.Info("bus", "channel", m.Channel(), "id", bus.ID(m), "subject", m.Subject, "data", string(m.Data))
	}
	return nil
}

func httpListener(n *config.Node, d registry.Deps) (ports.Listener, error) {
	if err := n.Only("type", "listen", "codec", "codecs", "log", "ui", "mcp", "live", "assistant", "drain", "tls"); err != nil {
		return nil, err
	}
	addr, err := n.String("listen", ":8080")
	if err != nil {
		return nil, err
	}
	// tls: { cert, key }: the ingress serves HTTPS with this certificate —
	// the calls other processes forward here (contexts.<C>.at: https://…)
	// cross the network encrypted (compiler plan 0050).
	var tlsConfig *tls.Config
	if t := n.Get("tls"); t != nil {
		if err := t.Only("cert", "key"); err != nil {
			return nil, err
		}
		cert, err := t.String("cert", "")
		if err != nil {
			return nil, err
		}
		key, err := t.String("key", "")
		if err != nil {
			return nil, err
		}
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, fmt.Errorf("ingress tls: %w", err)
		}
		tlsConfig = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	}
	opts := httpapi.Options{Addr: addr, Metrics: d.MetricsHandler, AllPublic: d.Test, Issuers: d.Issuers, Files: d.Files, FileLinks: d.FileLinks,
		Live: httpapi.Live{Changes: d.Changes}, Ready: d.Ready, Egress: d.Egress}
	// drain: how long a stopping process stays out of the balancer while
	// it still serves (compiler plan 0046); 5 s, none in test mode.
	drain := 5 * time.Second
	if d.Test {
		drain = 0
	}
	if opts.Drain, err = n.Duration("drain", drain); err != nil {
		return nil, err
	}
	// Live queries (compiler plan 0027): live: { debounce: 100ms, poll: 5s, max: 1000 }.
	if l := n.Get("live"); l != nil {
		if err := l.Only("debounce", "poll", "max"); err != nil {
			return nil, err
		}
		var err error
		if opts.Live.Debounce, err = l.Duration("debounce", 0); err != nil {
			return nil, err
		}
		if opts.Live.Poll, err = l.Duration("poll", 0); err != nil {
			return nil, err
		}
		if opts.Live.Max, err = l.Int("max", 0); err != nil {
			return nil, err
		}
	}
	// The codecs of the model API by Content-Type and Accept (plan 0021);
	// json always. codec names one.
	if name, err := n.String("codec", "json"); err != nil {
		return nil, err
	} else if name != "json" {
		c, err := registry.Codec(name)
		if err != nil {
			return nil, fmt.Errorf("line %d: codec: %w", n.Get("codec").Line, err)
		}
		opts.Codecs = append(opts.Codecs, c)
	}
	if cs := n.Get("codecs"); cs != nil {
		if cs.Kind != config.List {
			return nil, fmt.Errorf("line %d: codecs: a list of codec names", cs.Line)
		}
		for _, item := range cs.Values {
			c, err := registry.Codec(item.Value)
			if err != nil {
				return nil, fmt.Errorf("line %d: codecs: %w", item.Line, err)
			}
			opts.Codecs = append(opts.Codecs, c)
		}
	}
	// The scenario clock offset — in test mode, for demo tenants (RFC §27.5)
	// and training tenants (compiler plan 0059, R3).
	opts.TimeOffset = func(t port.Tenant) bool { return d.Test || d.Demo[string(t)] || d.TrainingTenants && training.Is(t) }
	if d.TrainingTenants {
		opts.OpenAPI = training.Is
	}
	opts.Holds = d.Holds
	// The MCP server at /mcp (RFC §31.3.2): by ingress.mcp, always in test mode.
	if opts.MCP, err = n.Bool("mcp", d.Test); err != nil {
		return nil, err
	}
	// The apps' assistant (compiler plan 0045, T4): assistant: { model,
	// url, keyEnv, instructions, instructionsURL, lang, monthlyTokens }.
	if as := n.Get("assistant"); as != nil {
		if opts.Assistant, err = assistant(as, d); err != nil {
			return nil, err
		}
	}
	if l := n.Get("log"); l != nil {
		if err := l.Only("requests"); err != nil {
			return nil, err
		}
		if opts.LogRequests, err = l.Bool("requests", false); err != nil {
			return nil, err
		}
	}
	for _, m := range d.Delivery {
		opts.LongPoll = opts.LongPoll || m == "longpoll"
	}
	opts.Mount = map[string]http.Handler{}
	if d.TestAPI != nil {
		opts.Mount["/_test/"] = d.TestAPI
	}
	if d.Signer != nil { // the public keys of the engine's JWT for the integration service
		jwks := d.Signer.JWKS()
		opts.Mount["GET /.well-known/jwks.json"] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/jwk-set+json")
			w.Header().Set("Cache-Control", "max-age=300")
			_, _ = w.Write(jwks)
		})
	}
	if d.UI != nil {
		ui, err := uiOptions(n.Get("ui"), d)
		if err != nil {
			return nil, err
		}
		ui.Assistant = opts.Assistant != nil // the runtime shows the assistant's chat
		var once sync.Once
		var app *appapi.Server
		handler := func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
			once.Do(func() { app = appapi.New(x, deps, ui) })
			return app.Handler()
		}
		opts.Handlers = map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": handler, "/ui/": handler}
		sess, err := sessions(n.Get("ui").Get("auth").Get("session"), d)
		if err != nil {
			return nil, err
		}
		if sess != nil { // the engine signs people in (BFF): /auth/… and the session cookie
			opts.Sessions = sess
			// signed_in: the command after each sign-in; "" — none.
			command, err := n.Get("ui").Get("auth").Get("session").String("signed_in", session.DefaultSignedIn)
			if err != nil {
				return nil, err
			}
			opts.Handlers["/auth/"] = func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
				sess.OIDC = findOIDC(deps.Auth)
				if command != "" { // the model learns the profile after each sign-in
					sess.OnSignIn = (&session.SignedIn{X: x, Auth: deps.Auth, Command: command}).Call
				}
				return sess.Handler()
			}
		}
	}
	return &httpapi.Listener{Options: opts, TLS: tlsConfig}, nil
}

// uiOptions reads ingress[].ui: the runtime build directory and OIDC
// sign-in (RFC §22).
func uiOptions(n *config.Node, d registry.Deps) (appapi.Options, error) {
	opts := appapi.Options{Catalog: d.UI, Test: d.Test, Demo: d.Demo, Training: d.Training, FileLinks: d.FileLinks, Receipts: d.Test, Watch: d.Watch,
		Live: livehub.Options{Changes: d.Changes}}
	opts.Reader, _ = d.State.(kind.Reader) // the sign-in portal lists actors
	if n == nil {
		return opts, nil
	}
	if err := n.Only("dir", "proxy", "auth", "map", "receipts", "mobile", "themes", "theme", "push_key"); err != nil {
		return opts, err
	}
	// The key browsers subscribe to Web Push with (compiler plan 0053, U4):
	// the public one of integrations' push vapid (reasonrd push keys).
	if k, err := n.String("push_key", ""); err != nil {
		return opts, err
	} else {
		opts.PushKey = k
	}
	if err := themes(n, d, &opts); err != nil {
		return opts, err
	}
	// UI receipts (pilot plan F16): on in test mode, otherwise by ui.receipts.
	if r, err := n.Bool("receipts", d.Test); err != nil {
		return opts, err
	} else {
		opts.Receipts = r
	}
	if m := n.Get("map"); m != nil {
		if err := m.Only("tiles", "attribution", "style", "style_dark"); err != nil {
			return opts, err
		}
		tiles := &reasonr.MapTiles{}
		var err error
		if tiles.Tiles, err = m.String("tiles", ""); err != nil {
			return opts, err
		}
		if tiles.Attribution, err = m.String("attribution", ""); err != nil {
			return opts, err
		}
		if tiles.Style, err = m.String("style", ""); err != nil {
			return opts, err
		}
		if tiles.StyleDark, err = m.String("style_dark", ""); err != nil {
			return opts, err
		}
		if tiles.Tiles == "" && tiles.Style == "" {
			return opts, fmt.Errorf("ui.map: tiles (a URL with {z}, {x} and {y}) or style (a MapLibre style) is needed")
		}
		opts.Map = tiles
	}
	var err error
	if opts.Dir, err = n.String("dir", ""); err != nil {
		return opts, err
	}
	if opts.Proxy, err = n.String("proxy", ""); err != nil {
		return opts, err
	}
	a := n.Get("auth")
	if a == nil {
		return opts, nil
	}
	if err := a.Only("oidc", "session"); err != nil {
		return opts, err
	}
	opts.Session = a.Get("session") != nil
	o := a.Get("oidc")
	if o == nil {
		return opts, nil
	}
	if err := o.Only("issuer", "client_id", "scopes"); err != nil {
		return opts, err
	}
	oidc := &appapi.OIDC{}
	if oidc.Issuer, err = o.String("issuer", ""); err != nil {
		return opts, err
	}
	if oidc.ClientID, err = o.String("client_id", ""); err != nil {
		return opts, err
	}
	if oidc.Scopes, err = o.Strings("scopes"); err != nil {
		return opts, err
	}
	if oidc.Issuer == "" || oidc.ClientID == "" {
		return opts, fmt.Errorf("ui.auth.oidc: issuer and client_id are needed")
	}
	opts.OIDC = oidc
	return opts, nil
}

// themes reads ingress[].ui.themes — the brands by name: colour tokens
// (quoted, "#b3261e"), font, radius, density, dark (its colours), logo,
// map_style, map_style_dark — and ui.theme, the apps' theme without a
// tenant's (compiler plan 0053, U3). A theme's contrast is WCAG AA's; a
// tenant's theme is one of them.
func themes(n *config.Node, d registry.Deps, opts *appapi.Options) error {
	if t := n.Get("themes"); t != nil {
		if t.Kind != config.Map {
			return fmt.Errorf("ui.themes: a map name → tokens")
		}
		opts.Themes = map[string]*reasonr.Theme{}
		for i, name := range t.Keys {
			v := t.Values[i]
			th := &reasonr.Theme{Name: name, Tokens: map[string]string{}}
			for j, k := range v.Keys {
				x := v.Values[j]
				switch k {
				case "dark":
					th.Dark = map[string]string{}
					for l, dk := range x.Keys {
						th.Dark[dk] = x.Values[l].Value
					}
				case "logo":
					th.Logo = x.Value
				case "map_style":
					th.MapStyle = x.Value
				case "map_style_dark":
					th.MapStyleDark = x.Value
				default:
					if x.Kind != config.Scalar {
						return fmt.Errorf("ui.themes.%s.%s: a value", name, k)
					}
					th.Tokens[k] = x.Value
				}
			}
			if p := reasonr.ThemeProblems(th); len(p) > 0 {
				return fmt.Errorf("ui.themes.%s: %s", name, strings.Join(p, "; "))
			}
			opts.Themes[name] = th
		}
	}
	if t := n.Get("theme"); t != nil {
		choice, err := config.ThemeChoice(t, "ui.theme")
		if err != nil {
			return err
		}
		opts.Theme = choice
	}
	opts.TenantThemes = d.TenantThemes
	for _, choice := range append([]map[string]string{opts.Theme}, slices.Collect(maps.Values(d.TenantThemes))...) {
		for _, name := range choice {
			if opts.Themes[name] == nil {
				return fmt.Errorf("the theme %s is not in ui.themes", name)
			}
		}
	}
	return nil
}

// sessions reads ingress[].ui.auth.session: the engine signs people in
// through the oidc authentication's provider and keeps their tokens
// (reasonr-auth plan 0035, D2). public is the engine's address as
// browsers see it; key (key_env) encrypts the cookies, 32 bytes in base64,
// random in test mode. The engine's key (integrations.auth, in test mode
// one made at startup) authenticates it to the provider.
func sessions(n *config.Node, d registry.Deps) (*session.Sessions, error) {
	if n == nil {
		return nil, nil
	}
	if err := n.Only("public", "key", "key_env", "signed_in", "phone"); err != nil {
		return nil, err
	}
	s := &session.Sessions{Log: d.Logger, Meter: obs.New(d.Metrics, obs.Options{})}
	var err error
	if s.Public, err = n.String("public", ""); err != nil {
		return nil, err
	}
	if s.Public == "" {
		return nil, fmt.Errorf("ui.auth.session: public (the engine's address as browsers see it) is needed")
	}
	key, err := secret(n, "key")
	if err != nil {
		return nil, fmt.Errorf("ui.auth.session: %w", err)
	}
	switch {
	case key != "":
		if s.Key, err = base64.StdEncoding.DecodeString(key); err != nil || len(s.Key) != 32 {
			return nil, fmt.Errorf("ui.auth.session: key: 32 bytes in base64")
		}
	case d.Test:
		s.Key = make([]byte, 32)
		_, _ = rand.Read(s.Key)
	default:
		return nil, fmt.Errorf("ui.auth.session: key or key_env is needed")
	}
	cs, ok := d.Signer.(session.ClientSigner)
	if !ok {
		return nil, fmt.Errorf("ui.auth.session: the engine's key is needed (integrations.auth)")
	}
	s.Signer = cs
	if p := n.Get("phone"); p != nil {
		if s.Phone, err = phoneSignIn(p, d); err != nil {
			return nil, fmt.Errorf("ui.auth.session.phone: %w", err)
		}
	}
	return s, nil
}

// phoneSignIn reads ui.auth.session.phone: the sign-in by phone on the
// app's own screens (reasonr-auth plan 0035, §4.9). client is the identity
// provider's client id (keycloak); verify is the SMS verification service:
// twilio (account_env, token_env, service), or in test mode none — the
// code is 000000.
func phoneSignIn(n *config.Node, d registry.Deps) (*session.Phone, error) {
	if err := n.Only("client", "verify"); err != nil {
		return nil, err
	}
	p := &session.Phone{}
	var err error
	if p.Client, err = n.String("client", "keycloak"); err != nil {
		return nil, err
	}
	v := n.Get("verify")
	switch typ := config.Type(v); {
	case v == nil && d.Test, typ == "test" && d.Test:
		p.Verifier = session.TestVerifier{Log: d.Logger}
	case typ == "twilio":
		if err := v.Only("type", "account", "account_env", "token", "token_env", "service", "url"); err != nil {
			return nil, err
		}
		t := &session.TwilioVerify{}
		if t.Account, err = secret(v, "account"); err != nil {
			return nil, err
		}
		if t.Token, err = secret(v, "token"); err != nil {
			return nil, err
		}
		if t.Service, err = v.String("service", ""); err != nil {
			return nil, err
		}
		if t.URL, err = v.String("url", ""); err != nil {
			return nil, err
		}
		if t.Account == "" || t.Token == "" || t.Service == "" {
			return nil, fmt.Errorf("verify twilio: account, token and service are needed")
		}
		p.Verifier = t
	default:
		return nil, fmt.Errorf("verify: twilio, or test in test mode")
	}
	return p, nil
}

// findOIDC is the oidc authentication among the engine's.
func findOIDC(a ports.Authenticator) *auth.OIDC {
	switch x := a.(type) {
	case *auth.OIDC:
		return x
	case auth.Chain:
		for _, au := range x {
			if o := findOIDC(au); o != nil {
				return o
			}
		}
	case auth.Either:
		for _, au := range x {
			if o := findOIDC(au); o != nil {
				return o
			}
		}
	case interface{ Unwrap() ports.Authenticator }:
		// The counted sign-ins, the training tenants' own: the provider is
		// inside.
		return findOIDC(x.Unwrap())
	}
	return nil
}

// secret reads the value key or the environment variable key_env.
// localKMS is a master key from the configuration: key, key_env or
// key_file (32 bytes in base64).
func localKMS(n *config.Node, d registry.Deps) (port.KMS, error) {
	if err := n.Only("type", "key", "key_env", "key_file"); err != nil {
		return nil, err
	}
	v, err := secret(n, "key")
	if err != nil {
		return nil, fmt.Errorf("crypto.kms local: %w", err)
	}
	if v == "" {
		file, err := n.String("key_file", "")
		if err != nil {
			return nil, err
		}
		if file == "" {
			return nil, fmt.Errorf("crypto.kms local: set key, key_env or key_file")
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("crypto.kms local: %w", err)
		}
		v = string(data)
	}
	key, err := pii.ParseKey(v)
	if err != nil {
		return nil, fmt.Errorf("crypto.kms local: %w", err)
	}
	if !d.Test {
		d.Logger.Warn("the personal data master key is stored locally (crypto.kms local): use a KMS in production")
	}
	return pii.NewLocalKMS(key)
}

func secret(n *config.Node, key string) (string, error) { return registry.Secret(n, key) }

func claim(n *config.Node, key, def string) (string, error) {
	if c := n.Get(key); c != nil {
		if err := c.Only("claim", "type", "default"); err != nil {
			return "", err
		}
		return c.String("claim", def)
	}
	return def, nil
}

func jwtAuth(n *config.Node, d registry.Deps) (string, ports.Authenticator, error) {
	if err := n.Only("type", "secret", "secret_env", "public_key", "jwks", "issuer", "audience", "leeway",
		"tenant", "actor", "roles"); err != nil {
		return "", nil, err
	}
	j := &auth.JWT{Catalog: d.Catalog}
	var err error
	if j.Issuer, err = n.String("issuer", ""); err != nil {
		return "", nil, err
	}
	if j.Audience, err = n.String("audience", ""); err != nil {
		return "", nil, err
	}
	if j.Leeway, err = n.Duration("leeway", 0); err != nil {
		return "", nil, err
	}
	sec, err := secret(n, "secret")
	if err != nil {
		return "", nil, fmt.Errorf("jwt: %w", err)
	}
	pemPath, _ := n.String("public_key", "")
	jwks, _ := n.String("jwks", "")
	switch {
	case sec != "":
		j.Keys = auth.StaticKey{K: []byte(sec)}
	case pemPath != "":
		data, err := os.ReadFile(pemPath)
		if err != nil {
			return "", nil, fmt.Errorf("jwt: %w", err)
		}
		block, _ := pem.Decode(data)
		if block == nil {
			return "", nil, fmt.Errorf("jwt: %s is not PEM", pemPath)
		}
		key, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return "", nil, fmt.Errorf("jwt: %s: %w", pemPath, err)
		}
		j.Keys = auth.StaticKey{K: key}
	case jwks != "":
		j.Keys = &auth.JWKS{URL: jwks}
	default:
		return "", nil, fmt.Errorf("jwt: set secret, secret_env, public_key or jwks")
	}
	if t := n.Get("tenant"); t != nil {
		if err := t.Only("claim", "default", "any"); err != nil {
			return "", nil, err
		}
		if j.Claims.Tenant, err = t.String("claim", ""); err != nil {
			return "", nil, err
		}
		def, _ := t.String("default", "")
		j.Claims.DefaultTenant = port.Tenant(def)
		// any is the tenant of an external system token for every tenant (RFC §18).
		if j.Claims.AnyTenant, err = t.String("any", ""); err != nil {
			return "", nil, err
		}
		if j.Claims.AnyTenant != "" && j.Claims.Tenant == "" {
			return "", nil, fmt.Errorf("jwt: tenant.any without tenant.claim")
		}
	}
	if j.Claims.Actor, err = claim(n, "actor", "sub"); err != nil {
		return "", nil, err
	}
	if a := n.Get("actor"); a != nil {
		if typ := a.Get("type"); typ != nil && typ.Kind == config.Map {
			if j.Claims.ActorType, err = typ.String("claim", ""); err != nil {
				return "", nil, err
			}
		} else if j.Claims.FixedActor, err = a.String("type", ""); err != nil {
			return "", nil, err
		}
	}
	if j.Claims.Roles, err = claim(n, "roles", "roles"); err != nil {
		return "", nil, err
	}
	return "Bearer", j, nil
}

// oidcAuth is people's sign-in through an OpenID Connect provider
// (reasonr-auth plan 0035): issuer, with {tenant} for an issuer per tenant
// (a Keycloak realm per tenant); the keys from the issuer's discovery.
func oidcAuth(n *config.Node, d registry.Deps) (string, ports.Authenticator, error) {
	if err := n.Only("type", "issuer", "internal", "audience", "leeway", "actor", "roles", "machine"); err != nil {
		return "", nil, err
	}
	o := &auth.OIDC{Catalog: d.Catalog, Issuers: &auth.Issuers{}}
	// internal: the issuer's origin as the engine reaches it, when the
	// public one does not resolve inside (a cluster).
	var err error
	if o.Issuers.Internal, err = n.String("internal", ""); err != nil {
		return "", nil, err
	}
	// machine: the claim of a service account's token (client_id in
	// Keycloak): an external system's caller, roles without an actor.
	if o.Machine, err = n.String("machine", ""); err != nil {
		return "", nil, err
	}
	if o.Issuers.Pattern, err = n.String("issuer", ""); err != nil {
		return "", nil, err
	}
	if o.Issuers.Pattern == "" || strings.Count(o.Issuers.Pattern, "{tenant}") > 1 {
		return "", nil, fmt.Errorf("oidc: issuer is needed, with {tenant} at most once")
	}
	if o.Audience, err = n.String("audience", ""); err != nil {
		return "", nil, err
	}
	if o.Leeway, err = n.Duration("leeway", 0); err != nil {
		return "", nil, err
	}
	if o.Claims.Actor, err = claim(n, "actor", "sub"); err != nil {
		return "", nil, err
	}
	if a := n.Get("actor"); a != nil {
		if o.Claims.FixedActor, err = a.String("type", ""); err != nil {
			return "", nil, err
		}
	}
	if o.Claims.Roles, err = claim(n, "roles", "roles"); err != nil {
		return "", nil, err
	}
	return "Bearer", o, nil
}

func keysAuth(n *config.Node, d registry.Deps) (string, ports.Authenticator, error) {
	if err := n.Only("type", "keys"); err != nil {
		return "", nil, err
	}
	ks := &auth.APIKeys{Catalog: d.Catalog}
	list := n.Get("keys")
	if list == nil || list.Kind != config.List {
		return "", nil, fmt.Errorf("keys: a list of keys is needed")
	}
	for _, k := range list.Values {
		if err := k.Only("key", "key_env", "tenant", "roles", "actor"); err != nil {
			return "", nil, err
		}
		key, err := secret(k, "key")
		if err != nil || key == "" {
			return "", nil, fmt.Errorf("keys: set key or key_env: %v", err)
		}
		id := auth.Identity{}
		t, _ := k.String("tenant", "")
		id.Tenant = port.Tenant(t)
		if id.Roles, err = k.Strings("roles"); err != nil {
			return "", nil, err
		}
		if a := k.Get("actor"); a != nil {
			if err := a.Only("type", "id"); err != nil {
				return "", nil, err
			}
			id.ActorType, _ = a.String("type", "")
			id.ActorID, _ = a.String("id", "")
		}
		ks.Add(key, id)
	}
	return "ApiKey", ks, nil
}

// codecOf returns the codec a component names in codec (plan 0021,
// decision 6); json without it.
func codecOf(n *config.Node) (port.Codec, error) {
	name, err := n.String("codec", "json")
	if err != nil {
		return nil, err
	}
	c, err := registry.Codec(name)
	if err != nil {
		return nil, fmt.Errorf("line %d: %w", n.Line, err)
	}
	return c, nil
}

// assistant reads ingress.assistant: the language model (none: the
// assistant finds the instructions only), its API's address and the
// environment variable of its key, the instructions' directory with the
// address its links take, their language, the month's limit of tokens.
func assistant(n *config.Node, d registry.Deps) (*httpapi.Assistant, error) {
	if err := n.Only("model", "url", "keyEnv", "instructions", "instructionsURL", "lang", "monthlyTokens"); err != nil {
		return nil, err
	}
	as := &httpapi.Assistant{Audit: d.Logger}
	var err error
	if as.Model, err = n.String("model", ""); err != nil {
		return nil, err
	}
	if as.URL, err = n.String("url", ""); err != nil {
		return nil, err
	}
	env, err := n.String("keyEnv", "ANTHROPIC_API_KEY")
	if err != nil {
		return nil, err
	}
	as.Key = os.Getenv(env)
	if as.Model != "" && as.Key == "" {
		// No key, no model: the assistant still finds the instructions.
		if d.Logger != nil {
			d.Logger.Warn("assistant: no key in "+env+": it answers without the language model", "model", as.Model)
		}
		as.Model = ""
	}
	if as.MonthlyTokens, err = n.Int("monthlyTokens", 0); err != nil {
		return nil, err
	}
	dir, err := n.String("instructions", "")
	if err != nil {
		return nil, err
	}
	if dir != "" {
		base, err := n.String("instructionsURL", "")
		if err != nil {
			return nil, err
		}
		lang, err := n.String("lang", "en")
		if err != nil {
			return nil, err
		}
		if as.Instructions, err = httpapi.LoadInstructions(dir, base, lang); err != nil {
			return nil, fmt.Errorf("line %d: assistant.instructions: %w", n.Line, err)
		}
	}
	return as, nil
}

// delayed is a transport that sends after a pause in [lo, hi].
type delayed struct {
	ports.Transport
	lo, hi time.Duration
}

func (t *delayed) Send(ctx context.Context, lr *kind.LeasedRequest) error {
	d := t.lo
	if t.hi > t.lo {
		d += time.Duration(mrand.Int64N(int64(t.hi - t.lo)))
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
	}
	return t.Transport.Send(ctx, lr)
}

// delayRange reads a delay: 50ms, or 50ms..200ms.
func delayRange(s string) (time.Duration, time.Duration, error) {
	a, b, ok := strings.Cut(s, "..")
	lo, err := time.ParseDuration(strings.TrimSpace(a))
	if err != nil {
		return 0, 0, err
	}
	hi := lo
	if ok {
		if hi, err = time.ParseDuration(strings.TrimSpace(b)); err != nil {
			return 0, 0, err
		}
	}
	if lo < 0 || hi < lo {
		return 0, 0, fmt.Errorf("a range from the shorter to the longer")
	}
	return lo, hi, nil
}
