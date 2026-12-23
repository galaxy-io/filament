// Package k8s is the Kubernetes dispatch backend: it turns run.requested
// facts into worker Jobs.
package k8s

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/runner"
	"github.com/galaxy-io/filament/telemetry"
)

// Module subscribes to run.requested and creates one worker Job per run.
type Module struct {
	cfg    Config
	ds     filament.DataStore
	client *client
	log    filament.Logger
	mx     *telemetry.Set
}

// New returns an unmounted k8s dispatcher.
func New(cfg Config) *Module {
	return &Module{cfg: cfg}
}

// NewFromEnv returns an unmounted k8s dispatcher configured from environment.
func NewFromEnv() *Module {
	return New(ConfigFromEnv())
}

var (
	_ module.Module       = (*Module)(nil)
	_ filament.Dispatcher = (*Module)(nil)
)

// Name identifies this module.
func (m *Module) Name() string { return "dispatch" }

// Subscriptions declares a durable consumer over run.requested across every tenant/run.
func (m *Module) Subscriptions() []host.Subscription {
	return []host.Subscription{
		{Pattern: events.SubjectPattern(events.RunRequested), Durable: m.Name(), Handler: events.Handler(events.RunRequested, m.onRunRequested)},
	}
}

// Mount validates the config and builds the Kubernetes client.
func (m *Module) Mount(ctx context.Context, d module.Deps) error {
	if d.DataStore == nil {
		return errors.New("k8sdispatch: datastore is required")
	}
	if err := m.cfg.validate(); err != nil {
		return err
	}
	c, err := newClient(m.cfg)
	if err != nil {
		return err
	}
	m.ds = d.DataStore
	if d.Log != nil {
		m.log = d.Log.With(filament.Field{Key: "component", Value: "dispatch"})
	}
	m.mx = d.Metrics
	m.mx.Started(ctx, telemetry.Dispatcher)
	m.client = c
	return nil
}

func (m *Module) onRunRequested(ctx context.Context, ev events.Event[events.RunRequestedEvent]) error {
	if m.log != nil {
		m.log.Trace("run request received",
			filament.Field{Key: "event.name", Value: "dispatch.run_request.received"},
			filament.Field{Key: "tenant_id", Value: string(ev.Tenant)},
			filament.Field{Key: "run_id", Value: string(ev.Run)})
	}
	state, err := m.ds.LoadRun(ctx, ev.Tenant, ev.Run)
	// Runs are persisted before publication, but may be deleted before delivery.
	if errors.Is(err, filament.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("k8sdispatch: load run %q: %w", ev.Run, err)
	}
	if state.Request.Options.Execution.Normalize() == filament.ExecutionContinuous {
		return nil
	}
	if !runner.ShouldRun(state) {
		if m.log != nil {
			m.log.Debug("run dispatch skipped",
				filament.Field{Key: "event.name", Value: "dispatch.run.skipped"},
				filament.Field{Key: "run_id", Value: string(ev.Run)},
				filament.Field{Key: "status", Value: int(state.Status)},
				filament.Field{Key: "reason", Value: "not_runnable"})
		}
		return nil
	}
	spec := runner.SpecFromState(state)
	spec.ExecutionID = ev.At.UTC().Format(time.RFC3339Nano)
	_, err = m.Dispatch(ctx, spec)
	return err
}

// Dispatch creates the worker Job for spec and returns a datastore-backed handle.
func (m *Module) Dispatch(ctx context.Context, spec filament.RunSpec) (filament.RunHandle, error) {
	if m.client == nil {
		return nil, errors.New("k8sdispatch: module is not mounted")
	}
	job, err := m.jobForSpec(spec)
	if err != nil {
		m.mx.DispatchFailed(ctx, telemetry.ErrorTypeInvalidSpec)
		return nil, err
	}
	if err := m.client.createJob(ctx, m.cfg.Namespace, job); err != nil {
		m.mx.DispatchFailed(ctx, dispatchErrorType(err))
		return nil, err
	}
	m.mx.RunDispatched(ctx)
	if m.log != nil {
		m.log.Info("run dispatched",
			filament.Field{Key: "event.name", Value: "dispatch.run.dispatched"},
			filament.Field{Key: "run_id", Value: string(spec.Run)},
			filament.Field{Key: "job_name", Value: job.Name},
			filament.Field{Key: "namespace", Value: m.cfg.Namespace},
		)
	}
	return runHandle{tenant: spec.Tenant, run: spec.Run, ds: m.ds}, nil
}

// Workload reports the run's Job state for the reaper. A Job without a
// terminal condition is Active even when its pod counter reads zero, which
// happens briefly while the controller reconciles; a Job with one is Finished;
// no Job at all is Absent.
func (m *Module) Workload(ctx context.Context, run filament.RunID) (filament.Workload, error) {
	if m.client == nil {
		return filament.WorkloadAbsent, errors.New("k8sdispatch: module is not mounted")
	}
	return m.jobWorkload(ctx, "filament.getgalaxy.io/run-id="+string(run))
}

// AttemptWorkload reports whether the worker of one stream attempt is still
// up. It reads only that attempt's Job and pods, so a Job left behind by
// another attempt of the run does not answer for it. A pod that has not
// stopped makes the attempt Active whatever its Job says: a pod outlives a Job
// deleted from under it, and clusters that do not count terminating pods
// finish a Job while one is still shutting down.
func (m *Module) AttemptWorkload(ctx context.Context, run filament.RunID, executionID string) (filament.Workload, error) {
	if m.client == nil {
		return filament.WorkloadAbsent, errors.New("k8sdispatch: module is not mounted")
	}
	if executionID == "" {
		return filament.WorkloadAbsent, errors.New("k8sdispatch: execution id is required")
	}
	selector := "filament.getgalaxy.io/run-id=" + string(run) + ",filament.getgalaxy.io/execution-id=" + executionToken(executionID)
	return m.workloadWithPods(ctx, selector)
}

// DrainWorkload checks all pods of a bounded run. Its execution ID is
// assigned after dispatch, so only the run label is available on the Job.
func (m *Module) DrainWorkload(ctx context.Context, run filament.RunID) (filament.Workload, error) {
	if m.client == nil {
		return filament.WorkloadAbsent, errors.New("k8sdispatch: module is not mounted")
	}
	return m.workloadWithPods(ctx, "filament.getgalaxy.io/run-id="+string(run))
}

func (m *Module) workloadWithPods(ctx context.Context, selector string) (filament.Workload, error) {
	workload, err := m.jobWorkload(ctx, selector)
	if err != nil || workload == filament.WorkloadActive {
		return workload, err
	}
	pods, err := m.client.listPods(ctx, m.cfg.Namespace, selector)
	if err != nil {
		return filament.WorkloadAbsent, err
	}
	for _, p := range pods {
		if !podStopped(&p) {
			return filament.WorkloadActive, nil
		}
	}
	return workload, nil
}

func (m *Module) jobWorkload(ctx context.Context, selector string) (filament.Workload, error) {
	jobs, err := m.client.listJobs(ctx, m.cfg.Namespace, selector)
	if err != nil {
		return filament.WorkloadAbsent, err
	}
	workload := filament.WorkloadAbsent
	for _, j := range jobs {
		if !jobFinished(&j) {
			return filament.WorkloadActive, nil
		}
		workload = filament.WorkloadFinished
	}
	return workload, nil
}
