package streamsupervisor

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/runner"
	"github.com/galaxy-io/filament/version"
)

type upgradeTestStore struct {
	filament.ContinuousRunStore
	runs    []filament.RunState
	states  map[filament.RunID]filament.StreamState
	yielded []filament.LeaseToken
	reaped  []filament.LeaseToken
}

func (s *upgradeTestStore) ReapAttempt(_ context.Context, lease filament.LeaseToken) error {
	s.reaped = append(s.reaped, lease)
	return nil
}

func (s *upgradeTestStore) PendingStreamRuns(context.Context, string, int) ([]filament.RunState, error) {
	return s.runs, nil
}

func (s *upgradeTestStore) LoadStreamState(_ context.Context, req filament.StreamStateRequest) (filament.StreamState, error) {
	for _, state := range s.states {
		if state.Stream == req.Stream {
			return state, nil
		}
	}
	return filament.StreamState{}, filament.ErrNotFound
}

func (s *upgradeTestStore) YieldAttempt(_ context.Context, lease filament.LeaseToken) error {
	s.yielded = append(s.yielded, lease)
	for run, state := range s.states {
		if state.Attempt != nil && state.Attempt.Lease == lease {
			state.Attempt.YieldRequested = true
			s.states[run] = state
		}
	}
	return nil
}

func liveRun(id, dispatchVersion string) (filament.RunState, filament.StreamState) {
	stream := filament.StreamRef{ID: "stream-" + id, Generation: 1}
	ref := filament.AttemptRef{RunID: filament.RunID(id), ExecutionID: "exec-" + id, StreamID: stream.ID, Generation: 1, Token: 1}
	run := filament.RunState{Run: filament.RunID(id), Tenant: "tenant", Request: filament.RunRequest{ReplicationStream: &stream}}
	state := filament.StreamState{
		StreamStateRequest: filament.StreamStateRequest{Tenant: "tenant", Stream: stream},
		Desired:            filament.StreamEnabled,
		Revision:           1,
		Run:                filament.RunID(id),
		Attempt: &filament.Attempt{
			Claimed:         true,
			DispatchVersion: dispatchVersion,
			Revision:        1,
			Lease:           filament.LeaseToken{Tenant: "tenant", Attempt: ref},
			ExpiresAt:       time.Now().Add(time.Minute),
		},
	}
	return run, state
}

func TestReconcileYieldsOneStaleAttemptPerPass(t *testing.T) {
	store := &upgradeTestStore{states: map[filament.RunID]filament.StreamState{}}
	for id, v := range map[string]string{"a": "old", "b": "old", "c": version.Version} {
		run, state := liveRun(id, v)
		store.runs = append(store.runs, run)
		store.states[run.Run] = state
	}
	s := New(runner.Deps{StreamStore: store}, nil)
	ctx := context.Background()
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(store.yielded) != 1 {
		t.Fatalf("first pass yielded %d attempts, want 1", len(store.yielded))
	}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(store.yielded) != 2 || store.yielded[0] == store.yielded[1] {
		t.Fatalf("second pass yielded %v, want the other stale attempt", store.yielded)
	}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(store.yielded) != 2 {
		t.Fatalf("third pass yielded again: %v", store.yielded)
	}
	for _, lease := range store.yielded {
		if lease.Attempt.RunID == "c" {
			t.Fatal("an attempt on the current release was yielded")
		}
	}
}

func TestReconcileYieldsAttemptOnAnotherKey(t *testing.T) {
	store := &upgradeTestStore{states: map[filament.RunID]filament.StreamState{}}
	for id, key := range map[string]string{"old": "k1", "new": "k2"} {
		run, state := liveRun(id, version.Version)
		state.Attempt.DispatchKeyID = key
		store.runs = append(store.runs, run)
		store.states[run.Run] = state
	}
	s := New(runner.Deps{StreamStore: store}, nil, WithKeyID("k2"))
	ctx := context.Background()
	for range 2 {
		if err := s.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.yielded) != 1 || store.yielded[0].Attempt.RunID != "old" {
		t.Fatalf("yielded %v, want only the attempt on the old key", store.yielded)
	}

	// A supervisor without a key yields nothing on the same release.
	store.yielded = nil
	for run, state := range store.states {
		state.Attempt.YieldRequested = false
		state.Attempt.DispatchKeyID = ""
		store.states[run] = state
	}
	if err := New(runner.Deps{StreamStore: store}, nil).Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(store.yielded) != 0 {
		t.Fatalf("yielded %v without a key change", store.yielded)
	}
}

func TestRetryPolicyRestartsYieldedAttemptAtOnce(t *testing.T) {
	s := New(runner.Deps{}, nil)
	ended := time.Now()
	_, state := liveRun("a", "old")
	state.Attempt.EndedAt = &ended
	state.Attempt.Termination = filament.AttemptClean
	state.Attempt.Reason = filament.AttemptReasonUpgrade
	delay, exhausted := s.retryPolicy(state)
	if delay != 0 || exhausted {
		t.Fatalf("yielded attempt: delay %s exhausted %v", delay, exhausted)
	}
	state.Attempt.Reason = filament.AttemptReasonShutdown
	state.Attempt.Lease.Attempt.Token++
	if delay, exhausted := s.retryPolicy(state); delay != 0 || exhausted {
		t.Fatalf("shut down attempt: delay %s exhausted %v", delay, exhausted)
	}
	state.Attempt.Reason = "network unavailable"
	state.Attempt.Lease.Attempt.Token++
	if delay, _ := s.retryPolicy(state); delay != 5*time.Second {
		t.Fatalf("first failure after a roll: delay %s, want 5s", delay)
	}
}

type probeDispatcher struct {
	workload filament.Workload
	err      error
	probes   int
}

func (d *probeDispatcher) Dispatch(context.Context, filament.RunSpec) (filament.RunHandle, error) {
	return nil, errors.New("unexpected dispatch")
}
func (d *probeDispatcher) Name() string { return "probe" }
func (d *probeDispatcher) AttemptWorkload(context.Context, filament.RunID, string) (filament.Workload, error) {
	d.probes++
	return d.workload, d.err
}

type blindDispatcher struct{ filament.Dispatcher }

func TestReconcileReapsLostAttemptOnlyOnProof(t *testing.T) {
	expired, ended := time.Now().Add(-time.Second), time.Now().Add(-time.Minute)
	lost := func(a *filament.Attempt) { a.ExpiresAt = expired }
	unproven := func(a *filament.Attempt) {
		a.ExpiresAt, a.EndedAt, a.Termination = expired, &ended, filament.AttemptUnproven
	}
	for _, tt := range []struct {
		name     string
		dispatch filament.Dispatcher
		attempt  func(*filament.Attempt)
		desired  filament.StreamDesiredState
		returned bool
		want     bool
	}{
		{name: "lost and finished", dispatch: &probeDispatcher{workload: filament.WorkloadFinished}, attempt: lost, want: true},
		{name: "lost and collected", dispatch: &probeDispatcher{workload: filament.WorkloadAbsent}, attempt: lost, want: true},
		{name: "lost and still up", dispatch: &probeDispatcher{workload: filament.WorkloadActive}, attempt: lost},
		{name: "probe failed", dispatch: &probeDispatcher{workload: filament.WorkloadFinished, err: errors.New("api down")}, attempt: lost},
		{name: "no probe", dispatch: blindDispatcher{}, attempt: lost},
		{name: "unproven and finished", dispatch: &probeDispatcher{workload: filament.WorkloadFinished}, attempt: unproven, want: true},
		{name: "unproven on a stopped stream", dispatch: &probeDispatcher{workload: filament.WorkloadFinished}, attempt: unproven, desired: filament.StreamStopped, want: true},
		{name: "unproven under a live lease", dispatch: &probeDispatcher{workload: filament.WorkloadFinished}, attempt: func(a *filament.Attempt) {
			unproven(a)
			a.ExpiresAt = time.Now().Add(time.Minute)
		}},
		{name: "in process and killed", attempt: lost},
		{name: "in process and returned", attempt: lost, returned: true, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			run, state := liveRun("a", version.Version)
			tt.attempt(state.Attempt)
			if tt.desired != "" {
				state.Desired = tt.desired
			}
			store := &upgradeTestStore{runs: []filament.RunState{run}, states: map[filament.RunID]filament.StreamState{run.Run: state}}
			s := New(runner.Deps{StreamStore: store}, tt.dispatch)
			if tt.returned {
				s.returned[state.Stream.ID] = state.Attempt.Lease.Attempt.ExecutionID
			}
			if err := s.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := len(store.reaped) == 1 && store.reaped[0] == state.Attempt.Lease; got != tt.want {
				t.Fatalf("reaped %v, want %v", store.reaped, tt.want)
			}
		})
	}
}

func TestLateReturnKeepsTheNewerExecutionsRecord(t *testing.T) {
	s := New(runner.Deps{}, nil)
	s.launched["stream"] = "second"
	s.recordReturn("stream", "second", nil)
	s.recordReturn("stream", "first", nil)
	if got := s.returned["stream"]; got != "second" {
		t.Fatalf("returned %q, want the newer execution", got)
	}
}

func TestUnprovenReturnIsNotRecorded(t *testing.T) {
	s := New(runner.Deps{}, nil)
	s.launched["stream"] = "exec"
	s.recordReturn("stream", "exec", fmt.Errorf("%w: close uncertain", runner.ErrCleanupUnproven))
	if got, ok := s.returned["stream"]; ok {
		t.Fatalf("returned %q, want no record of an unproven return", got)
	}
}

func TestReconcileSpacesProbesOfABlockedAttempt(t *testing.T) {
	run, state := liveRun("a", version.Version)
	state.Attempt.ExpiresAt = time.Now().Add(-time.Second)
	store := &upgradeTestStore{runs: []filament.RunState{run}, states: map[filament.RunID]filament.StreamState{run.Run: state}}
	dispatch := &probeDispatcher{workload: filament.WorkloadActive}
	s := New(runner.Deps{StreamStore: store}, dispatch)
	for range 3 {
		if err := s.Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if dispatch.probes != 1 || len(store.reaped) != 0 {
		t.Fatalf("probes %d reaped %v, want one probe and no reap", dispatch.probes, store.reaped)
	}
}

func TestRetryPolicyCountsReapedAttemptAsFailure(t *testing.T) {
	s := New(runner.Deps{}, nil)
	ended := time.Now()
	_, state := liveRun("a", version.Version)
	state.Attempt.EndedAt = &ended
	state.Attempt.Termination = filament.AttemptReaped
	state.Attempt.Reason = filament.AttemptReasonWorkerLost
	if delay, exhausted := s.retryPolicy(state); delay != 5*time.Second || exhausted {
		t.Fatalf("reaped attempt: delay %s exhausted %v", delay, exhausted)
	}
}
