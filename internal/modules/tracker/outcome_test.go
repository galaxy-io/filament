package tracker

import (
	"context"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/telemetry"
)

// sums is a telemetry backend that totals each counter by metric name.
type sums map[string]float64

type sum struct {
	all  sums
	name string
}

func (s sum) Add(_ context.Context, v float64, _ ...string)     { s.all[s.name] += v }
func (s sum) Observe(_ context.Context, v float64, _ ...string) { s.all[s.name] += v }
func (s sum) Set(context.Context, float64, ...string)           {}

func (s sums) Counter(d telemetry.Desc) telemetry.Counter     { return sum{s, d.Name} }
func (s sums) Histogram(d telemetry.Desc) telemetry.Histogram { return sum{s, d.Name} }
func (s sums) Gauge(d telemetry.Desc) telemetry.Gauge         { return sum{s, d.Name} }

var bad = []events.RowQuarantineSummary{{Resource: "users", Reason: "invalid_decimal", Records: 2}}

// started mounts a tracker whose run r1 is running.
func started(t *testing.T) (*Module, *countingStore, events.Envelope) {
	t.Helper()
	m, ds, _ := clocked(t)
	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	deliver(t, m, 1, events.RunStarted, env, events.RunStartedEvent{})
	return m, ds, env
}

func wantStatus(t *testing.T, ds *countingStore, status filament.RunStatus) filament.RunState {
	t.Helper()
	state, err := ds.Store.LoadRun(context.Background(), "t1", "r1")
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != status {
		t.Fatalf("status = %v, want %v (error %q)", state.Status, status, state.Error)
	}
	return state
}

// The reaper can fail a run whose worker outcome is still waiting for a retry.
func TestTrackerWorkerOutcomeReplacesAReaperFailure(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		outcome events.Fact
		status  filament.RunStatus
		error   string
	}{
		{
			name:    "completed",
			outcome: events.NewFact(events.RunCompleted, events.Envelope{Tenant: "t1", Run: "r1"}, events.RunCompletedEvent{Records: 5, Quarantined: bad, QuarantineDelta: bad}),
			status:  filament.RunCompleted,
			error:   events.QuarantineWarning(bad, ""),
		},
		{
			name:    "partial",
			outcome: events.NewFact(events.RunPartial, events.Envelope{Tenant: "t1", Run: "r1"}, events.RunPartialEvent{Error: "read failed", Records: 5, Quarantined: bad, QuarantineDelta: bad}),
			status:  filament.RunPartial,
			error:   "read failed",
		},
		{
			name:    "canceled",
			outcome: events.NewFact(events.RunCanceled, events.Envelope{Tenant: "t1", Run: "r1"}, events.RunCanceledEvent{Records: 5}),
			status:  filament.RunCanceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, ds, env := started(t)
			outcome := fakeMsg{fact: tc.outcome, seq: 2}
			ds.failSave = true
			if err := m.onFact(ctx, outcome); err == nil {
				t.Fatal("outcome folded despite a failed save")
			}
			ds.failSave = false
			deliver(t, m, 3, events.RunFailed, env, events.RunFailedEvent{Error: "heartbeat lost"})
			if err := m.onFact(ctx, outcome); err != nil {
				t.Fatalf("redelivered outcome: %v", err)
			}
			state := wantStatus(t, ds, tc.status)
			if state.Records != 5 || state.Error != tc.error {
				t.Fatalf("run = %d records, error %q, want 5 and %q", state.Records, state.Error, tc.error)
			}
		})
	}
}

func TestTrackerFailureDoesNotReplaceASavedOutcome(t *testing.T) {
	m, ds, env := started(t)
	deliver(t, m, 2, events.RunCompleted, env, events.RunCompletedEvent{Records: 5})
	deliver(t, m, 3, events.RunFailed, env, events.RunFailedEvent{Error: "heartbeat lost"})
	if state := wantStatus(t, ds, filament.RunCompleted); state.Error != "" {
		t.Fatalf("error = %q, want none", state.Error)
	}
}

func TestTrackerCountsAnOutcomeOnceWhenItsMarkWriteFails(t *testing.T) {
	m, ds, env := started(t)
	ctx := context.Background()
	counted := sums{}
	m.mx = telemetry.New(counted)
	completed := fakeMsg{fact: events.NewFact(events.RunCompleted, env, events.RunCompletedEvent{Quarantined: bad, QuarantineDelta: bad}), seq: 2}

	ds.failDedup = true
	if err := m.onFact(ctx, completed); err == nil {
		t.Fatal("completion acknowledged despite a failed mark write")
	}
	ds.failDedup = false
	deliver(t, m, 3, events.Heartbeat, env, events.HeartbeatEvent{CPUSeconds: 1})
	for range 2 {
		if err := m.onFact(ctx, completed); err != nil {
			t.Fatalf("redelivered completion: %v", err)
		}
	}
	wantStatus(t, ds, filament.RunCompleted)
	if got := counted["filament.records.quarantined"]; got != 2 {
		t.Fatalf("quarantined metric = %v, want 2", got)
	}
}

// A redelivered pause must not undo a cancel accepted after it was saved.
func TestTrackerKeepsACancelAcceptedAfterAPause(t *testing.T) {
	for _, resumed := range []bool{false, true} {
		m, ds, env := started(t)
		pause := events.RunPausedEvent{Committed: true}
		deliver(t, m, 2, events.RunPaused, env, pause)
		if resumed {
			deliver(t, m, 3, events.RunResumeCommanded, env, events.RunResumeCommandedEvent{})
		}
		deliver(t, m, 4, events.RunCancelCommanded, env, events.RunCancelCommandedEvent{})
		deliver(t, m, 2, events.RunPaused, env, pause)
		wantStatus(t, ds, filament.RunCanceled)
	}
}

func TestTrackerDoesNotReopenARunWithARedeliveredStart(t *testing.T) {
	m, ds, _ := clocked(t)
	ctx := context.Background()
	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	start := fakeMsg{fact: events.NewFact(events.RunStarted, env, events.RunStartedEvent{}), seq: 1}
	ds.failSave = true
	if err := m.onFact(ctx, start); err == nil {
		t.Fatal("start folded despite a failed save")
	}
	ds.failSave = false
	ds.failDedup = true
	completed := fakeMsg{fact: events.NewFact(events.RunCompleted, env, events.RunCompletedEvent{}), seq: 2}
	if err := m.onFact(ctx, completed); err == nil {
		t.Fatal("completion acknowledged despite a failed mark write")
	}
	ds.failDedup = false
	if err := m.onFact(ctx, start); err != nil {
		t.Fatalf("redelivered start: %v", err)
	}
	wantStatus(t, ds, filament.RunCompleted)
}
