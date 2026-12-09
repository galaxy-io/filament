package server

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"github.com/galaxy-io/latchkey"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/api/auth/v1/authv1connect"
	"github.com/galaxy-io/filament/api/ingestion/v1/ingestionv1connect"
	"github.com/galaxy-io/filament/api/metrics/v1/metricsv1connect"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/identity"
	"github.com/galaxy-io/filament/integrations/alchemy"
	"github.com/galaxy-io/filament/internal/compile"
	"github.com/galaxy-io/filament/webhooks"
)

type runSubmitter interface {
	Submit(context.Context, filament.RunSubmission) (filament.RunID, error)
}

// Server implements the ingestion Connect API over the worker, store,
// orchestrator, and bus.
type Server struct {
	worker    filament.Worker
	store     filament.DataStore
	orch      runSubmitter
	bus       eventbus.Bus
	secrets   filament.Secrets
	webhooks  webhooks.EndpointStore
	receiver  WebhookReceiver
	schedules filament.PipelineScheduleStore
	compiler  *compile.Compiler
	metrics   filament.MetricsStore
	identity  identity.Authenticator
	alchemy   *alchemy.Client
	runtimes  runtimeCache
	// latchkey checks every request Mount serves, and nothing unless
	// WithLatchkey set it.
	latchkey *latchkey.Interceptor
	// enforced is whether latchkey enforces its decisions, so roles live in
	// Latchkey.
	enforced bool
	// defaultTenant scopes every request when identity is disabled.
	defaultTenant filament.TenantID
	log           filament.Logger
}

// Option configures a Server.
type Option func(*Server)

// WithSecrets sets the secrets provider used to resolve secret refs.
func WithSecrets(secrets filament.Secrets) Option { return func(s *Server) { s.secrets = secrets } }

// WebhookReceiver is what the API needs from this process's webhook receiver.
type WebhookReceiver struct {
	// MaxBody is the largest body the inbox stores. Endpoints may not exceed it.
	MaxBody int64
	// Invalidate drops a cached endpoint after its configuration changes.
	Invalidate func(sourceID string)
	// PublicBaseURL is the origin senders reach, without a trailing slash.
	// Empty means unknown, and the API then returns no delivery URL.
	PublicBaseURL string
}

// WithWebhookReceiver connects endpoint configuration to the local receiver.
func WithWebhookReceiver(w WebhookReceiver) Option { return func(s *Server) { s.receiver = w } }

// WithMetricsStore sets the run metrics query backend. Unset leaves
// MetricsService unimplemented.
func WithMetricsStore(ms filament.MetricsStore) Option { return func(s *Server) { s.metrics = ms } }

// WithIdentity sets the authenticator. Unset leaves the API unauthenticated
// and AuthService unimplemented apart from its config document, the same way
// an unset metrics store leaves MetricsService unimplemented. A full
// identity.Provider also serves AuthService; any other Authenticator leaves
// sign-in upstream and AuthService answers only its config document.
func WithIdentity(a identity.Authenticator) Option { return func(s *Server) { s.identity = a } }

// WithLatchkey checks every request against Latchkey with ic, built for
// mode from NewLatchkeyRegistration. Unset checks nothing, as in off mode.
func WithLatchkey(ic *latchkey.Interceptor, mode latchkey.Mode) Option {
	return func(s *Server) {
		s.latchkey = ic
		s.enforced = mode == latchkey.ModeRemote || mode == latchkey.ModeEmbedded
	}
}

// WithDefaultTenant sets the only tenant available when authentication is
// disabled. Authenticated requests always use the identity provider's tenant.
func WithDefaultTenant(tenant filament.TenantID) Option {
	return func(s *Server) {
		if tenant != "" {
			s.defaultTenant = tenant
		}
	}
}

// WithLogger sets the structured logger used for API diagnostics.
func WithLogger(log filament.Logger) Option {
	return func(s *Server) {
		if log != nil {
			s.log = log.With(filament.Field{Key: "component", Value: "api"})
		}
	}
}

// New returns a Server wired to the given providers. worker answers every
// connector question; the server never holds a driver.
func New(worker filament.Worker, store filament.DataStore, orch runSubmitter, bus eventbus.Bus, opts ...Option) *Server {
	s := &Server{
		worker:        worker,
		store:         store,
		orch:          orch,
		bus:           bus,
		defaultTenant: filament.DefaultTenantID,
		compiler:      &compile.Compiler{Store: store, Worker: worker},
		latchkey:      offLatchkey(store),
	}
	if schedules, ok := store.(filament.PipelineScheduleStore); ok {
		s.schedules = schedules
	}
	if endpointStore, ok := store.(webhooks.EndpointStore); ok {
		s.webhooks = endpointStore
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Mount registers the Connect handlers on mux. AuthService mounts whether
// or not a provider is configured so the UI always has a config document to
// read; with a provider, one interceptor authenticates every procedure that
// is not part of the public session flow. Latchkey's interceptor runs after
// it on every procedure.
func (a *Server) Mount(mux *http.ServeMux) error {
	var opts []connect.HandlerOption
	if a.log != nil {
		opts = append(opts, connect.WithInterceptors(newLoggingInterceptor(a.log)))
	}
	opts = append(opts, connect.WithInterceptors(&authInterceptor{
		provider: a.identity, store: a.store, defaultTenant: a.defaultTenant,
	}))
	// A provider serves AuthService directly. Any other authenticator leaves
	// sign-in upstream, so a stub answers only the config document; without
	// one, a stub keeps the config document answering so the UI can tell
	// auth is off.
	var authHandler authv1connect.AuthServiceHandler = disabledAuth{}
	if p, ok := a.identity.(identity.Provider); ok {
		authHandler = p
	} else if a.identity != nil {
		authHandler = externalAuth{}
	}
	cors := corsMux{mux}
	return errors.Join(
		latchkey.Handle(cors, a.latchkey, ingestionv1connect.NewIngestionServiceHandler, a, opts...),
		latchkey.Handle(cors, a.latchkey, metricsv1connect.NewMetricsServiceHandler, a, opts...),
		latchkey.Handle(cors, a.latchkey, authv1connect.NewAuthServiceHandler, authHandler, opts...),
	)
}

// corsMux mounts each handler behind withCORS.
type corsMux struct{ mux *http.ServeMux }

func (m corsMux) Handle(pattern string, h http.Handler) { m.mux.Handle(pattern, withCORS(h)) }

var _ ingestionv1connect.IngestionServiceHandler = (*Server)(nil)
