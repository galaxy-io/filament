// Package streamsupervisor reconciles durable activations independently of bus delivery.
package streamsupervisor

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/runner"
	"github.com/galaxy-io/filament/schema"
	"github.com/galaxy-io/filament/version"
)

// workloadProber is a dispatcher that can report whether an attempt's worker
// is still up.
type workloadProber interface {
	AttemptWorkload(ctx context.Context, run filament.RunID, executionID string) (filament.Workload, error)
}

// probeInterval spaces the checks of one blocked attempt, so many blocked
// streams do not crowd dispatch out of the Kubernetes client's rate limit.
const probeInterval = 10 * time.Second

// heldAttempt is a stream's blocked attempt, when it was last checked and
// whether it has been logged.
type heldAttempt struct {
	execution string
	probedAt  time.Time
	logged    bool
}

// Supervisor reconciles durable intent and dispatches admitted worker attempts.
type Supervisor struct {
	deps     runner.Deps
	store    filament.ContinuousRunStore
	dispatch filament.Dispatcher
	prober   workloadProber
	cancel   context.CancelFunc
	done     chan struct{}
	workers  sync.WaitGroup
	mu       sync.Mutex
	running  map[string]bool
	// launched holds, per stream, the last execution this process started.
	launched map[string]string
	// returned holds, per stream, the last execution this process claimed and
	// ran to its return.
	returned map[string]string
	// held holds, per stream, the attempt takeover is waiting on.
	held    map[string]heldAttempt
	retries map[string]*retryState
	// yielded records that this pass already yielded one stale attempt.
	yielded bool
	// keyID is the key dispatched workers encrypt datastore secrets with.
	keyID string
}

// Option configures a Supervisor.
type Option func(*Supervisor)

// WithKeyID records id, the key dispatched workers encrypt datastore secrets
// with, on each attempt, and yields attempts recorded with another, so a key
// rotation moves continuous runs onto workers that write with the new key.
func WithKeyID(id string) Option { return func(s *Supervisor) { s.keyID = id } }

// New creates a supervisor; a nil dispatcher executes workers in process.
func New(deps runner.Deps, dispatch filament.Dispatcher, opts ...Option) *Supervisor {
	prober, _ := dispatch.(workloadProber)
	s := &Supervisor{deps: deps, store: deps.StreamStore, dispatch: dispatch, prober: prober, running: map[string]bool{}, launched: map[string]string{}, returned: map[string]string{}, held: map[string]heldAttempt{}}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Start begins reconciliation until cancellation or Close. Call it once.
func (s *Supervisor) Start(ctx context.Context) {
	ctx, s.cancel = context.WithCancel(ctx)
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		if s.store == nil {
			return
		}
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			if err := s.Reconcile(ctx); err != nil && ctx.Err() == nil && s.deps.Log != nil {
				s.deps.Log.Error("continuous reconciliation failed", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// Close stops reconciliation and waits for in-process workers to drain.
func (s *Supervisor) Close() {
	if s.cancel != nil {
		s.cancel()
		<-s.done
		s.workers.Wait()
	}
}

// Reconcile dispatches pending runs using durable ownership and intent.
func (s *Supervisor) Reconcile(ctx context.Context) error {
	if s.store == nil {
		return nil
	}
	s.yielded = false
	after := ""
	for {
		runs, err := s.store.PendingStreamRuns(ctx, after, 100)
		if err != nil {
			return err
		}
		for _, r := range runs {
			if err := s.reconcileRun(ctx, r); err != nil && !errors.Is(err, filament.ErrVersionConflict) && !errors.Is(err, filament.ErrTakeoverBlocked) && !errors.Is(err, filament.ErrFenced) {
				if s.deps.Log != nil {
					s.deps.Log.Error("continuous dispatch failed", err, filament.Field{Key: "run_id", Value: string(r.Run)})
				}
			}
		}
		if len(runs) < 100 {
			return nil
		}
		after = string(runs[len(runs)-1].Run)
	}
}

func (s *Supervisor) reconcileRun(ctx context.Context, r filament.RunState) error {
	req, err := r.StreamStateRequest()
	if err != nil {
		return err
	}
	state, err := s.store.LoadStreamState(ctx, req)
	// Deletion can race the pending-run scan. There is no remaining work.
	if errors.Is(err, filament.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if state.Run != r.Run {
		return nil
	}
	delay, exhausted := s.retryPolicy(state)
	a := state.Attempt
	if a != nil && a.EndedAt == nil {
		if !a.Claimed && state.Desired != filament.StreamEnabled {
			return s.store.RetireUnclaimedAttempt(ctx, a.Lease)
		}
		if !a.ExpiresAt.After(time.Now()) {
			if !a.Claimed {
				return s.store.RetireUnclaimedAttempt(ctx, a.Lease)
			}
			return s.recoverLost(ctx, r.Run, a)
		}
		if a.Claimed && state.Desired == filament.StreamEnabled {
			return s.yieldStale(ctx, r.Run, a)
		}
		if a.Claimed || state.Desired != filament.StreamEnabled {
			return nil
		}
	} else {
		// A stopped stream recovers too, so its run can finish.
		if a != nil && !a.Termination.AllowsTakeover() {
			return s.recoverLost(ctx, r.Run, a)
		}
		if state.Desired != filament.StreamEnabled {
			return nil
		}
		if a != nil {
			// The persisted attempt reason survives supervisor restarts. A manual
			// pause/resume changes the revision and permits a fresh assessment.
			if schemaBlocked(state) {
				return nil
			}
			if exhausted {
				err := s.store.SetDesiredState(ctx, filament.DesiredStateChange{StreamStateRequest: req, ExpectedRevision: state.Revision, Desired: filament.StreamPaused})
				if err == nil && s.deps.Log != nil {
					s.deps.Log.Error("continuous pipeline paused after five retries", errors.New(a.Reason), filament.Field{Key: "run_id", Value: string(r.Run)})
				}
				return err
			}
			if time.Since(*a.EndedAt) < delay {
				return nil
			}
		}
		admitted, err := s.store.StartAttempt(ctx, filament.StartAttemptRequest{Tenant: r.Tenant, Stream: req.Stream, Run: r.Run, ExecutionID: uuid.NewString(), PipelineVersionID: state.PipelineVersionID, Route: state.Route, DispatchVersion: version.Version, DispatchKeyID: s.keyID, ExpectedRevision: state.Revision, TTL: runner.DefaultLeaseTTL})
		if err != nil {
			return err
		}
		a = &admitted
	}
	if s.dispatch != nil {
		_, err := s.dispatch.Dispatch(ctx, a.Spec)
		return err
	}
	id, stream := a.Spec.ExecutionID, a.Lease.Attempt.StreamID
	s.mu.Lock()
	if s.running[id] {
		s.mu.Unlock()
		return nil
	}
	s.running[id] = true
	s.launched[stream] = id
	s.workers.Add(1)
	s.mu.Unlock()
	go func(spec filament.RunSpec) {
		defer s.workers.Done()
		err := runner.ExecuteContinuousAttempt(ctx, s.deps, spec)
		s.recordReturn(stream, id, err)
		if err != nil && s.deps.Log != nil {
			s.deps.Log.Error("continuous attempt ended", err, filament.Field{Key: "execution_id", Value: id})
		}
	}(a.Spec)
	return nil
}

// recordReturn notes that an execution this process ran has returned. A return
// that arrives after the stream started a later execution is dropped, so it
// cannot replace that execution's record.
func (s *Supervisor) recordReturn(stream, id string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, id)
	// An attempt this process never claimed may be running elsewhere, and one
	// that could not confirm its sink closed may still have a write in flight.
	if errors.Is(err, runner.ErrAttemptNotClaimed) || errors.Is(err, runner.ErrCleanupUnproven) || s.launched[stream] != id {
		return
	}
	s.returned[stream] = id
}

// recoverLost reaps an attempt that did not end clean once its lease has
// expired and its worker is proven gone. The next pass restarts the stream.
// Until then takeover stays blocked.
func (s *Supervisor) recoverLost(ctx context.Context, run filament.RunID, a *filament.Attempt) error {
	if a.ExpiresAt.After(time.Now()) || !s.probeDue(a) {
		return filament.ErrTakeoverBlocked
	}
	gone, evidence, err := s.workerGone(ctx, run, a)
	if err != nil || !gone {
		s.logHeld(run, a, evidence, err)
		return filament.ErrTakeoverBlocked
	}
	if err := s.store.ReapAttempt(ctx, a.Lease); err != nil {
		return err
	}
	if s.deps.Log != nil {
		s.deps.Log.Info("continuous attempt reaped",
			filament.Field{Key: "event.name", Value: "stream.attempt.reaped"},
			filament.Field{Key: "run_id", Value: string(run)},
			filament.Field{Key: "execution_id", Value: a.Lease.Attempt.ExecutionID},
			filament.Field{Key: "evidence", Value: evidence})
	}
	return nil
}

// workerGone reports whether the attempt's worker has provably stopped. A
// dispatcher answers for the workload it launched. In process, only an attempt
// that this process ran to its return with its sink closed is known to have
// stopped.
func (s *Supervisor) workerGone(ctx context.Context, run filament.RunID, a *filament.Attempt) (bool, string, error) {
	if s.dispatch == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		id := a.Lease.Attempt.ExecutionID
		if s.returned[a.Lease.Attempt.StreamID] == id && !s.running[id] {
			return true, "attempt returned in this process", nil
		}
		return false, "no record of the worker stopping", nil
	}
	if s.prober == nil {
		return false, "dispatcher cannot report workloads", nil
	}
	workload, err := s.prober.AttemptWorkload(ctx, run, a.Lease.Attempt.ExecutionID)
	if err != nil {
		return false, "", err
	}
	return workload != filament.WorkloadActive, "workload " + workload.String(), nil
}

// probeDue reports whether the blocked attempt is due a check and records it.
func (s *Supervisor) probeDue(a *filament.Attempt) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.held[a.Lease.Attempt.StreamID]
	if h.execution != a.Lease.Attempt.ExecutionID {
		h = heldAttempt{execution: a.Lease.Attempt.ExecutionID}
	}
	if time.Since(h.probedAt) < probeInterval {
		return false
	}
	h.probedAt = time.Now()
	s.held[a.Lease.Attempt.StreamID] = h
	return true
}

// logHeld logs a blocked attempt once, not on every check.
func (s *Supervisor) logHeld(run filament.RunID, a *filament.Attempt, evidence string, err error) {
	s.mu.Lock()
	h := s.held[a.Lease.Attempt.StreamID]
	seen := h.logged
	h.logged = true
	s.held[a.Lease.Attempt.StreamID] = h
	s.mu.Unlock()
	if seen || s.deps.Log == nil {
		return
	}
	fields := []filament.Field{
		{Key: "event.name", Value: "stream.attempt.held"},
		{Key: "run_id", Value: string(run)},
		{Key: "execution_id", Value: a.Lease.Attempt.ExecutionID},
		{Key: "evidence", Value: evidence},
	}
	if err != nil {
		fields = append(fields, filament.Field{Key: "error", Value: err.Error()})
	}
	s.deps.Log.Warn("continuous restart held: the previous worker is not confirmed stopped", fields...)
}

// yieldStale yields a live attempt dispatched by another release or with
// another encryption key, at most one per reconcile pass, so an upgrade or key
// rotation restarts streams one at a time. The stream stays enabled and the
// next pass starts a fresh attempt on the current image and key.
func (s *Supervisor) yieldStale(ctx context.Context, run filament.RunID, a *filament.Attempt) error {
	if a.YieldRequested || (a.DispatchVersion == version.Version && a.DispatchKeyID == s.keyID) || s.yielded {
		return nil
	}
	if err := s.store.YieldAttempt(ctx, a.Lease); err != nil {
		return err
	}
	s.yielded = true
	if s.deps.Log != nil {
		s.deps.Log.Info("continuous attempt yielded for upgrade",
			filament.Field{Key: "run_id", Value: string(run)},
			filament.Field{Key: "execution_id", Value: a.Lease.Attempt.ExecutionID},
			filament.Field{Key: "attempt_version", Value: a.DispatchVersion},
			filament.Field{Key: "control_plane_version", Value: version.Version},
			filament.Field{Key: "attempt_key_id", Value: a.DispatchKeyID},
			filament.Field{Key: "control_plane_key_id", Value: s.keyID})
	}
	return nil
}

func schemaBlocked(state filament.StreamState) bool {
	a := state.Attempt
	return a != nil && a.EndedAt != nil && a.Revision == state.Revision && strings.HasPrefix(a.Reason, schema.ErrBlocked.Error()+":")
}
