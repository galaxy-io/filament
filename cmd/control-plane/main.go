// Command control-plane runs Filament's orchestration loop: it fires due
// schedules, executes or dispatches requested runs per DISPATCH_MODE, and
// folds worker-emitted facts back into Postgres through tracker.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/cmd/internal/boot"
	"github.com/galaxy-io/filament/cmd/internal/dispatch"
	"github.com/galaxy-io/filament/cmd/internal/health"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/internal/modules/notifier"
	"github.com/galaxy-io/filament/internal/modules/reaper"
	"github.com/galaxy-io/filament/internal/modules/scheduler"
	"github.com/galaxy-io/filament/internal/modules/streamjanitor"
	"github.com/galaxy-io/filament/internal/modules/streamsupervisor"
	"github.com/galaxy-io/filament/internal/modules/tracker"
	"github.com/galaxy-io/filament/internal/modules/usagedata"
	"github.com/galaxy-io/filament/internal/modules/webhookretention"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/runner"
	"github.com/galaxy-io/filament/version"
	"github.com/galaxy-io/filament/webhooks/inbox"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx)
	stop()
	if err != nil {
		slog.Error("control-plane exited",
			"event.name", "control_plane.exited",
			"error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	deps, closeDeps, err := boot.FromEnv(ctx)
	if err != nil {
		return err
	}
	defer closeDeps()
	if deps.Worker, err = boot.RemoteWorker(); err != nil {
		return err
	}
	log := deps.Log.With(
		filament.Field{Key: "component", Value: "control-plane"},
	)

	healthMux := http.NewServeMux()
	var eventBus eventbus.Bus
	healthState := health.New(2*time.Second,
		deps.Store.Ping,
		func(ctx context.Context) error {
			if checker, ok := eventBus.(eventbus.ReadinessChecker); ok {
				return checker.Ready(ctx)
			}
			return nil
		},
	)
	healthState.Mount(healthMux)
	healthMux.Handle("/version", version.Handler())
	healthAddr := healthAddress()
	healthSrv := &http.Server{Addr: healthAddr, Handler: healthMux, ReadHeaderTimeout: 10 * time.Second}
	healthErr := make(chan error, 1)
	go func() { healthErr <- healthSrv.ListenAndServe() }()
	defer shutdownHealth(healthSrv, healthState, log)

	eventBus, closeBus, err := boot.Bus()
	if err != nil {
		return err
	}
	defer closeBus()

	dispatcher, err := dispatch.FromEnv()
	if err != nil {
		return err
	}
	scheduleStore, ok := deps.Store.(filament.ScheduleStore)
	if !ok {
		return fmt.Errorf("datastore %q does not support schedules", deps.Store.Name())
	}
	sched := scheduler.New(scheduleStore)
	mods, timers := controlModules(sched, dispatcher)
	retention, err := webhookRetentionFromEnv()
	if err != nil {
		return err
	}
	if retention != nil {
		mods = append(mods, retention)
	}
	mode := dispatchMode()
	reporter := usagedata.New("control-plane", mode)
	mods = append(mods, reporter)
	h, err := boot.Mount(ctx, deps, eventBus, mods...)
	if err != nil {
		return err
	}
	defer func() {
		cancel()
		if err := h.Close(); err != nil {
			log.Warn("control-plane host close failed",
				filament.Field{Key: "event.name", Value: "control_plane.host.close_failed"},
				filament.Field{Key: "error", Value: err.Error()})
		}
	}()
	// Continuous attempts are dispatched like runs; without a dispatcher the
	// long-lived worker supervises them itself.
	if remote, ok := dispatcher.(filament.Dispatcher); ok {
		streams := streamsupervisor.New(runner.Deps{Bus: eventBus, DataStore: deps.Store, StreamStore: deps.StreamStore, Secrets: deps.Secrets, Log: deps.Log}, remote)
		streams.Start(ctx)
		defer streams.Close()
	}
	timers.start(ctx, retention, reporter)
	healthState.MarkStarted()
	log.Info("control-plane started",
		filament.Field{Key: "event.name", Value: "control_plane.started"},
		filament.Field{Key: "dispatch_mode", Value: mode},
		filament.Field{Key: "health_address", Value: healthAddr},
		filament.Field{Key: "modules", Value: h.Mounted()},
	)

	select {
	case <-ctx.Done():
		log.Info("control-plane stopping",
			filament.Field{Key: "event.name", Value: "control_plane.stopping"})
		return nil
	case err := <-healthErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("control-plane health server: %w", err)
	}
}

type controlTimers struct {
	sched   *scheduler.Module
	reap    *reaper.Module
	janitor *streamjanitor.Module
	tracker *tracker.Module
}

func (t controlTimers) start(ctx context.Context, retention *webhookretention.Module, reporter *usagedata.Module) {
	t.sched.Start(ctx)
	reporter.Start(ctx)
	t.reap.Start(ctx)
	if retention != nil {
		retention.Start(ctx)
	}
	t.janitor.Start(ctx)
	t.tracker.Start(ctx)
}

func shutdownHealth(srv *http.Server, state *health.State, log filament.Logger) {
	state.MarkStopping()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Error("control-plane health server shutdown failed", err,
			filament.Field{Key: "event.name", Value: "control_plane.health.shutdown_failed"})
	}
}

func dispatchMode() string {
	if mode := os.Getenv("DISPATCH_MODE"); mode != "" {
		return mode
	}
	return "kubernetes"
}

func healthAddress() string {
	if addr := os.Getenv("HEALTH_ADDR"); addr != "" {
		return addr
	}
	return ":8081"
}

// controlModules assembles the control plane's modules around the dispatcher,
// which is nil under worker dispatch. Both one-shot and long-lived workers emit
// periodic run.heartbeat facts, so the reaper mounts in every dispatch mode:
// with a WorkloadProbe when the dispatcher exposes one (holding live-but-silent
// pods and sweeping finished Requested pods), and in staleness-only mode for
// Running runs when no workload probe exists (worker dispatch).
func controlModules(sched *scheduler.Module, dispatcher module.Module) ([]module.Module, controlTimers) {
	timers := controlTimers{sched: sched, janitor: streamjanitor.New(), tracker: tracker.New()}
	mods := []module.Module{timers.tracker, sched, notifier.New()}
	if dispatcher != nil {
		mods = append(mods, dispatcher)
	}
	var opts []reaper.Option
	if prober, ok := dispatcher.(interface {
		Workload(context.Context, filament.RunID) (filament.Workload, error)
	}); ok {
		opts = append(opts, reaper.WithWorkloadProbe(prober.Workload))
	}
	timers.reap = reaper.NewFromEnv(opts...)
	return append(mods, timers.reap, timers.janitor), timers
}

// webhookRetentionFromEnv returns the inbox retention sweep when webhooks
// are enabled. The server provisions the inbox; this only purges it.
func webhookRetentionFromEnv() (*webhookretention.Module, error) {
	raw := os.Getenv("WEBHOOKS_ENABLED")
	if raw == "" {
		return nil, nil
	}
	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		return nil, fmt.Errorf("WEBHOOKS_ENABLED must be a boolean: %w", err)
	}
	if !enabled {
		return nil, nil
	}
	return webhookretention.NewFromEnv(func(ctx context.Context) (*inbox.Inbox, func(), error) {
		return inbox.Connect(ctx, os.Getenv("NATS_URL"), "filament-webhook-retention")
	})
}
