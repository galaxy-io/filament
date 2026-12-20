package tracker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/module"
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

// reaped is the failure the reaper publishes for a run whose worker is gone.
var reaped = events.RunFailedEvent{Error: "reaped", ErrorType: telemetry.ErrorTypeWorkerLost}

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
		{
			name:    "failed",
			outcome: events.NewFact(events.RunFailed, events.Envelope{Tenant: "t1", Run: "r1"}, events.RunFailedEvent{Error: "sink exploded", Records: 5}),
			status:  filament.RunFailed,
			error:   "sink exploded",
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
			deliver(t, m, 3, events.RunFailed, env, reaped)
			if err := m.onFact(ctx, outcome); err != nil {
				t.Fatalf("redelivered outcome: %v", err)
			}
			state := wantStatus(t, ds, tc.status)
			if state.Records != 5 || state.Error != tc.error {
				t.Fatalf("run = %d records, error %q, want 5 and %q", state.Records, state.Error, tc.error)
			}
			// The reaper's failure is not folded again over the worker's outcome.
			deliver(t, m, 3, events.RunFailed, env, reaped)
			if again := wantStatus(t, ds, tc.status); again.Error != tc.error {
				t.Fatalf("error after a redelivered reaper failure = %q, want %q", again.Error, tc.error)
			}
		})
	}
}

func TestTrackerReaperFailureDoesNotReplaceASavedOutcome(t *testing.T) {
	m, ds, env := started(t)
	deliver(t, m, 2, events.RunCompleted, env, events.RunCompletedEvent{Records: 5})
	deliver(t, m, 3, events.RunFailed, env, reaped)
	if state := wantStatus(t, ds, filament.RunCompleted); state.Error != "" {
		t.Fatalf("error = %q, want none", state.Error)
	}
}

// A worker failure can reach the tracker after the reaper's was saved.
func TestTrackerWorkerFailureFoldsAfterAReaperFailure(t *testing.T) {
	m, ds, env := started(t)
	deliver(t, m, 2, events.RunFailed, env, reaped)
	deliver(t, m, 3, events.RunFailed, env, events.RunFailedEvent{Error: "sink exploded", Records: 30})
	if state := wantStatus(t, ds, filament.RunFailed); state.Error != "sink exploded" || state.Records != 30 {
		t.Fatalf("run = %d records, error %q, want 30 and the worker's error", state.Records, state.Error)
	}
}

// The bus reports sequence 0 when it cannot read a message's metadata. Such a
// fact cannot be ordered, so it is left for a redelivery that can.
func TestTrackerRejectsAFactWithoutASequence(t *testing.T) {
	m, ds, env := started(t)
	ctx := context.Background()
	counted := sums{}
	m.mx = telemetry.New(counted)
	pause := events.RunPausedEvent{Committed: true, Quarantined: bad, QuarantineDelta: bad}
	for range 2 {
		if err := m.onFact(ctx, fakeMsg{fact: events.NewFact(events.RunPaused, env, pause)}); err == nil {
			t.Fatal("pause without a sequence was acknowledged")
		}
	}
	wantStatus(t, ds, filament.RunRunning)

	deliver(t, m, 2, events.RunPaused, env, pause)
	wantStatus(t, ds, filament.RunPaused)
	if got := counted["filament.records.quarantined"]; got != 2 {
		t.Fatalf("quarantined metric = %v, want 2", got)
	}
}

// A heartbeat must not hide the retry of an earlier fact that failed to fold.
func TestTrackerRetriesAFactAfterALaterHeartbeat(t *testing.T) {
	m, ds, _ := clocked(t)
	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	start := fakeMsg{fact: events.NewFact(events.RunStarted, env, events.RunStartedEvent{}), seq: 1}
	ds.failSave = true
	if err := m.onFact(context.Background(), start); err == nil {
		t.Fatal("start folded despite a failed save")
	}
	ds.failSave = false
	deliver(t, m, 2, events.Heartbeat, env, events.HeartbeatEvent{CPUSeconds: 1})
	if err := m.onFact(context.Background(), start); err != nil {
		t.Fatalf("redelivered start: %v", err)
	}
	wantStatus(t, ds, filament.RunRunning)
}

// Runs saved before outcome_seq existed hold an outcome with sequence 0.
func TestTrackerFoldsARetryForARunWithoutAnOutcomeSequence(t *testing.T) {
	m, ds, _ := clocked(t)
	ctx := context.Background()
	ended := time.Now().Add(-time.Minute)
	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	if err := ds.SaveRun(ctx, filament.RunState{Run: "r1", Tenant: "t1", Status: filament.RunPaused, EndedAt: &ended}); err != nil {
		t.Fatal(err)
	}
	if _, err := ds.DedupSeen(ctx, "t1", "r1", 7); err != nil {
		t.Fatal(err)
	}
	deliver(t, m, 6, events.RunCompleted, env, events.RunCompletedEvent{Records: 5, Quarantined: bad})
	if state := wantStatus(t, ds, filament.RunCompleted); state.Records != 5 || len(state.Quarantined) != 1 {
		t.Fatalf("run = %d records, quarantined %v, want the completion's", state.Records, state.Quarantined)
	}
}

func TestTrackerDoesNotReopenAnEndedRunWithoutAnOutcomeSequence(t *testing.T) {
	m, ds, _ := clocked(t)
	ended := time.Now()
	if err := ds.SaveRun(context.Background(), filament.RunState{Run: "r1", Tenant: "t1", Status: filament.RunCompleted, EndedAt: &ended}); err != nil {
		t.Fatal(err)
	}
	env := events.Envelope{Tenant: "t1", Run: "r1", At: ended.Add(-time.Minute)}
	deliver(t, m, 1, events.RunStarted, env, events.RunStartedEvent{})
	wantStatus(t, ds, filament.RunCompleted)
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
	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now().Truncate(time.Millisecond)}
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
	if state := wantStatus(t, ds, filament.RunCompleted); !state.StartedAt.Equal(env.At) {
		t.Fatalf("started at %v, want %v", state.StartedAt, env.At)
	}
}

// heldStore fails its first SaveRun once released, so a test can publish the
// facts that follow before the failure.
type heldStore struct {
	*sqlite.Store
	release chan struct{}
	failed  bool
}

func (s *heldStore) SaveRun(ctx context.Context, r filament.RunState) error {
	if !s.failed {
		s.failed = true
		<-s.release
		return errors.New("injected save failure")
	}
	return s.Store.SaveRun(ctx, r)
}

// A fact that fails to fold is retried before the facts published after it, so
// none of them can advance the mark past it.
func TestTrackerFoldsAFailedFactBeforeLaterOnes(t *testing.T) {
	ctx := t.Context()
	bus := inproc.New()
	ds := &heldStore{Store: sqlite.NewMemory(), release: make(chan struct{})}
	m := New()
	if err := m.Mount(ctx, module.Deps{DataStore: ds, Bus: bus}); err != nil {
		t.Fatal(err)
	}
	h := host.New(bus)
	if err := h.Run(ctx, m); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = h.Close()
		_ = bus.Close()
	})

	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now().Truncate(time.Millisecond)}
	resource := env
	resource.Resource = "users"
	for _, fact := range []events.Fact{
		events.NewFact(events.RunStarted, env, events.RunStartedEvent{}),
		events.NewFact(events.ResourceStarted, resource, events.ResourceStartedEvent{}),
	} {
		if err := events.Publish(ctx, bus, fact); err != nil {
			t.Fatal(err)
		}
	}
	close(ds.release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		state, err := ds.LoadRun(ctx, "t1", "r1")
		if err == nil && len(state.Resources) == 1 {
			if state.Status != filament.RunRunning || !state.StartedAt.Equal(env.At) {
				t.Fatalf("run = status %v, started at %v, want running since %v", state.Status, state.StartedAt, env.At)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("resource.started never folded: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
