// Package reaper is the zombie-run janitor: on each tick it finds runs stuck
// in Requested or Running with no write in the staleness window — a worker
// that never got admitted, a lost pod, an OOM-killed worker, a crashed engine
// — and emits run.failed so the tracker folds them terminal. Disaster recovery
// only; it plays no part in the normal lifecycle. Partial runs are left alone:
// they hold resumable checkpoints.
package reaper

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/telemetry"
)

const (
	defaultInterval = time.Minute
	// defaultStaleAfter is ten missed heartbeats at the default cadence.
	defaultStaleAfter = 5 * time.Minute
)

// WorkloadProbe reports what the dispatcher can prove about a run's worker.
type WorkloadProbe func(ctx context.Context, run filament.RunID) (filament.Workload, error)

// Module is the staleness sweep over the run store.
type Module struct {
	ds         filament.DataStore
	bus        eventbus.Bus
	log        filament.Logger
	mx         *telemetry.Set
	probe      WorkloadProbe
	drainProbe WorkloadProbe

	interval   time.Duration
	staleAfter time.Duration
}

// Option configures a Module.
type Option func(*Module)

// WithInterval sets the sweep cadence (default 1m).
func WithInterval(d time.Duration) Option { return func(m *Module) { m.interval = d } }

// WithStaleAfter sets how long a Running run may go without a write before it
// is declared dead (default 5m).
func WithStaleAfter(d time.Duration) Option { return func(m *Module) { m.staleAfter = d } }

// WithWorkloadProbe sets the dispatcher probe consulted before each kill. A
// stale run whose workload is still up is held, since the worker may be alive
// with its heartbeats lost, and a Requested run is only judged dead once the
// probe proves its workload ran and finished. Bounded CDC also checks the stream attempt and can repair
// a missing dispatch trigger without a probe.
func WithWorkloadProbe(f WorkloadProbe) Option { return func(m *Module) { m.probe = f } }

// WithDrainProbe also checks for surviving pods before releasing a CDC lease.
func WithDrainProbe(f WorkloadProbe) Option { return func(m *Module) { m.drainProbe = f } }

// New returns an unmounted reaper; providers are injected by Mount and the
// timer is launched by Start.
func New(opts ...Option) *Module {
	m := &Module{interval: defaultInterval, staleAfter: defaultStaleAfter}
	for _, o := range opts {
		o(m)
	}
	return m
}

// NewFromEnv returns an unmounted reaper configured from REAPER_INTERVAL_SECONDS
// and REAPER_STALE_AFTER_SECONDS; unset or invalid values keep the defaults.
// Explicit options win over the environment.
func NewFromEnv(opts ...Option) *Module {
	var envOpts []Option
	if d := envSeconds("REAPER_INTERVAL_SECONDS"); d > 0 {
		envOpts = append(envOpts, WithInterval(d))
	}
	if d := envSeconds("REAPER_STALE_AFTER_SECONDS"); d > 0 {
		envOpts = append(envOpts, WithStaleAfter(d))
	}
	return New(append(envOpts, opts...)...)
}

func envSeconds(key string) time.Duration {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 0
}

var _ module.Module = (*Module)(nil)

// Name identifies this module.
func (m *Module) Name() string { return "reaper" }

// Subscriptions returns none; the reaper is timer-driven, not fact-driven.
func (m *Module) Subscriptions() []host.Subscription { return nil }

// Mount captures the providers this module uses.
func (m *Module) Mount(ctx context.Context, d module.Deps) error {
	m.ds = d.DataStore
	m.bus = d.Bus
	if d.Log != nil {
		m.log = d.Log.With(filament.Field{Key: "component", Value: "reaper"})
	}
	m.mx = d.Metrics
	m.mx.Started(ctx, telemetry.Reaper)
	return nil
}

// Start launches the sweep timer; it runs until ctx is cancelled.
func (m *Module) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(m.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if err := m.reap(ctx, now); err != nil && m.log != nil {
					m.log.Error("reaper sweep failed", err,
						filament.Field{Key: "event.name", Value: "reaper.sweep.failed"})
				}
			}
		}
	}()
}

func (m *Module) candidates(ctx context.Context, now time.Time) ([]filament.RunState, error) {
	statuses := []filament.RunStatus{filament.RunRunning}
	drains, supportsDrains := m.ds.(drainRecovery)
	if m.probe != nil || supportsDrains {
		statuses = append(statuses, filament.RunRequested)
	}
	stale, _, err := m.ds.ListRuns(ctx, filament.RunFilter{
		Status:        statuses,
		UpdatedBefore: now.Add(-m.staleAfter),
	})
	if err != nil {
		return nil, err
	}
	if supportsDrains {
		expired, err := drains.ExpiredDrainRuns(ctx)
		if err != nil {
			return nil, err
		}
		stale = append(stale, expired...)
	}
	return stale, nil
}

// reap fails every stale run the workload evidence says is dead. The kill
// travels the bus as an ordinary run.failed fact, so the tracker remains the
// only writer of terminal state. One run's emit failure doesn't stop the
// sweep; the next tick retries anything still stale.
func (m *Module) reap(ctx context.Context, now time.Time) error {
	stale, err := m.candidates(ctx, now)
	if err != nil {
		return err
	}
	if len(stale) == 0 {
		if m.log != nil {
			m.log.Trace("reaper sweep completed",
				filament.Field{Key: "event.name", Value: "reaper.sweep.completed"},
				filament.Field{Key: "stale_runs", Value: 0})
		}
		return nil
	}
	held := 0
	reaped := 0
	probeFailures := 0
	publishFailures := 0
	for _, r := range stale {
		if r.Request.Options.Execution.Normalize() == filament.ExecutionContinuous {
			continue
		}
		workload := filament.WorkloadAbsent
		probe := m.probe
		if r.Request.Options.DrainToHead && m.drainProbe != nil {
			probe = m.drainProbe
		}
		if probe != nil {
			workload, err = probe(ctx, r.Run)
			if err != nil {
				probeFailures++
				held++
				// Can't prove the workload is gone — hold the kill and let the
				// next tick retry rather than fail a run that may still be live.
				if m.log != nil {
					m.log.Warn("workload probe failed; stale run held",
						filament.Field{Key: "event.name", Value: "reaper.workload_probe.failed"},
						filament.Field{Key: "run_id", Value: string(r.Run)},
						filament.Field{Key: "error", Value: err.Error()})
				}
				continue
			}
		}
		if r.Request.Options.DrainToHead && workload != filament.WorkloadActive {
			fail, err := m.recoverDrain(ctx, r, workload)
			if err != nil {
				held++
				if m.log != nil {
					m.log.Warn("bounded CDC recovery deferred", filament.Field{Key: "run_id", Value: string(r.Run)}, filament.Field{Key: "error", Value: err.Error()})
				}
			}
			if !fail || err != nil {
				continue
			}
		} else if !dead(r.Status, workload) {
			held++
			if m.log != nil {
				m.log.Debug("stale run held",
					filament.Field{Key: "event.name", Value: "reaper.run.held"},
					filament.Field{Key: "run_id", Value: string(r.Run)},
					filament.Field{Key: "status", Value: int(r.Status)},
					filament.Field{Key: "workload", Value: workload.String()},
					filament.Field{Key: "stale_since", Value: r.UpdatedAt.UTC().Format(time.RFC3339)})
			}
			continue
		}
		err := events.Emit(ctx, m.bus, events.RunFailed,
			events.Envelope{Tenant: r.Tenant, Run: r.Run, At: now},
			events.RunFailedEvent{
				Error:     fmt.Sprintf("reaped: no progress since %s", r.UpdatedAt.UTC().Format(time.RFC3339)),
				ErrorType: telemetry.ErrorTypeWorkerLost,
			})
		if err != nil {
			publishFailures++
			if m.log != nil {
				m.log.Error("reaped run failure event publish failed", err,
					filament.Field{Key: "event.name", Value: "reaper.run_failed.publish_failed"},
					filament.Field{Key: "run_id", Value: string(r.Run)})
			}
			continue
		}
		if m.log != nil {
			m.log.Info("stale run reaped",
				filament.Field{Key: "event.name", Value: "reaper.run.reaped"},
				filament.Field{Key: "run_id", Value: string(r.Run)},
				filament.Field{Key: "pipeline_id", Value: r.Request.PipelineID},
				filament.Field{Key: "stale_since", Value: r.UpdatedAt.UTC().Format(time.RFC3339)})
		}
		reaped++
		m.mx.RunReaped(ctx)
	}
	if m.log != nil {
		m.log.Debug("reaper sweep completed",
			filament.Field{Key: "event.name", Value: "reaper.sweep.completed"},
			filament.Field{Key: "stale_runs", Value: len(stale)},
			filament.Field{Key: "held_runs", Value: held},
			filament.Field{Key: "reaped_runs", Value: reaped},
			filament.Field{Key: "probe_failures", Value: probeFailures},
			filament.Field{Key: "publish_failures", Value: publishFailures})
	}
	return nil
}

// dead decides whether a stale run's workload evidence warrants the kill.
// Running dies unless its workload is provably still up; Absent there means
// the platform already collected it. Requested dies only once the workload
// provably ran and finished, because Absent may simply mean not dispatched
// yet.
func dead(status filament.RunStatus, workload filament.Workload) bool {
	switch status {
	case filament.RunRunning:
		return workload != filament.WorkloadActive
	case filament.RunRequested:
		return workload == filament.WorkloadFinished
	default:
		return false
	}
}

// drainRecovery supplies evidence for workers outside Kubernetes and finds
// attempts whose run already received a terminal fact.
type drainRecovery interface {
	ExpiredDrainRuns(context.Context) ([]filament.RunState, error)
	DrainWorkerGone(context.Context, filament.LeaseToken) (bool, error)
}

// recoverDrain returns true only if the tracker still needs a failure fact.
func (m *Module) recoverDrain(ctx context.Context, run filament.RunState, workload filament.Workload) (bool, error) {
	store, ok := m.ds.(filament.ContinuousRunStore)
	if !ok {
		return false, filament.ErrContinuousDisabled
	}
	req, err := run.StreamStateRequest()
	if err != nil {
		return false, err
	}
	state, err := store.LoadStreamState(ctx, req)
	if err != nil {
		return false, err
	}
	if state.Run != run.Run {
		return false, filament.ErrFenced
	}
	a := state.Attempt
	if run.Status == filament.RunRequested && workload == filament.WorkloadAbsent {
		// A failed publish and a queued trigger are indistinguishable. Replay
		// the same trigger. Admission serializes duplicate deliveries.
		current, err := store.LoadRun(ctx, run.Tenant, run.Run)
		if err != nil || current.Status != filament.RunRequested || !current.UpdatedAt.Equal(run.UpdatedAt) {
			return false, err
		}
		prefix := fmt.Sprintf("%s/%d/", run.Run, current.ResumeCommandSeq)
		claimed := a != nil && strings.HasPrefix(a.Lease.Attempt.ExecutionID, prefix)
		if !claimed || (a.Reason == filament.AttemptReasonStartFailed && a.Termination == filament.AttemptClean) {
			return false, events.Emit(ctx, m.bus, events.RunRequested, events.Envelope{Tenant: run.Tenant, Run: run.Run, At: current.RequestedAt}, events.RunRequestedEvent{})
		}
	}
	if a != nil && !a.Termination.AllowsTakeover() {
		if m.probe == nil && m.drainProbe == nil {
			proof, ok := store.(drainRecovery)
			if !ok {
				return false, filament.ErrTakeoverBlocked
			}
			gone, err := proof.DrainWorkerGone(ctx, a.Lease)
			if err != nil {
				return false, err
			}
			if !gone {
				return false, filament.ErrTakeoverBlocked
			}
		}
		if err := store.ReapAttempt(ctx, a.Lease); err != nil {
			return false, err
		}
	}
	return run.Status == filament.RunRunning || run.Status == filament.RunRequested, nil
}
