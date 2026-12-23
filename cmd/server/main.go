// Command server runs the Filament API: it migrates the datastore and ensures
// the default tenant, serves the ConnectRPC surface and the embedded web UI,
// persists pipeline and run submissions, and publishes run.requested facts for
// the control plane to dispatch.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	authn "github.com/galaxy-io/modules/identity"
	access "github.com/galaxy-io/modules/latchkey"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/cmd/internal/boot"
	"github.com/galaxy-io/filament/cmd/internal/health"
	"github.com/galaxy-io/filament/cmd/internal/identity"
	"github.com/galaxy-io/filament/cmd/internal/integrations/alchemy"
	"github.com/galaxy-io/filament/cmd/internal/metricsstore"
	"github.com/galaxy-io/filament/cmd/internal/persistence"
	"github.com/galaxy-io/filament/cmd/internal/uiconfig"
	ctlpg "github.com/galaxy-io/filament/datastore/postgres"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/internal/modules/orchestrator"
	"github.com/galaxy-io/filament/server"
	"github.com/galaxy-io/filament/ui"
	"github.com/galaxy-io/filament/version"
)

func main() {
	migrateOnly := flag.Bool("migrate", false, "run datastore migrations and exit")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, *migrateOnly)
	stop()
	if err != nil {
		slog.Error("server exited",
			"event.name", "server.exited",
			"error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, migrateOnly bool) error {
	if migrateOnly {
		return persistence.MigrateFromEnv(ctx)
	}

	deps, closeDeps, err := boot.ServiceFromEnv(ctx)
	if err != nil {
		return err
	}
	defer closeDeps()
	if deps.Worker, err = boot.RemoteWorker(); err != nil {
		return err
	}
	deps.Worker = deps.Alchemy.Worker(deps.Worker)
	serverLog := deps.Log.With(filament.Field{Key: "component", Value: "server"})

	latchkey, identityProvider, uiConfig, err := configFromEnv(ctx)
	if err != nil {
		return err
	}

	tenantEnsured := ensureDefaultTenant(ctx, deps.Store, serverLog)

	// Health endpoints listen before the NATS connect wait so liveness
	// probes answer while dependencies are still starting.
	addr := serverAddress()
	mux := http.NewServeMux()
	var eventBus eventbus.Bus
	healthState := newServerHealthState(deps.Store, tenantEnsured, func() eventbus.Bus { return eventBus }, latchkey.Ready)
	healthState.Mount(mux)
	mux.Handle("/version", version.Handler())
	srv := &http.Server{
		Addr: addr, Handler: otelhttp.NewHandler(mux, "server"),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
	}
	errCh := make(chan error, 2)
	go func() { errCh <- srv.ListenAndServe() }()
	started := false
	servers := []*http.Server{srv}
	shutdown := serverShutdown(&servers, healthState, serverLog, &started)
	defer func() { _ = shutdown() }()

	eventBus, closeBus, err := boot.Bus()
	if err != nil {
		return err
	}
	defer closeBus()

	metricStore, err := metricsstore.FromEnv(ctx, deps.Store)
	if err != nil {
		return err
	}
	orch := orchestrator.New()
	webhooks, closeWebhooks, err := webhooksFromEnv(ctx, deps.Store, deps.Secrets, deps.Metrics)
	if err != nil {
		return err
	}
	if webhooks != nil {
		defer closeWebhooks()
	}
	api, err := newAPI(ctx, latchkey, deps, eventBus, orch, serverOptions(deps, metricStore, identityProvider, webhooks))
	if err != nil {
		return err
	}
	h, err := boot.Mount(ctx, deps, eventBus, orch)
	if err != nil {
		return err
	}
	defer func() { logHostClose(h.Close(), serverLog) }()

	if err := mountRoutes(mux, api, uiConfig); err != nil {
		return err
	}
	if webhooks != nil {
		servers = append(servers, webhooks.listen(ctx, api, healthState, errCh))
	}
	healthState.MarkStarted()
	started = true
	serverLog.Info("server started",
		filament.Field{Key: "event.name", Value: "server.started"},
		filament.Field{Key: "address", Value: addr},
		filament.Field{Key: "modules", Value: h.Mounted()})

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("server listener: %w", err)
	case <-ctx.Done():
		serverLog.Info("server stopping",
			filament.Field{Key: "event.name", Value: "server.stopping"})
		return shutdown()
	}
}

// configFromEnv reads who may call the API and how the UI is served.
// Latchkey's mode comes first: it decides where roles live, which the
// identity provider needs before it converges its bootstrap tenant. A nil
// provider means auth is disabled, so the API stays unauthenticated and the
// UI renders without a session.
func configFromEnv(ctx context.Context) (*access.Access, authn.Authenticator, ui.Config, error) {
	// Refuse an Alchemy token in a deployment that serves more than one tenant.
	if err := alchemy.RequireOneTenant(os.Getenv); err != nil {
		return nil, nil, ui.Config{}, err
	}
	latchkey, err := latchkeyFromEnv()
	if err != nil {
		return nil, nil, ui.Config{}, err
	}
	identityProvider, err := identity.FromEnv(ctx, latchkey.Roles)
	if err != nil {
		return nil, nil, ui.Config{}, err
	}
	uiConfig, err := uiconfig.FromEnv()
	if err != nil {
		return nil, nil, ui.Config{}, err
	}
	return latchkey, identityProvider, uiConfig, nil
}

// newAPI starts checking the API against Latchkey and builds it with opts.
func newAPI(ctx context.Context, latchkey *access.Access, deps boot.Deps, bus eventbus.Bus, orch *orchestrator.Module, opts []server.Option) (*server.Server, error) {
	ic, err := latchkey.Start(ctx, server.LatchkeyOptions(deps.Store)...)
	if err != nil {
		return nil, err
	}
	return server.New(deps.Worker, deps.Store, orch, bus, append(opts, server.WithLatchkey(ic))...), nil
}

// serverOptions configures the API. A nil identity provider leaves it
// unauthenticated and nil webhooks leave endpoint configuration off.
func serverOptions(deps boot.Deps, metricStore filament.MetricsStore, identityProvider authn.Authenticator, webhooks *webhookReceiver) []server.Option {
	opts := []server.Option{
		server.WithSecrets(deps.Secrets),
		server.WithMetricsStore(metricStore),
		server.WithLogger(deps.Log),
		server.WithDefaultTenant(filament.TenantID(defaultTenantID())),
		server.WithAlchemy(deps.Alchemy.Client),
	}
	if identityProvider != nil {
		opts = append(opts, server.WithIdentity(identityProvider))
	}
	if webhooks != nil {
		opts = append(opts, webhooks.apiOption())
	}
	return opts
}

// mountRoutes serves the API and the UI rendered with uiConfig. Deliveries
// sent to this listener get 404 so senders retry instead of the UI answering
// 200. The receiver listens on WEBHOOK_ADDR.
func mountRoutes(mux *http.ServeMux, api *server.Server, uiConfig ui.Config) error {
	if err := api.Mount(mux); err != nil {
		return err
	}
	mux.Handle("/hooks/", http.NotFoundHandler())
	mux.Handle("/", ui.Handler(uiConfig))
	return nil
}

func newServerHealthState(store filament.DataStore, tenantEnsured *atomic.Bool, bus func() eventbus.Bus, latchkeyReady health.Check) *health.State {
	return health.New(2*time.Second,
		func(ctx context.Context) error {
			if err := store.Ping(ctx); err != nil {
				return err
			}
			if !tenantEnsured.Load() {
				if err := store.EnsureTenant(ctx, filament.TenantID(defaultTenantID()), "Default tenant"); err != nil {
					return err
				}
				tenantEnsured.Store(true)
			}
			return nil
		},
		func(ctx context.Context) error {
			if checker, ok := bus().(eventbus.ReadinessChecker); ok {
				return checker.Ready(ctx)
			}
			return nil
		},
		latchkeyReady,
	)
}

func logHostClose(err error, log filament.Logger) {
	if err != nil {
		log.Warn("server host close failed",
			filament.Field{Key: "event.name", Value: "server.host.close_failed"},
			filament.Field{Key: "error", Value: err.Error()})
	}
}

// ensureDefaultTenant makes one eager attempt; readiness retries while the
// datastore is still starting.
func ensureDefaultTenant(ctx context.Context, store filament.DataStore, log filament.Logger) *atomic.Bool {
	ensured := &atomic.Bool{}
	if err := store.EnsureTenant(ctx, filament.TenantID(defaultTenantID()), "Default tenant"); err != nil {
		log.Warn("default tenant not ensured; readiness will retry",
			filament.Field{Key: "event.name", Value: "server.default_tenant.ensure_deferred"},
			filament.Field{Key: "error", Value: err.Error()})
		return ensured
	}
	ensured.Store(true)
	return ensured
}

func serverAddress() string {
	if addr := os.Getenv("SERVER_ADDR"); addr != "" {
		return addr
	}
	return ":8080"
}

func serverShutdown(servers *[]*http.Server, healthState *health.State, log filament.Logger, started *bool) func() error {
	var once sync.Once
	var shutdownErr error
	return func() error {
		once.Do(func() {
			healthState.MarkStopping()
			shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for _, srv := range *servers {
				shutdownErr = errors.Join(shutdownErr, srv.Shutdown(shutCtx))
			}
			if shutdownErr != nil {
				log.Error("server shutdown failed", shutdownErr,
					filament.Field{Key: "event.name", Value: "server.shutdown_failed"})
				return
			}
			if *started {
				log.Info("server stopped",
					filament.Field{Key: "event.name", Value: "server.stopped"})
			}
		})
		return shutdownErr
	}
}

func defaultTenantID() string {
	if id := os.Getenv("DEFAULT_TENANT_ID"); id != "" {
		return id
	}
	return ctlpg.DefaultTenantID
}
