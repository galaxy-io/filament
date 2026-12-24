// Package app is the public composition root for a Filament ingestion service.
// It wires the event plane (bus + datastore), tracker, engine, orchestrator,
// and scheduler on a Host and serves the ConnectRPC API, resolving
// source/sink providers at runtime from the process-wide default registry.
// WithNotifier adds webhook delivery.
//
// A deployable binary is therefore just: blank-import the connectors it ships
// (which self-register via init()) and call Run.
//
//	import (
//	    _ "github.com/galaxy-io/filament/connectors/postgres"
//	    "github.com/galaxy-io/filament/app"
//	)
//	func main() { log.Fatal(app.Run(context.Background())) }
//
// The event bus, datastore, and provider registries default to the in-process
// bus, in-memory store, and registry.Default{Sources,Sinks}. Override any of
// them with the With* options:
//
//	bus, _ := nats.New(os.Getenv("NATS_URL"), codec)
//	app.Run(ctx, app.WithBus(bus), app.WithDataStore(pg))
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/galaxy-io/filament"
	alchemysource "github.com/galaxy-io/filament/connectors/alchemy"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/integrations/alchemy"
	"github.com/galaxy-io/filament/internal/modules/engine"
	"github.com/galaxy-io/filament/internal/modules/notifier"
	"github.com/galaxy-io/filament/internal/modules/orchestrator"
	"github.com/galaxy-io/filament/internal/modules/scheduler"
	"github.com/galaxy-io/filament/internal/modules/streamjanitor"
	"github.com/galaxy-io/filament/internal/modules/streamsupervisor"
	"github.com/galaxy-io/filament/internal/modules/tracker"
	"github.com/galaxy-io/filament/internal/modules/usagedata"
	"github.com/galaxy-io/filament/internal/modules/webhookretention"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/runner"
	"github.com/galaxy-io/filament/server"
	"github.com/galaxy-io/filament/transform"
	"github.com/galaxy-io/filament/version"
	"github.com/galaxy-io/filament/webhooks"
	"github.com/galaxy-io/filament/webhooks/inbox"
	"github.com/galaxy-io/filament/worker"
)

// Config is the resolved composition for a run. Zero value is invalid; build it
// with newConfig + options.
type Config struct {
	Bus     eventbus.Bus
	Store   filament.DataStore
	Metrics filament.MetricsStore
	Secrets filament.Secrets
	Sources filament.SourceRegistry
	Sinks   filament.SinkRegistry
	UI      http.Handler
	Log     filament.Logger

	notifierEnabled  bool
	alchemy          *alchemy.Client
	functions        transform.FunctionService
	functionBatch    pipeline.FunctionBatch
	webhookInbox     *inbox.Inbox
	webhookBaseURL   string
	webhookSlots     int
	webhookRetention *webhookretention.Module
	usageData        *usagedata.Module
}

// Option mutates a Config. Options passed to Run override the defaults.
type Option func(*Config)

// WithBus sets the event-plane transport (default: inproc.New()).
func WithBus(b eventbus.Bus) Option { return func(c *Config) { c.Bus = b } }

// WithDataStore sets the run/checkpoint store (default: sqlite.NewMemory()).
func WithDataStore(s filament.DataStore) Option { return func(c *Config) { c.Store = s } }

// WithMetricsStore sets the run metrics query backend (default: none —
// MetricsService answers Unimplemented).
func WithMetricsStore(ms filament.MetricsStore) Option { return func(c *Config) { c.Metrics = ms } }

// WithSources overrides the source registry (default: registry.DefaultSources).
func WithSources(s filament.SourceRegistry) Option { return func(c *Config) { c.Sources = s } }

// WithSinks overrides the sink registry (default: registry.DefaultSinks).
func WithSinks(s filament.SinkRegistry) Option { return func(c *Config) { c.Sinks = s } }

// WithSecrets sets the secrets provider used to resolve secret refs (default: none).
func WithSecrets(s filament.Secrets) Option { return func(c *Config) { c.Secrets = s } }

// WithAlchemy enables the alchemy source and transform steps; a nil client leaves them disabled.
func WithAlchemy(client *alchemy.Client, batch pipeline.FunctionBatch) Option {
	return func(c *Config) {
		if client == nil {
			return
		}
		c.alchemy, c.functions, c.functionBatch = client, client, batch
	}
}

// WithNotifier enables webhook delivery using the configured datastore and secrets.
func WithNotifier() Option { return func(c *Config) { c.notifierEnabled = true } }

// WithWebhookInbox mounts the receiver and starts retention for an already
// provisioned inbox. Sources may use the same inbox for local execution.
func WithWebhookInbox(i *inbox.Inbox, publicBaseURL string, maxInFlight int, retention *webhookretention.Module) Option {
	return func(c *Config) {
		c.webhookInbox, c.webhookBaseURL, c.webhookSlots, c.webhookRetention = i, publicBaseURL, maxInFlight, retention
	}
}

// WithUsageData mounts the anonymous daily usage report.
func WithUsageData(m *usagedata.Module) Option { return func(c *Config) { c.usageData = m } }

// WithUI mounts a handler for the web UI at "/" (default: none). The ui
// package provides one: app.WithUI(ui.Handler(ui.Config{})). ConnectRPC routes take
// precedence; everything else falls through to the UI handler.
func WithUI(h http.Handler) Option { return func(c *Config) { c.UI = h } }

// WithLogger sets the structured logger used by the API and runtime modules.
func WithLogger(log filament.Logger) Option { return func(c *Config) { c.Log = log } }

// newConfig applies opts, then fills what they left unset. Defaults are
// built only when needed so an overridden store is never opened and leaked.
func newConfig(opts ...Option) Config {
	c := Config{Sources: registry.DefaultSources, Sinks: registry.DefaultSinks}
	for _, o := range opts {
		o(&c)
	}
	if c.Bus == nil {
		c.Bus = inproc.New()
	}
	if c.Store == nil {
		c.Store = sqlite.NewMemory()
	}
	return c
}

// Run mounts the ingestion service and serves the ConnectRPC API until ctx is
// cancelled. With no options it uses the in-process bus, in-memory store, and
// registry.Default{Sources,Sinks}, which connectors populate from init(). The
// listen address comes from INGESTION_ADDR (default ":8080").
func Run(ctx context.Context, opts ...Option) error {
	cfg := newConfig(opts...)
	mux, mounted, cleanup, err := compose(ctx, cfg)
	if err != nil {
		return err
	}
	defer cleanup()
	for _, name := range mounted {
		fmt.Println("mounted:", name)
	}

	addr := os.Getenv("INGESTION_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if cfg.UI != nil {
		fmt.Println("ui:", "http://localhost"+addr)
	}
	fmt.Println("connectrpc:", "http://localhost"+addr)
	return serve(ctx, ln, mux)
}

// Serve mounts the same stack as Run on a caller-owned listener and serves it
// until ctx is cancelled. It prints nothing.
func Serve(ctx context.Context, ln net.Listener, opts ...Option) error {
	mux, _, cleanup, err := compose(ctx, newConfig(opts...))
	if err != nil {
		return err
	}
	defer cleanup()
	return serve(ctx, ln, mux)
}

// compose mounts the modules and API onto a mux. cleanup closes the host,
// bus, and store.
func compose(ctx context.Context, cfg Config) (mux *http.ServeMux, mounted []string, cleanup func(), err error) {
	orch := orchestrator.New()
	w := worker.Local(cfg.Sources, cfg.Sinks)
	if cfg.alchemy != nil {
		w = alchemysource.Worker(w, cfg.alchemy)
	}
	apiOptions := []server.Option{server.WithSecrets(cfg.Secrets), server.WithMetricsStore(cfg.Metrics), server.WithLogger(cfg.Log)}
	var receiver *webhooks.Receiver
	if cfg.webhookInbox != nil {
		loader, ok := cfg.Store.(webhooks.EndpointLoader)
		if !ok || cfg.Secrets == nil || cfg.webhookSlots < 1 || cfg.webhookRetention == nil {
			return nil, nil, nil, errors.New("webhook inbox requires endpoint store, secrets, retention, and positive concurrency")
		}
		cache := &webhooks.EndpointCache{Loader: loader, Secrets: cfg.Secrets}
		receiver = &webhooks.Receiver{Endpoints: cache, Inbox: cfg.webhookInbox, Slots: make(chan struct{}, cfg.webhookSlots)}
		apiOptions = append(apiOptions, server.WithWebhookReceiver(server.WebhookReceiver{
			MaxBody: cfg.webhookInbox.MaxBody(), Invalidate: cache.Invalidate, PublicBaseURL: cfg.webhookBaseURL,
		}))
	}
	if cfg.alchemy != nil {
		apiOptions = append(apiOptions, server.WithAlchemy(cfg.alchemy))
	}
	api := server.New(w, cfg.Store, orch, cfg.Bus, apiOptions...)
	scheduleStore, ok := cfg.Store.(filament.ScheduleStore)
	if !ok {
		return nil, nil, nil, fmt.Errorf("datastore %q does not support schedules", cfg.Store.Name())
	}
	timers := timerModules{sched: scheduler.New(scheduleStore), janitor: streamjanitor.New(), tracker: tracker.New()}
	deps := module.Deps{Bus: cfg.Bus, DataStore: cfg.Store, Secrets: cfg.Secrets, Sources: cfg.Sources, Sinks: cfg.Sinks, Worker: w, Log: cfg.Log, Functions: cfg.functions, FunctionBatch: cfg.functionBatch}
	modules := []module.Module{timers.tracker, engine.New(), orch, timers.sched, timers.janitor}
	if cfg.notifierEnabled {
		modules = append(modules, notifier.New())
	}
	if cfg.webhookRetention != nil {
		modules = append(modules, cfg.webhookRetention)
	}
	if cfg.usageData != nil {
		modules = append(modules, cfg.usageData)
	}
	mods, err := module.MountAll(ctx, deps, modules...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("mount: %w", err)
	}
	streamStore, _ := cfg.Store.(filament.ContinuousRunStore)
	streams := streamsupervisor.New(runner.Deps{Bus: cfg.Bus, DataStore: cfg.Store, StreamStore: streamStore, Secrets: cfg.Secrets, Sources: cfg.Sources, Sinks: cfg.Sinks, Log: cfg.Log, Functions: cfg.functions, FunctionBatch: cfg.functionBatch}, nil)
	h := host.New(cfg.Bus)
	ctx, cancel := context.WithCancel(ctx)
	cleanup = func() {
		cancel()
		streams.Close()
		_ = h.Close()
		if c, ok := cfg.Bus.(io.Closer); ok {
			_ = c.Close()
		}
		if c, ok := cfg.Store.(io.Closer); ok {
			_ = c.Close()
		}
	}
	if err := h.Run(ctx, mods...); err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("run: %w", err)
	}
	streams.Start(ctx)
	timers.start(ctx, cfg)
	if receiver != nil {
		api.StartWebhookReconciler(ctx)
	}
	mux = http.NewServeMux()
	if err := api.Mount(mux); err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("mount api: %w", err)
	}
	if receiver != nil {
		receiver.Mount(mux)
	}
	mux.Handle("/version", version.Handler())
	if cfg.UI != nil {
		mux.Handle("/", cfg.UI)
	}
	return mux, h.Mounted(), cleanup, nil
}

// timerModules are the modules compose mounts that a timer drives rather than
// the bus alone.
type timerModules struct {
	sched   *scheduler.Module
	janitor *streamjanitor.Module
	tracker *tracker.Module
}

// start starts the timer-driven modules.
func (t timerModules) start(ctx context.Context, cfg Config) {
	t.sched.Start(ctx)
	t.janitor.Start(ctx)
	t.tracker.Start(ctx)
	if cfg.webhookRetention != nil {
		cfg.webhookRetention.Start(ctx)
	}
	if cfg.usageData != nil {
		cfg.usageData.Start(ctx)
	}
}

// serve runs mux on ln until ctx is cancelled, then shuts down gracefully.
func serve(ctx context.Context, ln net.Listener, mux *http.ServeMux) error {
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		// Handlers (long-lived tails) see the cancel so Shutdown does not wait on them.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err := srv.Shutdown(shutdownCtx)
		if serveErr := <-errc; !errors.Is(serveErr, http.ErrServerClosed) {
			err = errors.Join(err, serveErr)
		}
		return err
	}
}
