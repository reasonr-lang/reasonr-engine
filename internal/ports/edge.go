package ports

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net/url"

	"github.com/reasonr-lang/reasonr-compiler"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/obs"
	"github.com/reasonr-lang/reasonr-engine/internal/streams"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Listener is a transport of incoming calls: HTTP, gRPC, TCP, UDP. It
// accepts calls, decodes them with a codec, authenticates them and passes
// them to the executor; it returns notifications to the initiator in the
// command response, to other actors by subscription (Executor.Subscribe).
type Listener interface {
	// Serve serves calls until ctx is cancelled.
	Serve(ctx context.Context, x kind.Executor, deps EdgeDeps) error
}

// EdgeDeps are the shared dependencies of transports.
type EdgeDeps struct {
	Auth Authenticator
	// ActAs lets a caller act as another actor (X-Reasonr-Act-As); nil — no one may.
	ActAs   Impersonator
	Logger  *slog.Logger
	Metrics port.Metrics
	// Tracer makes the calls' spans (compiler plan 0048, §4); nil — none.
	Tracer *obs.Tracer
	// Switches are the logs' and traces' run-time switches the operator
	// API changes (compiler plan 0048, §5); nil — none.
	Switches *obs.Switches
	// Forward, on a gateway (compiler plan 0049), is the api role's address
	// the requests that write go to: the gateway serves the reads, the live
	// queries and the WebSockets; nil — this process serves everything.
	Forward *url.URL
	// Peers are the processes of the bounded contexts this one does not
	// serve (contexts.<C>.at, compiler plan 0050): their calls go there.
	Peers map[string]*url.URL
	// PeerTLS verifies the certificates of the https peers (contexts.<C>.ca);
	// nil — the system's authorities.
	PeerTLS *tls.Config
	// Streams pass the external systems' streams to their subscribers
	// (compiler plan 0065); the model API and the app API share them. nil —
	// the model API makes one.
	Streams *streams.Hub
}

// Credentials are what the caller proves itself with.
type Credentials struct {
	Scheme string // Bearer, ApiKey, Test, mtls
	Token  string
	Peer   string // an address or a certificate subject
	// Tenant is the tenant the caller named itself (X-Reasonr-Tenant):
	// only an external system token for every tenant accepts it
	// (RFC §18); other authenticators ignore it.
	Tenant port.Tenant
}

// ActAsHeader names the actor the caller acts as: "Type:id"; in the app
// API also a bare id, an actor of the app's first actor type.
const ActAsHeader = "X-Reasonr-Act-As"

// Impersonator lets an authenticated caller act as an actor of the model:
// an administrator works in an app as one of its users to see what they
// see. The actor gets no roles. A caller who may not — ErrForbidden; an
// actor that is not one of the model — ErrUnauthenticated.
type Impersonator interface {
	ActAs(ctx context.Context, tenant port.Tenant, by reasonr.Caller, actor string, a *reasonr.Arena) (reasonr.Caller, error)
	// May reports whether by may act as someone in the tenant: the sign-in
	// portal lists the people only to such a caller.
	May(tenant port.Tenant, by reasonr.Caller) bool
}

// Authenticator determines the data tenant and the caller; Subject is in
// the arena a. Not authenticated — ErrUnauthenticated; the credentials are
// valid but do not give what is asked — ErrForbidden.
type Authenticator interface {
	Authenticate(ctx context.Context, cred Credentials, a *reasonr.Arena) (port.Tenant, reasonr.Caller, error)
}
