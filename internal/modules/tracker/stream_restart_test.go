package tracker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/module"
)

const (
	streamTenant   = filament.TenantID("tenant")
	streamRun      = filament.RunID("run-a")
	streamResource = "orders"
)

// failOnceRunCheckpointStore fails the first run-scoped checkpoint save.
type failOnceRunCheckpointStore struct {
	filament.DataStore
	failed bool
}

func (s *failOnceRunCheckpointStore) SaveCheckpoint(ctx context.Context, tenant filament.TenantID, run filament.RunID, cp filament.Checkpoint) error {
	if !s.failed {
		s.failed = true
		return errors.New("checkpoint unavailable")
	}
	return s.DataStore.SaveCheckpoint(ctx, tenant, run, cp)
}

// streamFixture is a cdc_append run on a versioned route whose stored resume
// position starts at 0/100.
type streamFixture struct {
	t       *testing.T
	store   filament.DataStore
	request filament.RunRequest
	m       *Module
	seq     uint64
}

func newStreamFixture(t *testing.T, routed bool) *streamFixture {
	t.Helper()
	ctx := context.Background()
	store := sqlite.NewMemory()
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-1",
		IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionCDCAppend},
	}
	if routed {
		request.CheckpointRoute = "route/source/sink"
	}
	if err := store.SaveRun(ctx, filament.RunState{Run: streamRun, Tenant: streamTenant, Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	f := &streamFixture{t: t, store: store, request: request}
	if routed {
		key, _ := request.ResourceCheckpointKey(streamResource)
		prior := checkpoint.NewStreamDelta(streamResource, "0/100", 1)
		if err := store.SaveResourceCheckpoint(ctx, streamTenant, filament.ResourceCheckpointState{Key: key, Run: "run-0", Checkpoint: prior}); err != nil {
			t.Fatal(err)
		}
	}
	f.restart()
	return f
}

// restart replaces the tracker with a new process over the same store.
func (f *streamFixture) restart() {
	f.t.Helper()
	m := New()
	if err := m.Mount(context.Background(), module.Deps{DataStore: f.store}); err != nil {
		f.t.Fatalf("mount: %v", err)
	}
	f.m = m
}

func (f *streamFixture) env(resource string) events.Envelope {
	return events.Envelope{Tenant: streamTenant, Run: streamRun, Resource: resource, At: time.Now()}
}

func (f *streamFixture) next() uint64 {
	f.seq++
	return f.seq
}

func (f *streamFixture) batchMessage(lsn string, seq uint64) fakeMsg {
	return fakeMsg{seq: f.next(), fact: events.NewFact(events.BatchWritten, f.env(streamResource), events.BatchWrittenEvent{
		Records: 10, Checkpoint: checkpoint.NewStreamDelta(streamResource, lsn, seq),
		CheckpointPolicy: filament.CheckpointAfterCommit,
	})}
}

func (f *streamFixture) batch(lsn string, seq uint64) {
	f.t.Helper()
	if err := f.m.onFact(context.Background(), f.batchMessage(lsn, seq)); err != nil {
		f.t.Fatalf("batch %s: %v", lsn, err)
	}
}

func (f *streamFixture) resourceCompleted() {
	f.t.Helper()
	deliver(f.t, f.m, f.next(), events.ResourceCompleted, f.env(streamResource), events.ResourceCompletedEvent{Records: 10})
}

func (f *streamFixture) promoted() string {
	f.t.Helper()
	key, ok := f.request.ResourceCheckpointKey(streamResource)
	if !ok {
		f.t.Fatal("run has no checkpoint key")
	}
	state, err := f.store.LoadResourceCheckpoint(context.Background(), streamTenant, key)
	if err != nil {
		f.t.Fatal(err)
	}
	lsn, _, ok := checkpoint.ParseStream(state.Checkpoint)
	if !ok {
		f.t.Fatalf("stored checkpoint is not a stream cursor: %#v", state.Checkpoint.Raw())
	}
	return lsn
}

func TestCommittedStreamPositionSurvivesTrackerRestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "no_restart"
		if restart {
			name = "restart"
		}
		t.Run(name, func(t *testing.T) {
			f := newStreamFixture(t, true)
			f.batch("0/200", 2)
			if restart {
				f.restart()
			}
			f.resourceCompleted()
			if got := f.promoted(); got != "0/100" {
				t.Fatalf("position before the run commits = %q, want 0/100", got)
			}
			deliver(t, f.m, f.next(), events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 10})
			if got := f.promoted(); got != "0/200" {
				t.Fatalf("run completed with 10 committed records but the next run resumes from %q, want 0/200", got)
			}
		})
	}
}

func TestStreamPositionPromotionAfterRestartFollowsRunOutcome(t *testing.T) {
	tests := []struct {
		name     string
		terminal func(f *streamFixture)
		want     string
	}{
		{"completed", func(f *streamFixture) {
			deliver(t, f.m, f.next(), events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 10})
		}, "0/200"},
		{"committed pause", func(f *streamFixture) {
			deliver(t, f.m, f.next(), events.RunPaused, f.env(""), events.RunPausedEvent{Committed: true})
		}, "0/200"},
		{"uncommitted pause", func(f *streamFixture) {
			deliver(t, f.m, f.next(), events.RunPaused, f.env(""), events.RunPausedEvent{})
		}, "0/100"},
		{"failed", func(f *streamFixture) {
			deliver(t, f.m, f.next(), events.RunFailed, f.env(""), events.RunFailedEvent{Error: "sink"})
		}, "0/100"},
		{"canceled", func(f *streamFixture) {
			deliver(t, f.m, f.next(), events.RunCanceled, f.env(""), events.RunCanceledEvent{})
		}, "0/100"},
		{"completed with the resource failed", func(f *streamFixture) {
			deliver(t, f.m, f.next(), events.RunCompleted, f.env(""), events.RunCompletedEvent{FailedResources: []string{streamResource}})
		}, "0/100"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newStreamFixture(t, true)
			f.batch("0/200", 2)
			f.restart()
			tt.terminal(f)
			if got := f.promoted(); got != tt.want {
				t.Fatalf("stored position = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRestartedTrackerKeepsTheNewestStreamPosition(t *testing.T) {
	f := newStreamFixture(t, true)
	f.batch("0/200", 5)
	f.restart()
	// A writer's earlier batch fact lands after the restart.
	f.batch("0/150", 3)
	deliver(t, f.m, f.next(), events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 20})
	if got := f.promoted(); got != "0/200" {
		t.Fatalf("stored position = %q, want 0/200", got)
	}
}

func TestStreamPositionSaveFailureNaksTheBatchFact(t *testing.T) {
	f := newStreamFixture(t, true)
	f.store = &failOnceRunCheckpointStore{DataStore: f.store}
	f.restart()
	msg := f.batchMessage("0/200", 2)
	if err := f.m.onFact(context.Background(), msg); err == nil {
		t.Fatal("batch fact was acked although its position was not saved")
	}
	if err := f.m.onFact(context.Background(), msg); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	f.restart()
	deliver(t, f.m, f.next(), events.ResourceStarted, f.env(streamResource), events.ResourceStartedEvent{})
	state, err := f.store.LoadRun(context.Background(), streamTenant, streamRun)
	if err != nil {
		t.Fatal(err)
	}
	if state.Records != 10 {
		t.Fatalf("records after a redelivered batch = %d, want 10", state.Records)
	}
	deliver(t, f.m, f.next(), events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 10})
	if got := f.promoted(); got != "0/200" {
		t.Fatalf("stored position = %q, want 0/200", got)
	}
}

func TestUnroutedStreamRunSavesNoTentativePosition(t *testing.T) {
	f := newStreamFixture(t, false)
	f.batch("0/200", 2)
	_, err := f.store.LoadCheckpoint(context.Background(), streamTenant, streamRun, streamResource)
	if !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("unrouted run saved a tentative position: %v", err)
	}
}

func TestRedeliveredTerminalFactDoesNotRewindTheStreamPosition(t *testing.T) {
	f := newStreamFixture(t, true)
	f.batch("0/200", 2)
	f.restart()
	terminal := fakeMsg{seq: f.next(), fact: events.NewFact(events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 10})}
	if err := f.m.onFact(context.Background(), terminal); err != nil {
		t.Fatal(err)
	}
	if got := f.promoted(); got != "0/200" {
		t.Fatalf("stored position = %q, want 0/200", got)
	}
	// A later run on the route commits further, then the broker redelivers
	// this run's terminal fact to a tracker that holds nothing in memory.
	key, _ := f.request.ResourceCheckpointKey(streamResource)
	later := checkpoint.NewStreamDelta(streamResource, "0/500", 9)
	if err := f.store.SaveResourceCheckpoint(context.Background(), streamTenant, filament.ResourceCheckpointState{Key: key, Run: "run-b", Checkpoint: later}); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if err := f.m.onFact(context.Background(), terminal); err != nil {
		t.Fatal(err)
	}
	if got := f.promoted(); got != "0/500" {
		t.Fatalf("redelivered terminal fact moved the stored position to %q, want 0/500", got)
	}
}

func TestEndedAttemptDoesNotSeedTheNextAttemptOfTheRun(t *testing.T) {
	endings := []struct {
		name string
		fact func(f *streamFixture)
	}{
		{"uncommitted pause", func(f *streamFixture) {
			deliver(t, f.m, f.next(), events.RunPaused, f.env(""), events.RunPausedEvent{})
		}},
		{"failure", func(f *streamFixture) {
			deliver(t, f.m, f.next(), events.RunFailed, f.env(""), events.RunFailedEvent{Error: "sink"})
		}},
	}
	for _, ending := range endings {
		t.Run(ending.name, func(t *testing.T) {
			f := newStreamFixture(t, true)
			f.batch("0/200", 5)
			f.restart()
			ending.fact(f)
			// The next attempt resumes from the stored 0/100 and its own
			// batch numbering starts over. Rows up to 0/200 were rolled back.
			f.restart()
			f.batch("0/150", 2)
			deliver(t, f.m, f.next(), events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 10})
			if got := f.promoted(); got != "0/150" {
				t.Fatalf("stored position = %q, want 0/150 (the rolled-back 0/200 must not be promoted)", got)
			}
		})
	}
}

// countingCheckpointStore counts run-scoped checkpoint saves.
type countingCheckpointStore struct {
	filament.DataStore
	saves int
}

func (s *countingCheckpointStore) SaveCheckpoint(ctx context.Context, tenant filament.TenantID, run filament.RunID, cp filament.Checkpoint) error {
	s.saves++
	return s.DataStore.SaveCheckpoint(ctx, tenant, run, cp)
}

func TestUnchangedStreamPositionIsNotSavedAgain(t *testing.T) {
	f := newStreamFixture(t, true)
	counter := &countingCheckpointStore{DataStore: f.store}
	f.store = counter
	f.restart()
	f.batch("0/200", 5)
	f.batch("0/200", 5) // a batch that moved nothing
	f.batch("0/150", 3) // a late, older batch
	if counter.saves != 1 {
		t.Fatalf("run-scoped saves = %d, want 1", counter.saves)
	}
	f.batch("0/300", 6)
	if counter.saves != 2 {
		t.Fatalf("run-scoped saves after an advance = %d, want 2", counter.saves)
	}
}

func TestRecoveredStreamPositionNeverMovesTheRouteBack(t *testing.T) {
	f := newStreamFixture(t, true)
	f.batch("0/200", 2)
	// Another run on the route commits past this run's saved position.
	key, _ := f.request.ResourceCheckpointKey(streamResource)
	later := checkpoint.NewStreamDelta(streamResource, "0/500", 9)
	if err := f.store.SaveResourceCheckpoint(context.Background(), streamTenant, filament.ResourceCheckpointState{Key: key, Run: "run-b", Checkpoint: later}); err != nil {
		t.Fatal(err)
	}
	f.restart()
	deliver(t, f.m, f.next(), events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 10})
	if got := f.promoted(); got != "0/500" {
		t.Fatalf("stored position = %q, want 0/500", got)
	}
}

func TestSavedPositionOfAResourceWithNoRecordedStatePromotes(t *testing.T) {
	f := newStreamFixture(t, true)
	now := time.Now()
	f.m.now = func() time.Time { return now }
	// Another resource's batch takes the totals flush. The orders batch folds
	// into pending totals, so no resource row reaches the store for it, and the
	// request names no resources.
	other := fakeMsg{seq: f.next(), fact: events.NewFact(events.BatchWritten, f.env("customers"), events.BatchWrittenEvent{Records: 1})}
	if err := f.m.onFact(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	f.batch("0/200", 2)
	f.restart()
	deliver(t, f.m, f.next(), events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 11})
	if got := f.promoted(); got != "0/200" {
		t.Fatalf("stored position = %q, want 0/200", got)
	}
	saved, err := f.store.LoadCheckpoint(context.Background(), streamTenant, streamRun, streamResource)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := checkpoint.ParseStream(saved); ok {
		t.Fatalf("saved position was not cleared: %#v", saved.Raw())
	}
}

// failRouteReadStore fails route checkpoint reads while armed.
type failRouteReadStore struct {
	filament.DataStore
	armed bool
}

func (s *failRouteReadStore) LoadResourceCheckpoint(ctx context.Context, tenant filament.TenantID, key filament.ResourceCheckpointKey) (filament.ResourceCheckpointState, error) {
	if s.armed {
		return filament.ResourceCheckpointState{}, errors.New("route read unavailable")
	}
	return s.DataStore.LoadResourceCheckpoint(ctx, tenant, key)
}

func (f *streamFixture) commitOnAnotherRun(lsn string, seq uint64) {
	f.t.Helper()
	key, _ := f.request.ResourceCheckpointKey(streamResource)
	cp := checkpoint.NewStreamDelta(streamResource, lsn, seq)
	if err := f.store.SaveResourceCheckpoint(context.Background(), streamTenant, filament.ResourceCheckpointState{Key: key, Run: "run-b", Checkpoint: cp}); err != nil {
		f.t.Fatal(err)
	}
}

func TestRouteReadFailureAtTerminalDoesNotMoveTheRouteBack(t *testing.T) {
	f := newStreamFixture(t, true)
	f.batch("0/200", 2)
	f.commitOnAnotherRun("0/500", 9)
	reads := &failRouteReadStore{DataStore: f.store}
	f.store = reads
	f.restart()
	terminal := fakeMsg{seq: f.next(), fact: events.NewFact(events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 10})}
	reads.armed = true
	if err := f.m.onFact(context.Background(), terminal); err == nil {
		t.Fatal("terminal fact was acked although the route checkpoint could not be read")
	}
	reads.armed = false
	if got := f.promoted(); got != "0/500" {
		t.Fatalf("stored position after the failed read = %q, want 0/500", got)
	}
	saved, err := f.store.LoadCheckpoint(context.Background(), streamTenant, streamRun, streamResource)
	if err != nil {
		t.Fatal(err)
	}
	if lsn, _, ok := checkpoint.ParseStream(saved); !ok || lsn != "0/200" {
		t.Fatalf("saved position was cleared before promotion settled: %#v", saved.Raw())
	}
	if err := f.m.onFact(context.Background(), terminal); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	if got := f.promoted(); got != "0/500" {
		t.Fatalf("stored position after the redelivery = %q, want 0/500", got)
	}
}

func TestRouteReadFailureWhileSeedingNaksTheBatchFact(t *testing.T) {
	f := newStreamFixture(t, true)
	reads := &failRouteReadStore{DataStore: f.store}
	f.store = reads
	f.restart()
	reads.armed = true
	msg := f.batchMessage("0/200", 2)
	if err := f.m.onFact(context.Background(), msg); err == nil {
		t.Fatal("batch fact was acked although the route checkpoint could not be read")
	}
	reads.armed = false
	if err := f.m.onFact(context.Background(), msg); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	deliver(t, f.m, f.next(), events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 10})
	if got := f.promoted(); got != "0/200" {
		t.Fatalf("stored position = %q, want 0/200", got)
	}
}

// failRunSaveStore fails run saves while armed.
type failRunSaveStore struct {
	filament.DataStore
	armed bool
}

func (s *failRunSaveStore) SaveRun(ctx context.Context, state filament.RunState) error {
	if s.armed {
		return errors.New("run save unavailable")
	}
	return s.DataStore.SaveRun(ctx, state)
}

func TestBitmapCompletionPersistsAfterATotalsSaveRetry(t *testing.T) {
	ctx := context.Background()
	base := sqlite.NewMemory()
	store := &failRunSaveStore{DataStore: base}
	request := filament.RunRequest{IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert}}
	if err := base.SaveRun(ctx, filament.RunState{Run: "r1", Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{Mode: checkpoint.ModeBitmap, Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}}}.ToCheckpoint("users")
	if err := base.SaveCheckpoint(ctx, "t1", "r1", plan); err != nil {
		t.Fatal(err)
	}
	m := New()
	if err := m.Mount(ctx, module.Deps{DataStore: store}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	m.now = func() time.Time { return now }
	env := events.Envelope{Tenant: "t1", Run: "r1", Resource: "users", At: now}
	deliver(t, m, 1, events.BatchWritten, env, events.BatchWrittenEvent{Records: 5, Checkpoint: checkpoint.NewCoarseAck("users", 0, 5)})

	// The completion marker lands when the totals flush is due, and that save fails.
	now = now.Add(2 * totalsFlushInterval)
	done := fakeMsg{seq: 2, fact: events.NewFact(events.BatchWritten, env, events.BatchWrittenEvent{Checkpoint: checkpoint.NewCoarseDone("users", 0, 5)})}
	store.armed = true
	if err := m.onFact(ctx, done); err == nil {
		t.Fatal("completion marker was acked although its totals did not save")
	}
	store.armed = false
	if err := m.onFact(ctx, done); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	stored, err := base.LoadCheckpoint(ctx, "t1", "r1", "users")
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored)
	if !ok || !ks.Shards[0].Done {
		t.Fatalf("completed shard was not persisted: %#v", stored.Raw())
	}
}

func TestDiscardedResourceDoesNotSeedItsNextBatches(t *testing.T) {
	f := newStreamFixture(t, true)
	f.batch("0/200", 5)
	deliver(t, f.m, f.next(), events.ResourceFailed, f.env(streamResource), events.ResourceFailedEvent{Error: "sink", Discarded: true})
	saved, err := f.store.LoadCheckpoint(context.Background(), streamTenant, streamRun, streamResource)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := checkpoint.ParseStream(saved); ok {
		t.Fatalf("discarded position was not cleared: %#v", saved.Raw())
	}
	// The next batch starts from the route checkpoint, not the rolled-back 0/200.
	f.restart()
	f.batch("0/150", 2)
	saved, err = f.store.LoadCheckpoint(context.Background(), streamTenant, streamRun, streamResource)
	if err != nil {
		t.Fatal(err)
	}
	if lsn, _, ok := checkpoint.ParseStream(saved); !ok || lsn != "0/150" {
		t.Fatalf("saved position = %#v, want 0/150", saved.Raw())
	}
}

func TestResourceIsRecordedOncePerRun(t *testing.T) {
	f := newStreamFixture(t, true)
	runs := &countingRunSaveStore{DataStore: f.store}
	f.store = runs
	f.restart()
	now := time.Now()
	f.m.now = func() time.Time { return now }
	f.batch("0/200", 2)
	base := runs.saves
	f.batch("0/300", 3)
	f.batch("0/400", 4)
	if runs.saves != base {
		t.Fatalf("run saves grew from %d to %d across later batches of a recorded resource", base, runs.saves)
	}
}

// countingRunSaveStore counts run saves.
type countingRunSaveStore struct {
	filament.DataStore
	saves int
}

func (s *countingRunSaveStore) SaveRun(ctx context.Context, state filament.RunState) error {
	s.saves++
	return s.DataStore.SaveRun(ctx, state)
}

func TestDiscardKeepsTheResumeCursorOfAnUnroutedRun(t *testing.T) {
	f := newStreamFixture(t, false)
	own := checkpoint.NewStreamDelta(streamResource, "0/200", 5)
	if err := f.store.SaveCheckpoint(context.Background(), streamTenant, streamRun, own); err != nil {
		t.Fatal(err)
	}
	deliver(t, f.m, f.next(), events.ResourceFailed, f.env(streamResource), events.ResourceFailedEvent{Error: "sink", Discarded: true})
	got, err := f.store.LoadCheckpoint(context.Background(), streamTenant, streamRun, streamResource)
	if err != nil {
		t.Fatal(err)
	}
	if lsn, _, ok := checkpoint.ParseStream(got); !ok || lsn != "0/200" {
		t.Fatalf("an unrouted run's resume cursor was overwritten: %#v", got.Raw())
	}
}

func TestRetriedAttemptDoesNotInheritTheLostAttemptsPosition(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "no_restart"
		if restart {
			name = "restart"
		}
		t.Run(name, func(t *testing.T) {
			f := newStreamFixture(t, true)
			// Attempt 1 saves a position, then its worker crashes with no terminal fact.
			f.batch("0/200", 50)
			if restart {
				f.restart()
			}
			// Attempt 2 starts under the same run and resumes from the route checkpoint.
			deliver(t, f.m, f.next(), events.RunStarted, f.env(""), events.RunStartedEvent{})
			f.batch("0/150", 11)
			deliver(t, f.m, f.next(), events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 10})
			if got := f.promoted(); got != "0/150" {
				t.Fatalf("stored position = %q, want 0/150 (attempt 1's uncommitted 0/200 must not be promoted)", got)
			}
		})
	}
}

func TestOnlyRoutedCDCRunsMayHoldStreams(t *testing.T) {
	ctx := context.Background()
	for name, tt := range map[string]struct {
		request filament.RunRequest
		want    bool
	}{
		"routed cdc":   {filament.RunRequest{PipelineID: "p", PipelineVersionID: "v", CheckpointRoute: "r", IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionCDCAppend}}, true},
		"unrouted cdc": {filament.RunRequest{PipelineID: "p", PipelineVersionID: "v", IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionCDCAppend}}, false},
		"routed full":  {filament.RunRequest{PipelineID: "p", PipelineVersionID: "v", CheckpointRoute: "r", IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionFullUpsert}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, ds := mounted(t)
			if err := ds.SaveRun(ctx, filament.RunState{Run: "r1", Tenant: "t1", Status: filament.RunRunning, Request: tt.request}); err != nil {
				t.Fatal(err)
			}
			got, err := m.mayHoldStreams(ctx, "t1", "r1")
			if err != nil || got != tt.want {
				t.Fatalf("mayHoldStreams = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}

// commitThenFailClearStore commits the first cleared marker it is given and
// still reports a failure, as a store can when its reply is lost.
type commitThenFailClearStore struct {
	filament.DataStore
	armed bool
}

func (s *commitThenFailClearStore) SaveCheckpoint(ctx context.Context, tenant filament.TenantID, run filament.RunID, cp filament.Checkpoint) error {
	err := s.DataStore.SaveCheckpoint(ctx, tenant, run, cp)
	if err == nil && s.armed && cp.Raw()["mode"] == clearedMode {
		s.armed = false
		return errors.New("reply lost")
	}
	return err
}

func TestFailedClearDoesNotSuppressTheNextSave(t *testing.T) {
	f := newStreamFixture(t, true)
	clears := &commitThenFailClearStore{DataStore: f.store}
	f.store = clears
	f.restart()
	f.batch("0/200", 5)
	// A retried attempt starts. Its reset commits the cleared marker but reports a failure.
	started := fakeMsg{seq: f.next(), fact: events.NewFact(events.RunStarted, f.env(""), events.RunStartedEvent{})}
	clears.armed = true
	if err := f.m.onFact(context.Background(), started); err == nil {
		t.Fatal("run.started was acked although its reset failed")
	}
	if err := f.m.onFact(context.Background(), started); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	// The new attempt reaches the same position again and must save it.
	f.batch("0/200", 5)
	f.restart()
	deliver(t, f.m, f.next(), events.RunCompleted, f.env(""), events.RunCompletedEvent{Records: 10})
	if got := f.promoted(); got != "0/200" {
		t.Fatalf("stored position = %q, want 0/200 (the position was not saved again)", got)
	}
}
