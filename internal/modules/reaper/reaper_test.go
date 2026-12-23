package reaper

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/events"
)

func TestDeadNeedsDispatchEvidenceForRequested(t *testing.T) {
	for _, tt := range []struct {
		status   filament.RunStatus
		workload filament.Workload
		want     bool
	}{
		{filament.RunRunning, filament.WorkloadAbsent, true},
		{filament.RunRunning, filament.WorkloadActive, false},
		{filament.RunRunning, filament.WorkloadFinished, true},
		{filament.RunRequested, filament.WorkloadAbsent, false},
		{filament.RunRequested, filament.WorkloadActive, false},
		{filament.RunRequested, filament.WorkloadFinished, true},
		{filament.RunPartial, filament.WorkloadFinished, false},
	} {
		if got := dead(tt.status, tt.workload); got != tt.want {
			t.Errorf("dead(%v, %v) = %v, want %v", tt.status, tt.workload, got, tt.want)
		}
	}
}

type drainStore struct {
	filament.ContinuousRunStore
	run          filament.RunState
	attempt      *filament.Attempt
	gone, reaped bool
}

func (s *drainStore) ListRuns(_ context.Context, f filament.RunFilter) ([]filament.RunState, int, error) {
	if slices.Contains(f.Status, s.run.Status) {
		return []filament.RunState{s.run}, 1, nil
	}
	return nil, 0, nil
}

func (s *drainStore) ExpiredDrainRuns(context.Context) ([]filament.RunState, error) {
	if s.run.Status == filament.RunFailed {
		return []filament.RunState{s.run}, nil
	}
	return nil, nil
}

func (s *drainStore) LoadRun(context.Context, filament.TenantID, filament.RunID) (filament.RunState, error) {
	return s.run, nil
}

func (s *drainStore) LoadStreamState(context.Context, filament.StreamStateRequest) (filament.StreamState, error) {
	return filament.StreamState{Run: s.run.Run, Attempt: s.attempt}, nil
}

func (s *drainStore) DrainWorkerGone(context.Context, filament.LeaseToken) (bool, error) {
	return s.gone, nil
}

func (s *drainStore) ReapAttempt(_ context.Context, lease filament.LeaseToken) error {
	if s.attempt.Lease != lease || s.attempt.ExpiresAt.After(time.Now()) {
		return filament.ErrTakeoverBlocked
	}
	s.reaped = true
	return nil
}

type drainBus struct {
	eventbus.Bus
	facts []events.Fact
}

func (b *drainBus) Publish(_ context.Context, _ string, payload any) error {
	b.facts = append(b.facts, payload.(events.Fact))
	return nil
}

func TestReapBoundedCDC(t *testing.T) {
	now := time.Now()
	expired := &filament.Attempt{Claimed: true, ExpiresAt: now.Add(-time.Minute), Lease: filament.LeaseToken{Attempt: filament.AttemptRef{ExecutionID: "run/0/worker/attempt"}}}
	live := *expired
	live.ExpiresAt = now.Add(time.Minute)
	unproven := *expired
	unproven.Termination = filament.AttemptUnproven
	for _, tt := range []struct {
		name       string
		status     filament.RunStatus
		attempt    *filament.Attempt
		probe      bool
		workload   filament.Workload
		gone, reap bool
		fact       string
	}{
		{name: "lost worker trigger", status: filament.RunRequested, fact: events.RunRequested.Name()},
		{name: "lost job trigger", status: filament.RunRequested, probe: true, workload: filament.WorkloadAbsent, fact: events.RunRequested.Name()},
		{name: "queued job", status: filament.RunRequested, probe: true, workload: filament.WorkloadActive},
		{name: "lost worker before start", status: filament.RunRequested, attempt: expired, gone: true, reap: true, fact: events.RunFailed.Name()},
		{name: "lost worker", status: filament.RunRunning, attempt: expired, gone: true, reap: true, fact: events.RunFailed.Name()},
		{name: "live lease", status: filament.RunRunning, attempt: &live, gone: true},
		{name: "worker still present", status: filament.RunRunning, attempt: expired},
		{name: "unproven worker", status: filament.RunFailed, attempt: &unproven},
		{name: "unproven worker gone", status: filament.RunFailed, attempt: &unproven, gone: true, reap: true},
		{name: "unproven job", status: filament.RunFailed, attempt: &unproven, probe: true, workload: filament.WorkloadFinished, reap: true},
		{name: "failed end", status: filament.RunFailed, attempt: expired, probe: true, workload: filament.WorkloadAbsent, reap: true},
		{name: "job still active", status: filament.RunFailed, attempt: expired, probe: true, workload: filament.WorkloadActive},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := filament.RunState{Tenant: "tenant", Run: "run", Status: tt.status, RequestedAt: now.Add(-time.Hour)}
			r.Request.Options.DrainToHead = true
			r.Request.ReplicationStream = &filament.StreamRef{ID: "stream", Generation: 1}
			store := &drainStore{run: r, attempt: tt.attempt, gone: tt.gone}
			bus := &drainBus{}
			m := New()
			m.ds, m.bus = store, bus
			if tt.probe {
				m.probe = func(context.Context, filament.RunID) (filament.Workload, error) { return tt.workload, nil }
			}
			if err := m.reap(t.Context(), now); err != nil {
				t.Fatal(err)
			}
			if store.reaped != tt.reap {
				t.Fatalf("reaped=%v", store.reaped)
			}
			if tt.fact == "" {
				if len(bus.facts) > 0 {
					t.Fatalf("unexpected facts %v", bus.facts)
				}
				return
			}
			if len(bus.facts) != 1 || bus.facts[0].Name != tt.fact || bus.facts[0].Run != r.Run {
				t.Fatalf("facts=%v want %s", bus.facts, tt.fact)
			}
			if tt.fact == events.RunRequested.Name() && !bus.facts[0].At.Equal(r.RequestedAt) {
				t.Fatal("trigger identity changed")
			}
		})
	}
}
