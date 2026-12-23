package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/cmd/internal/boot"
	"github.com/galaxy-io/filament/cmd/internal/connectors"
	"github.com/galaxy-io/filament/cmd/internal/health"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/internal/modules/engine"
	"github.com/galaxy-io/filament/internal/modules/streamsupervisor"
	"github.com/galaxy-io/filament/runner"
	"github.com/galaxy-io/filament/worker"
)

const shutdownTimeout = 10 * time.Second

// serve runs the worker long-lived as the one process that carries every
// driver. With -serve it answers connector calls for the control services,
// which needs no datastore or bus. With -execute it consumes requested runs
// from the event bus and executes them, the way a dispatched Job would, for
// deployments without Kubernetes.
func serve(ctx context.Context, serveConnectors, execute bool) error {
	sources, err := connectors.SourcesFromEnv(nil)
	if err != nil {
		return err
	}
	sinks, err := connectors.SinksFromEnv()
	if err != nil {
		return err
	}
	errCh := make(chan error, 2)
	var log filament.Logger
	var checks []health.Check
	if execute {
		deps, executorChecks, closeExecutor, err := startExecutor(ctx, sources, sinks, errCh)
		if err != nil {
			return err
		}
		defer closeExecutor()
		log, checks = deps.Log, executorChecks
	} else {
		lg, _, _, closeTelemetry, err := boot.Telemetry(ctx)
		if err != nil {
			return err
		}
		defer closeTelemetry()
		log = lg
	}
	log = log.With(filament.Field{Key: "component", Value: "worker"})

	var connectorWorker filament.Worker
	if serveConnectors {
		connectorWorker = worker.Local(sources, sinks)
	}
	handler, healthState := workerHandler(connectorWorker, checks...)
	addr := workerAddress()
	srv := &http.Server{Addr: addr, Handler: otelhttp.NewHandler(handler, "worker"), ReadHeaderTimeout: 10 * time.Second}
	go func() { errCh <- srv.ListenAndServe() }()
	healthState.MarkStarted()
	log.Info("worker started",
		filament.Field{Key: "event.name", Value: "worker.started"},
		filament.Field{Key: "address", Value: addr},
		filament.Field{Key: "serve", Value: serveConnectors},
		filament.Field{Key: "execute", Value: execute},
		filament.Field{Key: "sources", Value: len(sources.Specs())},
		filament.Field{Key: "sinks", Value: len(sinks.Specs())})

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("worker: %w", err)
	case <-ctx.Done():
		log.Info("worker stopping", filament.Field{Key: "event.name", Value: "worker.stopping"})
		healthState.MarkStopping()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// workerHandler keeps connector-serving readiness independent of executor
// dependencies. Execution-only workers retain their dependency checks.
func workerHandler(connectorWorker filament.Worker, checks ...health.Check) (http.Handler, *health.State) {
	if connectorWorker != nil {
		checks = nil
	}
	mux := http.NewServeMux()
	state := health.New(2*time.Second, checks...)
	state.Mount(mux)
	if connectorWorker != nil {
		mux.Handle(worker.Handler(connectorWorker))
	}
	return mux, state
}

// startExecutor mounts the engine over the datastore and event bus and
// supervises continuous attempts in this process. It returns the booted
// dependencies, the readiness checks the executor adds, and a close that
// cancels in-flight work, then releases everything in order.
func startExecutor(parent context.Context, sources filament.SourceRegistry, sinks filament.SinkRegistry, failed chan<- error) (boot.Deps, []health.Check, func(), error) {
	ctx, cancel := context.WithCancel(parent)
	deps, closeDeps, err := boot.FromEnv(ctx)
	if err != nil {
		cancel()
		return boot.Deps{}, nil, nil, err
	}
	// Keep worker locks through shutdown until the engine has joined.
	workerCtx, releaseWorker := context.WithCancel(context.WithoutCancel(ctx))
	if store, ok := deps.Store.(interface {
		WatchDrainWorker(context.Context, chan<- error) error
	}); ok {
		if err := store.WatchDrainWorker(workerCtx, failed); err != nil {
			cancel()
			releaseWorker()
			closeDeps()
			return boot.Deps{}, nil, nil, err
		}
	}
	deps.Sources = sources
	deps.Sinks = sinks
	bus, closeBus, err := boot.Bus()
	if err != nil {
		cancel()
		releaseWorker()
		closeDeps()
		return boot.Deps{}, nil, nil, err
	}
	h, err := boot.Mount(ctx, deps, bus, engine.New())
	if err != nil {
		cancel()
		closeBus()
		releaseWorker()
		closeDeps()
		return boot.Deps{}, nil, nil, err
	}
	streams := streamsupervisor.New(runner.Deps{
		Bus: bus, DataStore: deps.Store, StreamStore: deps.StreamStore, Secrets: deps.Secrets,
		Sources: sources, Sinks: sinks, Log: deps.Log, Tracer: deps.Tracer, Metrics: deps.Metrics,
		Functions: deps.Alchemy.Functions, FunctionBatch: deps.Alchemy.FunctionBatch,
	}, nil)
	streams.Start(ctx)
	checks := []health.Check{deps.Store.Ping, func(ctx context.Context) error {
		if checker, ok := bus.(eventbus.ReadinessChecker); ok {
			return checker.Ready(ctx)
		}
		return nil
	}}
	return deps, checks, func() {
		cancel()
		streams.Close()
		_ = h.Close()
		closeBus()
		releaseWorker()
		closeDeps()
	}, nil
}

func workerAddress() string {
	if addr := os.Getenv("WORKER_ADDR"); addr != "" {
		return addr
	}
	return ":8080"
}
