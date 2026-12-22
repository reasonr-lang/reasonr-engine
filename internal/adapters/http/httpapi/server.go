// Package httpapi is the HTTP transport of the ReasonR engine (RFC §31.3,
// §30–31): the model API by schema (commands, queries, canonical JSON),
// notifications to other actors over WebSocket and long polling, the
// OpenAPI of the tenant model and of the integration service contract,
// /healthz, /readyz, /metrics and request logs. The transport depends only
// on port.Executor: it does not know where commands run.
package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/livehub"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/telemetry"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	"github.com/reasonr-lang/reasonr-engine/internal/egress"
	"github.com/reasonr-lang/reasonr-engine/internal/filelink"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/internal/streams"
	"github.com/reasonr-lang/reasonr-engine/internal/testhold"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Options are the transport settings.
type Options struct {
	Addr string // the Serve address, for example ":8080"
	// Codecs are the codecs of the model API besides json (ingress[].codecs).
	Codecs      []port.Codec
	LogRequests bool // log every request
	LongPoll    bool // switch on /api/poll
	// Ready reports readiness for /readyz; nil — always ready.
	Ready func(ctx context.Context) error
	// Drain is how long a stopping server answers /readyz with 503 while
	// it still serves, so that a balancer stops sending it requests before
	// it closes (compiler plan 0046, Z1); 0 — it closes at once.
	Drain time.Duration
	// Metrics serves /metrics; nil — no endpoint.
	Metrics http.Handler
	// MaxBody is the largest request body; 0 — 1 MB.
	MaxBody int64
	// PingInterval is the WebSocket ping; 0 — 30 s.
	PingInterval time.Duration
	// Mount holds extra handlers by path prefix (the test API /_test/).
	Mount map[string]http.Handler
	// MCP is the model's MCP server at POST /mcp (RFC §31.3.2).
	MCP bool
	// Assistant is the apps' assistant at POST /assistant (compiler plan
	// 0045, T4); nil — none.
	Assistant *Assistant
	// Egress guards what the assistant sends its language model and what
	// the tools give an agent over MCP (compiler plan 0054); nil — let
	// through.
	Egress *egress.Guard
	// Files keeps uploaded files (compiler plan 0028): POST /api/files and
	// GET /api/files/{id}; nil — no file routes.
	Files kind.FileStore
	// FileLinks signs the links a query gives its files; a download needs
	// one. nil — files have no links and no download is allowed.
	FileLinks *filelink.Links
	// MaxFile is the largest upload; 0 — 20 MB.
	MaxFile int64
	// Issuers are the authorization servers for the MCP protected resource
	// metadata (/.well-known/oauth-protected-resource, RFC 9728).
	Issuers []string
	// AllPublic opens every public method in /api (test mode); otherwise
	// only those published in the external API contract (RFC §31.3.1).
	AllPublic bool
	// OpenAPI opens every public method in /api in a tenant's data: the
	// training tenants, which their demo fills and only their trainee
	// enters (compiler plan 0059, R3); nil — none.
	OpenAPI func(port.Tenant) bool
	// TimeOffset reports whether a tenant accepts the Reasonr-Time-Offset
	// header (RFC §27.5): every tenant in test mode, otherwise the demo
	// tenants; nil — none.
	TimeOffset func(port.Tenant) bool
	// Holds stop a command with the Reasonr-Test-Hold header after its
	// prepare (test mode, RFC §27.1); nil — the header is refused.
	Holds *testhold.Registry
	// Handlers are handlers that need an executor: built at startup (the
	// app API /app/, adapters/http/appapi). The key is the path pattern.
	Handlers map[string]func(x kind.Executor, deps ports.EdgeDeps) http.Handler
	// Live serves live queries (compiler plan 0027); Live.Changes nil — not.
	Live Live
	// Sessions turn a browser's session cookie into credentials (the
	// engine as BFF, reasonr-auth plan 0035); nil — no sessions.
	Sessions Sessions
}

// Sessions give a request with a session cookie and no credentials of its
// own the session's Authorization; they may renew the cookie on w.
type Sessions interface {
	Authorize(w http.ResponseWriter, r *http.Request)
}

// TimeOffsetHeader is the scenario clock offset: "-30d", "+20s".
const TimeOffsetHeader = "Reasonr-Time-Offset"

// Server is the HTTP API over an executor.
type Server struct {
	inner http.Handler // the routes, for the screens a WebSocket watches
	x     kind.Executor
	auth  ports.Authenticator
	log   *slog.Logger
	opts  Options
	// peers are the proxies to other bounded contexts' processes, by context.
	peers map[string]*httputil.ReverseProxy

	requests port.Counter
	latency  port.Histogram
	apiCalls port.Counter // external API calls by method and version
	meter    *obs.Meter
	views    views // schemas as API versions see them
	apiOnce  sync.Once
	apiMux   *http.ServeMux // /api — for MCP tool calls

	mu     sync.Mutex
	codecs map[*reasonr.Schema]*codecs.Values
	polls  *polls
	deps   ports.EdgeDeps
	lives  *livehub.Hub // live queries; nil — none
	// draining: the server is stopping; /readyz answers 503 and every
	// answer closes its connection.
	draining atomic.Bool
}

var _ ports.Listener = (*Listener)(nil)

// New returns the API server of the executor x.
func New(x kind.Executor, deps ports.EdgeDeps, opts Options) *Server {
	if opts.MaxBody == 0 {
		opts.MaxBody = 1 << 20
	}
	if opts.PingInterval == 0 {
		opts.PingInterval = 30 * time.Second
	}
	if deps.Streams == nil {
		deps.Streams = streams.New()
	}
	s := &Server{x: x, auth: deps.Auth, log: deps.Logger, opts: opts, codecs: map[*reasonr.Schema]*codecs.Values{}, deps: deps}
	if opts.Live.Changes != nil {
		s.lives = livehub.New(opts.Live)
		if deps.Metrics != nil {
			s.lives.SetGauge(obs.GaugeOf(deps.Metrics, obs.LiveSubscribers))
		}
	}
	if s.log == nil {
		s.log = telemetry.Discard()
	}
	m := deps.Metrics
	if m == nil {
		m = ports.Nop{}
	}
	s.requests = obs.CounterOf(m, obs.HTTPRequestsTotal)
	s.latency = obs.HistogramOf(m, obs.HTTPRequestSeconds)
	s.apiCalls = obs.CounterOf(m, obs.APICallsTotal)
	s.meter = obs.New(m, obs.Options{})
	s.polls = newPolls(s)
	return s
}

// apiHandler holds the /api routes (MCP tool calls).
func (s *Server) apiHandler() http.Handler {
	s.apiOnce.Do(func() {
		s.apiMux = http.NewServeMux()
		s.apiMux.HandleFunc("POST /api/{type}/{id}/{method}", s.route("command", s.command))
		s.apiMux.HandleFunc("POST /api/{type}/{method}", s.route("command", s.command))
		s.apiMux.HandleFunc("GET /api/{type}/{method}", s.route("query", s.query))
	})
	return s.apiMux
}

// Handler returns the handler of every route.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	if s.opts.Assistant != nil {
		mux.HandleFunc("POST /assistant", s.route("assistant", s.assistant))
	}
	if s.opts.MCP {
		mux.HandleFunc("POST /mcp", s.route("mcp", s.mcp))
		mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.protectedResource)
		mux.HandleFunc("GET /mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Allow", "POST")
			http.Error(w, "MCP: POST only — the server opens no event stream", http.StatusMethodNotAllowed)
		})
	}
	mux.HandleFunc("POST /api/{type}/{id}/{method}", s.route("command", s.command))
	mux.HandleFunc("POST /api/{type}/{method}", s.route("command", s.command)) // a create command
	mux.HandleFunc("GET /api/{type}/{method}", s.route("query", s.query))
	mux.HandleFunc("GET /api/ws", s.route("ws", s.websocket))
	mux.HandleFunc("POST /api/_streams/{system}/{stream}", s.route("stream", s.streamPost))
	if s.opts.Files != nil {
		mux.HandleFunc("POST /api/files", s.route("files", s.upload))
		mux.HandleFunc("GET /api/files/{id}", s.route("files", s.download))
	}
	if s.opts.LongPoll {
		mux.HandleFunc("GET /api/poll", s.route("poll", s.poll))
	}
	mux.HandleFunc("GET /_operator/telemetry", s.route("operator", s.operatorTelemetry))
	mux.HandleFunc("POST /_operator/telemetry", s.route("operator", s.operatorTelemetry))
	mux.HandleFunc("DELETE /_operator/telemetry", s.route("operator", s.operatorTelemetry))
	mux.HandleFunc("GET /openapi.json", s.route("openapi", s.openapi))
	mux.HandleFunc("GET /openapi/integrations.json", s.route("openapi", s.integrationsOpenAPI))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if s.draining.Load() {
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		if s.opts.Ready != nil {
			if err := s.opts.Ready(r.Context()); err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	if s.opts.Metrics != nil {
		mux.Handle("GET /metrics", s.opts.Metrics)
	}
	for prefix, h := range s.opts.Mount {
		mux.Handle(prefix, h)
	}
	for pattern, f := range s.opts.Handlers {
		mux.Handle(pattern, f(s.x, s.deps))
	}
	var h http.Handler = mux
	s.inner = mux // the live screens a WebSocket watches (wswatch.go)
	if sess := s.opts.Sessions; sess != nil {
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sess.Authorize(w, r)
			mux.ServeHTTP(w, r)
		})
	}
	if s.deps.Forward != nil {
		h = forwardWrites(s.deps.Forward, h)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.draining.Load() {
			// A client keeping its connection would come back here: it
			// reconnects through the balancer to another process.
			w.Header().Set("Connection", "close")
		}
		h.ServeHTTP(w, r)
	})
}

// forwarded forwards a call of a type whose bounded context another
// process serves (contexts.<C>.at, compiler plan 0050) to it; false — this
// process serves it.
func (s *Server) forwarded(w http.ResponseWriter, r *http.Request, typ string) bool {
	cx, _, ok := strings.Cut(typ, ".")
	if !ok || len(s.deps.Peers) == 0 {
		return false
	}
	u := s.deps.Peers[cx]
	if u == nil {
		return false
	}
	s.mu.Lock()
	if s.peers == nil {
		s.peers = map[string]*httputil.ReverseProxy{}
	}
	p := s.peers[cx]
	if p == nil {
		p = httputil.NewSingleHostReverseProxy(u)
		p.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, "the process of bounded context "+cx+" is unavailable: "+err.Error(), http.StatusServiceUnavailable)
		}
		if s.deps.PeerTLS != nil {
			t := http.DefaultTransport.(*http.Transport).Clone()
			t.TLSClientConfig = s.deps.PeerTLS
			p.Transport = t
		}
		s.peers[cx] = p
	}
	s.mu.Unlock()
	p.ServeHTTP(w, r)
	return true
}

// forwardWrites is a gateway's handler (compiler plan 0049, T4): the
// requests that read — the queries, the live queries, the WebSockets, the
// screens' data, the files' downloads — are served here, the others (the
// commands, the uploads, the sign-ins) go to the api role at api.
func forwardWrites(api *url.URL, local http.Handler) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(api)
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		http.Error(w, "the gateway's api role is unavailable: "+err.Error(), http.StatusServiceUnavailable)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			local.ServeHTTP(w, r)
		default:
			proxy.ServeHTTP(w, r)
		}
	})
}

// codec returns the schema's canonical JSON.
func (s *Server) codec(sc *reasonr.Schema) *codecs.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.codecs[sc]
	if c == nil {
		c = codecs.JSONOf(sc, codecs.Options{})
		s.codecs[sc] = c
	}
	return c
}

// codecIn is the schema's canonical JSON for a response to the tenant: a
// file carries the signed link to its content.
func (s *Server) codecIn(sc *reasonr.Schema, tenant port.Tenant) *codecs.Values {
	c := s.codec(sc)
	if s.opts.FileLinks == nil {
		return c
	}
	return c.WithFileURL(func(id string) string { return s.opts.FileLinks.URL(tenant, id) })
}

// call is the request state for the log and metrics: the handler fills it.
type call struct {
	tenant   port.Tenant
	method   string // the model's method by full name; "" — not a call of one
	caller   string
	acting   string // the caller acting as caller (X-Reasonr-Act-As); "" — none
	actingBy reasonr.Caller
	position port.Position
	incident string
	status   int
}

type statusWriter struct {
	http.ResponseWriter
	c *call
}

func (w *statusWriter) WriteHeader(code int) {
	if w.c.status == 0 {
		w.c.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.c.status == 0 {
		w.c.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap gives http.ResponseController access to the original writer
// (Hijack for WebSocket, Flush).
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// route wraps a handler: metrics, the request log.
func (s *Server) route(name string, h func(http.ResponseWriter, *http.Request, *call)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		c := &call{}
		// An app's or an integration service's traceparent: the call continues
		// its trace (compiler plan 0048, §4).
		if tp := r.Header.Get("traceparent"); tp != "" {
			r = r.WithContext(obs.FromHeader(r.Context(), tp))
		}
		if app := r.Header.Get("X-Reasonr-App"); app != "" {
			r = r.WithContext(obs.WithOrigin(r.Context(), app, r.Header.Get("X-Reasonr-Screen")))
		}
		if v := r.Header.Get(TimeOffsetHeader); v != "" {
			// The scenario clock offset (RFC §27.5): authenticate checks the tenant.
			d, err := ports.ParseOffset(v)
			if err != nil {
				http.Error(w, TimeOffsetHeader+": "+err.Error(), http.StatusBadRequest)
				return
			}
			r = r.WithContext(port.WithOffset(r.Context(), d))
		}
		if name := r.Header.Get(testhold.Header); name != "" {
			// A test holds the command after its prepare (RFC §27.1, meanwhile).
			if s.opts.Holds == nil {
				http.Error(w, testhold.Header+": commands are held only in test mode", http.StatusBadRequest)
				return
			}
			after, done := s.opts.Holds.Hook(name)
			defer done()
			ctx := r.Context()
			r = r.WithContext(kind.WithAfterPrepare(ctx, func() { after(ctx) }))
		}
		h(&statusWriter{ResponseWriter: w, c: c}, r, c)
		if c.status == 0 {
			c.status = http.StatusOK
		}
		d := time.Since(start)
		s.requests.Add(1, name, statusText(c.status))
		s.latency.Observe(d.Seconds(), name)
		ctx := obs.WithCall(r.Context(), c.tenant, c.method)
		if s.opts.LogRequests || c.incident != "" || s.log.Enabled(ctx, slog.LevelInfo) {
			attrs := []any{"http", r.Method, "path", r.URL.Path, "status", c.status, "duration", d}
			if c.method != "" {
				attrs = append(attrs, "method", c.method)
			}
			if c.tenant != "" {
				attrs = append(attrs, "tenant", string(c.tenant))
			}
			if c.caller != "" {
				attrs = append(attrs, "caller", c.caller)
			}
			if c.position != 0 {
				attrs = append(attrs, "position", uint64(c.position))
			}
			if c.incident != "" {
				attrs = append(attrs, "incident", c.incident)
			}
			s.log.InfoContext(ctx, "request", attrs...)
		}
	}
}

func statusText(code int) string {
	b := [3]byte{byte('0' + code/100%10), byte('0' + code/10%10), byte('0' + code%10)}
	return string(b[:])
}

// fail answers 500 and logs the fault with an incident id: the details
// (the place in the model, the stack) go only to the log.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, c *call, err error) {
	if port.Unavailable(err) { // a switchover, a restart: the apps repeat it
		s.log.Warn("the store is unavailable for now", "method", r.Method, "path", r.URL.Path, "tenant", string(c.tenant), "error", err)
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, []byte(`{"status":"failed","error":"unavailable"}`))
		return
	}
	if r.Context().Err() != nil && errors.Is(err, context.Canceled) {
		// The caller went away (a closed connection, a client's timeout):
		// nobody reads the answer, and it is no fault of the engine.
		s.log.InfoContext(r.Context(), "the caller went away", "method", r.Method, "path", r.URL.Path, "tenant", string(c.tenant))
		return
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	c.incident = hex.EncodeToString(b[:])
	obs.Critical(r.Context(), s.log, "execution fault", "incident", c.incident, "method", r.Method, "path", r.URL.Path,
		"tenant", string(c.tenant), "error", err)
	writeJSON(w, http.StatusInternalServerError, []byte(`{"status":"failed","error":"internalError","incident":"`+c.incident+`"}`))
}

func writeJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// Drain marks the server stopping (/readyz answers 503, answers close
// their connections) and waits d while it still serves.
func (s *Server) Drain(d time.Duration) {
	s.draining.Store(true)
	if d > 0 {
		time.Sleep(d)
	}
}

// Listener is the HTTP transport as a ports.Listener: Serve listens on
// Options.Addr until ctx is cancelled, then stops gracefully.
type Listener struct {
	Options Options
	// Listen is an already open socket; nil — net.Listen("tcp", Options.Addr).
	Listen net.Listener
	// TLS serves HTTPS (ingress tls); nil — HTTP.
	TLS *tls.Config
}

// Serve serves the API of the executor x until ctx is cancelled.
func (l *Listener) Serve(ctx context.Context, x kind.Executor, deps ports.EdgeDeps) error {
	s := New(x, deps, l.Options)
	ln := l.Listen
	if ln == nil {
		var err error
		if ln, err = net.Listen("tcp", l.Options.Addr); err != nil {
			return err
		}
	}
	if l.TLS != nil {
		ln = tls.NewListener(ln, l.TLS)
	}
	// The requests' context outlives ctx while the server drains: a
	// request that came in during the drain still runs to its end.
	reqs, stopReqs := context.WithCancel(context.WithoutCancel(ctx))
	defer stopReqs()
	srv := &http.Server{Handler: s.Handler(), BaseContext: func(net.Listener) context.Context { return reqs },
		ReadHeaderTimeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	s.Drain(l.Options.Drain)
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := srv.Shutdown(shut)
	stopReqs() // live queries and long polls: their clients resubscribe elsewhere
	s.polls.close()
	if e := <-done; !errors.Is(e, http.ErrServerClosed) {
		err = errors.Join(err, e)
	}
	return err
}
