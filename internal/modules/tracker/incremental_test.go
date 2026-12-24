package tracker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/telemetry"
)

type failOnceCheckpointStore struct {
	filament.DataStore
	failed bool
}

func (s *failOnceCheckpointStore) SaveResourceCheckpoint(ctx context.Context, tenant filament.TenantID, state filament.ResourceCheckpointState) error {
	if !s.failed {
		s.failed = true
		return errors.New("checkpoint unavailable")
	}
	return s.DataStore.SaveResourceCheckpoint(ctx, tenant, state)
}

func TestWatermarkProgressIsNotPersistedBeforeBatchWrite(t *testing.T) {
	m := New()
	m.ds = sqlite.NewMemory()
	cp := &filament.CheckpointData{ResourceName: "users", Cursor: map[string]any{"updated_at": "2026-08-18T00:00:00Z"}}
	err := m.apply(context.Background(), events.NewFact(
		events.WatermarkAdvanced,
		events.Envelope{Tenant: "tenant", Run: "run", Resource: "users"},
		events.WatermarkAdvancedEvent{Checkpoint: cp},
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.cp) != 0 {
		t.Fatalf("observed watermark entered durable accumulator: %#v", m.cp)
	}
}

func TestIncrementalCheckpointBecomesDurableOnlyAfterCommit(t *testing.T) {
	ctx := context.Background()
	store := sqlite.NewMemory()
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	if err := store.SaveRun(ctx, filament.RunState{Run: "run-a", Tenant: "tenant", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	m := New()
	m.ds = store
	cp := filament.NewCheckpoint("users").Set("watermark", "2026-08-04T00:00:00Z")
	if err := m.saveCheckpoint(ctx, "tenant", "run-a", cp); err != nil {
		t.Fatal(err)
	}
	m.cp[ckKey{run: "run-a", resource: "users"}] = cp
	if _, err := m.flushRunFor(ctx, "tenant", "run-a", false, checkpointReason("flush")); err != nil {
		t.Fatal(err)
	}
	key, _ := request.ResourceCheckpointKey("users")
	if _, err := store.LoadResourceCheckpoint(ctx, "tenant", key); err == nil {
		t.Fatal("partial run persisted a tentative checkpoint")
	}
	if _, err := m.flushRunFor(ctx, "tenant", "run-a", true, checkpointReason("flush")); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadResourceCheckpoint(ctx, "tenant", key)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Checkpoint.String("watermark") != "2026-08-04T00:00:00Z" {
		t.Fatalf("stored checkpoint = %#v", stored.Checkpoint.Raw())
	}
	if got := m.loadCheckpoint(ctx, "tenant", "run-a", "users"); got == nil || got.String("watermark") == "" {
		t.Fatalf("loaded checkpoint = %#v", got)
	}
}

func TestPausedAcknowledgementCommitsCheckpoint(t *testing.T) {
	ctx := context.Background()
	store := sqlite.NewMemory()
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	state := filament.RunState{Run: "run-a", Tenant: "tenant", Status: filament.RunRunning, Request: request}
	if err := store.SaveRun(ctx, state); err != nil {
		t.Fatal(err)
	}
	m := New()
	m.ds = store
	cp := filament.NewCheckpoint("users").Set("watermark", "2026-08-04T00:00:00Z")
	m.cp[ckKey{run: "run-a", resource: "users"}] = cp
	m.boundary[ckKey{run: "run-a", resource: "users"}] = filament.CheckpointAfterCommit
	if err := m.apply(ctx, events.NewFact(
		events.RunPaused,
		events.Envelope{Tenant: "tenant", Run: "run-a"},
		events.RunPausedEvent{Committed: true},
	)); err != nil {
		t.Fatal(err)
	}
	key, _ := request.ResourceCheckpointKey("users")
	stored, err := store.LoadResourceCheckpoint(ctx, "tenant", key)
	if err != nil {
		t.Fatal(err)
	}
	if got := stored.Checkpoint.String("watermark"); got != "2026-08-04T00:00:00Z" {
		t.Fatalf("paused checkpoint = %q", got)
	}
}

func TestPausedAcknowledgementWaitsForCheckpointPromotion(t *testing.T) {
	ctx := context.Background()
	base := sqlite.NewMemory()
	store := &failOnceCheckpointStore{DataStore: base}
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	if err := base.SaveRun(ctx, filament.RunState{Run: "run-a", Tenant: "tenant", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	m := New()
	m.ds = store
	cp := filament.NewCheckpoint("users").Set("watermark", "2026-08-04T00:00:00Z")
	m.cp[ckKey{run: "run-a", resource: "users"}] = cp
	m.boundary[ckKey{run: "run-a", resource: "users"}] = filament.CheckpointAfterCommit
	msg := fakeMsg{seq: 7, fact: events.NewFact(
		events.RunPaused,
		events.Envelope{Tenant: "tenant", Run: "run-a"},
		events.RunPausedEvent{Committed: true},
	)}
	if err := m.onFact(ctx, msg); err == nil {
		t.Fatal("pause succeeded despite failed checkpoint promotion")
	}
	state, err := base.LoadRun(ctx, "tenant", "run-a")
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != filament.RunRunning {
		t.Fatalf("status after failed promotion = %v, want running", state.Status)
	}
	if err := m.onFact(ctx, msg); err != nil {
		t.Fatalf("retry pause: %v", err)
	}
	state, err = base.LoadRun(ctx, "tenant", "run-a")
	if err != nil || state.Status != filament.RunPaused {
		t.Fatalf("status after retry = %v, %v", state.Status, err)
	}
}

func TestCDCCheckpointBecomesDurableOnlyAfterCommit(t *testing.T) {
	ctx := context.Background()
	store := sqlite.NewMemory()
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionCDCMerge},
	}
	if err := store.SaveRun(ctx, filament.RunState{Run: "run-a", Tenant: "tenant", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	m := New()
	m.ds = store
	cp := checkpoint.NewStreamDelta("users", "0/16B6C50", 8)
	m.cp[ckKey{run: "run-a", resource: "users"}] = cp
	if _, err := m.flushRunFor(ctx, "tenant", "run-a", false, checkpointReason("flush")); err != nil {
		t.Fatal(err)
	}
	key, _ := request.ResourceCheckpointKey("users")
	if _, err := store.LoadResourceCheckpoint(ctx, "tenant", key); err == nil {
		t.Fatal("partial CDC run persisted a tentative checkpoint")
	}
	if _, err := m.flushRunFor(ctx, "tenant", "run-a", true, checkpointReason("flush")); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadResourceCheckpoint(ctx, "tenant", key)
	if err != nil {
		t.Fatal(err)
	}
	lsn, _, ok := checkpoint.ParseStream(stored.Checkpoint)
	if !ok || lsn != "0/16B6C50" {
		t.Fatalf("stored CDC checkpoint = %#v", stored.Checkpoint)
	}
}

func TestCompletedBackfillPromotesInitialWatermarkAfterRunCommit(t *testing.T) {
	ctx := context.Background()
	store := sqlite.NewMemory()
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	if err := store.SaveRun(ctx, filament.RunState{Run: "run-a", Tenant: "tenant", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	backfill := checkpoint.AsIncrementalBackfill(
		checkpoint.KeysetCheckpoint{Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}}},
		[]string{"updated_at", "id"}, []string{"timestamptz", "bigint"},
		[]string{"2026-08-04T00:00:00Z", "9"}, 300,
	).ToCheckpoint("users")
	key, _ := request.ResourceCheckpointKey("users")
	if err := store.SaveResourceCheckpoint(ctx, "tenant", filament.ResourceCheckpointState{Key: key, Run: "run-a", Checkpoint: backfill}); err != nil {
		t.Fatal(err)
	}
	m := New()
	m.ds = store
	m.boundary[ckKey{run: "run-a", resource: "users"}] = filament.CheckpointAfterCommit
	m.flushResource(ctx, "tenant", "run-a", "users")
	beforeCommit, err := store.LoadResourceCheckpoint(ctx, "tenant", key)
	if err != nil {
		t.Fatal(err)
	}
	beforePlan, ok := checkpoint.ParseKeyset(beforeCommit.Checkpoint)
	if !ok || beforePlan.Mode != checkpoint.ModeIncrementalBackfill {
		t.Fatalf("resource completion promoted checkpoint before commit: %#v", beforeCommit.Checkpoint.Raw())
	}
	if _, err := m.flushRunFor(ctx, "tenant", "run-a", true, checkpointReason("flush")); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadResourceCheckpoint(ctx, "tenant", key)
	if err != nil {
		t.Fatal(err)
	}
	plan, ok := checkpoint.ParseKeyset(stored.Checkpoint)
	if !ok || plan.Mode != checkpoint.ModeIncremental {
		t.Fatalf("checkpoint was not promoted: %#v", stored.Checkpoint.Raw())
	}
}

func TestOpaqueTerminalTokenRequiresSuccessfulCommit(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprint(commit), func(t *testing.T) {
			ctx := context.Background()
			store := sqlite.NewMemory()
			request := filament.RunRequest{PipelineID: "pipe", PipelineVersionID: "version", CheckpointRoute: "route", IngestionTypes: map[string]filament.IngestionType{"jobs": filament.IngestionIncrementalUpsert}}
			if err := store.SaveRun(ctx, filament.RunState{Run: "run", Tenant: "tenant", Status: filament.RunRunning, Request: request}); err != nil {
				t.Fatal(err)
			}
			initial := checkpoint.KeysetCheckpoint{Mode: checkpoint.ModeIncremental, Cols: []string{"jobs_export_token"}, Types: []string{"string"}, Meta: map[string]string{"response_cursor": "identity"}, Shards: []checkpoint.KeysetShard{{Key: []string{"old"}}}}.ToCheckpoint("jobs")
			key, _ := request.ResourceCheckpointKey("jobs")
			if err := store.SaveResourceCheckpoint(ctx, "tenant", filament.ResourceCheckpointState{Key: key, Checkpoint: initial}); err != nil {
				t.Fatal(err)
			}
			m := New()
			m.ds = store
			m.cp[ckKey{run: "run", resource: "jobs"}] = initial
			if err := m.apply(ctx, events.NewFact(events.BatchWritten, events.Envelope{Tenant: "tenant", Run: "run", Resource: "jobs"}, events.BatchWrittenEvent{Checkpoint: checkpoint.NewShardDelta("jobs", 0, []string{"new"}), CheckpointPolicy: filament.CheckpointAfterCommit})); err != nil {
				t.Fatal(err)
			}
			if _, err := m.flushRunFor(ctx, "tenant", "run", false, checkpointReason("flush")); err != nil {
				t.Fatal(err)
			}
			stored, err := store.LoadResourceCheckpoint(ctx, "tenant", key)
			if err != nil {
				t.Fatal(err)
			}
			cp, _ := checkpoint.ParseKeyset(stored.Checkpoint)
			if cp.Shards[0].Key[0] != "old" {
				t.Fatal("checkpoint advanced before commit")
			}
			if _, err := m.flushRunFor(ctx, "tenant", "run", commit, checkpointReason("flush")); err != nil {
				t.Fatal(err)
			}
			stored, err = store.LoadResourceCheckpoint(ctx, "tenant", key)
			if err != nil {
				t.Fatal(err)
			}
			cp, _ = checkpoint.ParseKeyset(stored.Checkpoint)
			want := "old"
			if commit {
				want = "new"
			}
			if cp.Shards[0].Key[0] != want || cp.Meta["response_cursor"] != "identity" {
				t.Fatalf("checkpoint=%+v", cp)
			}
		})
	}
}

func TestReplayableJobStatePersistsPerRunBeforeCommit(t *testing.T) {
	ctx := t.Context()
	store := sqlite.NewMemory()
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "v1", CheckpointRoute: "route",
		IngestionTypes: map[string]filament.IngestionType{"items": filament.IngestionIncrementalUpsert},
	}
	if err := store.SaveRun(ctx, filament.RunState{Run: "run", Tenant: "tenant", Request: request}); err != nil {
		t.Fatal(err)
	}
	makeCP := func(value string) filament.Checkpoint {
		return checkpoint.KeysetCheckpoint{Mode: checkpoint.ModeIncremental, Cols: []string{"export_state"}, Types: []string{"string"}, Meta: map[string]string{checkpoint.ReplayOnResume: "true"}, Shards: []checkpoint.KeysetShard{{Key: []string{value}}}}.ToCheckpoint("items")
	}
	key, _ := request.ResourceCheckpointKey("items")
	if err := store.SaveResourceCheckpoint(ctx, "tenant", filament.ResourceCheckpointState{Key: key, Run: "previous", Checkpoint: makeCP("committed")}); err != nil {
		t.Fatal(err)
	}
	m := New()
	m.ds = store
	slot := ckKey{run: "run", resource: "items"}
	m.boundary[slot] = filament.CheckpointAfterCommit
	active := makeCP("active-job")
	if err := m.saveCheckpoint(ctx, "tenant", "run", active); err != nil {
		t.Fatal(err)
	}
	m.cp[slot] = active
	if _, err := m.flushRunFor(ctx, "tenant", "run", false, checkpointReason("flush")); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadCheckpoint(ctx, "tenant", "run", "items")
	if err != nil {
		t.Fatal(err)
	}
	ks, _ := checkpoint.ParseKeyset(got)
	if ks.Shards[0].Key[0] != "active-job" {
		t.Fatalf("run state = %#v", ks)
	}
	durable, err := store.LoadResourceCheckpoint(ctx, "tenant", key)
	if err != nil {
		t.Fatal(err)
	}
	ks, _ = checkpoint.ParseKeyset(durable.Checkpoint)
	if ks.Shards[0].Key[0] != "committed" {
		t.Fatal("tentative state leaked across runs")
	}
	restarted := New()
	restarted.ds = store
	ks, _ = checkpoint.ParseKeyset(restarted.loadCheckpoint(ctx, "tenant", "run", "items"))
	if ks.Shards[0].Key[0] != "active-job" {
		t.Fatal("restart lost job identity")
	}
	if _, err := m.flushRunFor(ctx, "tenant", "run", true, checkpointReason("flush")); err != nil {
		t.Fatal(err)
	}
	durable, err = store.LoadResourceCheckpoint(ctx, "tenant", key)
	if err != nil {
		t.Fatal(err)
	}
	ks, _ = checkpoint.ParseKeyset(durable.Checkpoint)
	if ks.Shards[0].Key[0] != "active-job" {
		t.Fatal("commit did not promote state")
	}
}

// streamStore reports the run's replication stream with the given status and,
// once it is retired, refuses a position on it as Postgres does.
type streamStore struct {
	*sqlite.Store
	status filament.ReplicationStreamStatus
}

func (s streamStore) LoadReplicationStream(_ context.Context, id string) (filament.ReplicationStream, error) {
	return filament.ReplicationStream{ID: id, Tenant: "tenant", Status: s.status}, nil
}

func (s streamStore) SaveResourceCheckpoint(ctx context.Context, tenant filament.TenantID, state filament.ResourceCheckpointState) error {
	if s.status == filament.ReplicationStreamRetired {
		return fmt.Errorf("save: %w", filament.ErrStreamRetired)
	}
	return s.Store.SaveResourceCheckpoint(ctx, tenant, state)
}

// A run the reaper failed while it was still executing can finish after the
// control plane retired its stream. Its outcome folds as failed: no later run
// resumes from what it committed, and a paused run must not be resumed onto a
// stream that is gone. That holds whether the store refused its position or
// the reap's fold had already dropped its cursors. The fold still acks, since
// redelivering the fact cannot save the position.
func TestLateOutcomeOnARetiredStreamFoldsFailed(t *testing.T) {
	reapedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	completed := events.NewFact(events.RunCompleted, events.Envelope{Tenant: "tenant", Run: "run-a"}, events.RunCompletedEvent{Records: 8})
	for _, tt := range []struct {
		name   string
		status filament.RunStatus
		ended  *time.Time
		stream filament.ReplicationStreamStatus
		// cursor holds an unsaved position, as when batches folded after the
		// reap.
		cursor bool
		fact   events.Fact
		want   filament.RunStatus
		// counted is the run's filament.runs increment, or empty when the
		// reap's fold already counted it.
		counted      string
		publishFails bool
	}{
		{
			name: "completed while running", status: filament.RunRunning, stream: filament.ReplicationStreamRetired, cursor: true,
			fact: completed, want: filament.RunFailed, counted: "failed/worker_lost",
		},
		{
			name: "completed after the reap", status: filament.RunFailed, ended: &reapedAt, stream: filament.ReplicationStreamRetired, cursor: true,
			fact: completed, want: filament.RunFailed,
		},
		{
			name: "refusal publish fails", status: filament.RunFailed, ended: &reapedAt, stream: filament.ReplicationStreamRetired, cursor: true,
			fact: completed, want: filament.RunFailed, publishFails: true,
		},
		{
			name: "completed after the reap dropped its cursors", status: filament.RunFailed, ended: &reapedAt, stream: filament.ReplicationStreamRetired,
			fact: completed, want: filament.RunFailed,
		},
		{
			name: "paused after the reap", status: filament.RunFailed, ended: &reapedAt, stream: filament.ReplicationStreamRetired, cursor: true,
			fact: events.NewFact(events.RunPaused, events.Envelope{Tenant: "tenant", Run: "run-a"}, events.RunPausedEvent{Committed: true}),
			want: filament.RunFailed,
		},
		{
			name: "completed on its active stream", status: filament.RunRunning, stream: filament.ReplicationStreamActive,
			fact: completed, want: filament.RunCompleted, counted: "completed/",
		},
		{
			// Its pipeline was deleted after it completed, which retired its
			// stream, and then the completion was delivered again.
			name: "completion replayed after its stream retired", status: filament.RunCompleted, ended: &reapedAt, stream: filament.ReplicationStreamRetired,
			fact: completed, want: filament.RunCompleted, counted: "completed/",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := streamStore{Store: sqlite.NewMemory(), status: tt.stream}
			request := filament.RunRequest{
				PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
				ReplicationStream: &filament.StreamRef{ID: "stream", Generation: 1},
				IngestionTypes:    map[string]filament.IngestionType{"": filament.IngestionCDCMerge},
			}
			if err := store.SaveRun(ctx, filament.RunState{Run: "run-a", Tenant: "tenant", Status: tt.status, EndedAt: tt.ended, Request: request}); err != nil {
				t.Fatal(err)
			}
			runs := &runCounter{}
			bus := inproc.New()
			refusals, err := bus.Subscribe(events.SubjectPattern(events.RunOutcomeRefused), eventbus.SubOpts{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = refusals.Close() }()
			m := New()
			m.ds, m.bus = store, bus
			var publishErr error
			if tt.publishFails {
				publishErr = errors.New("bus unavailable")
				m.bus = failingRefusalBus{Bus: bus, err: publishErr}
			}
			m.mx = telemetry.New(runs)
			if tt.cursor {
				m.cp[ckKey{run: "run-a", resource: "users"}] = checkpoint.NewStreamDelta("users", "0/16B6C50", 8)
			}
			const outcomeSeq = 41
			if err := m.applyWithSeq(ctx, tt.fact, outcomeSeq); !errors.Is(err, publishErr) {
				t.Fatalf("fold returned %v, want %v", err, publishErr)
			}
			state, err := store.LoadRun(ctx, "tenant", "run-a")
			if err != nil {
				t.Fatal(err)
			}
			if state.Status != tt.want {
				t.Fatalf("run = %v %q, want %v", state.Status, state.Error, tt.want)
			}
			if tt.want == filament.RunFailed && !strings.Contains(state.Error, "replication stream retired") {
				t.Fatalf("error %q does not name the retired stream", state.Error)
			}
			var wantRefusalSeq uint64
			if tt.want == filament.RunFailed {
				wantRefusalSeq = outcomeSeq
			}
			if state.RefusedOutcomeSeq != wantRefusalSeq {
				t.Fatalf("refused outcome seq = %d, want %d", state.RefusedOutcomeSeq, wantRefusalSeq)
			}
			if tt.ended != nil && !state.EndedAt.Equal(*tt.ended) {
				t.Fatalf("ended at %v, want the reap's %v kept", state.EndedAt, *tt.ended)
			}
			for _, rs := range state.Resources {
				if rs.Resource == "users" && rs.Status != filament.RunFailed {
					t.Fatalf("resource users = %v, want failed", rs.Status)
				}
			}
			if want := []string{tt.counted}; tt.counted == "" && len(runs.ended) != 0 || tt.counted != "" && !slices.Equal(runs.ended, want) {
				t.Fatalf("runs counted %q, want %q", runs.ended, tt.counted)
			}
			if tt.publishFails {
				// Redelivery after the bus recovers republishes the stored decision.
				m.bus = bus
				if err := m.applyWithSeq(ctx, tt.fact, outcomeSeq); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case msg := <-refusals.C():
				f, err := events.Decode(msg)
				if err != nil {
					t.Fatal(err)
				}
				refusal, _ := f.Data.(events.RunOutcomeRefusedEvent)
				if tt.want != filament.RunFailed || refusal.Outcome != tt.fact.Name || refusal.Error != state.Error {
					t.Fatalf("published refusal %+v for %s ending %v", refusal, tt.fact.Name, tt.want)
				}
			case <-time.After(50 * time.Millisecond):
				if tt.want == filament.RunFailed {
					t.Fatal("the refused outcome was not published")
				}
			}
		})
	}
}

type failingRefusalBus struct {
	eventbus.Bus
	err error
}

func (b failingRefusalBus) Publish(ctx context.Context, subject string, payload any) error {
	if f, ok := payload.(events.Fact); ok && f.Name == events.RunOutcomeRefused.Name() {
		return b.err
	}
	return b.Bus.Publish(ctx, subject, payload)
}

// runCounter records each filament.runs increment as status/error.type.
type runCounter struct{ ended []string }

func (c *runCounter) Counter(d telemetry.Desc) telemetry.Counter {
	if d.Name != "filament.runs" {
		return noInstrument{}
	}
	return runCounterAdd{c: c, status: slices.Index(d.Attributes, "filament.run.status"), errorType: slices.Index(d.Attributes, "error.type")}
}
func (*runCounter) Histogram(telemetry.Desc) telemetry.Histogram { return noInstrument{} }
func (*runCounter) Gauge(telemetry.Desc) telemetry.Gauge         { return noInstrument{} }

type runCounterAdd struct {
	c                 *runCounter
	status, errorType int
}

func (a runCounterAdd) Add(_ context.Context, _ float64, values ...string) {
	a.c.ended = append(a.c.ended, values[a.status]+"/"+values[a.errorType])
}

type noInstrument struct{}

func (noInstrument) Add(context.Context, float64, ...string)     {}
func (noInstrument) Observe(context.Context, float64, ...string) {}
func (noInstrument) Set(context.Context, float64, ...string)     {}

// reapEvidenceStore records the reap evidence the tracker keeps, and the order
// of the writes that matter to it.
type reapEvidenceStore struct {
	*sqlite.Store
	unproven map[filament.RunID]bool
	writes   *[]string
}

func (s reapEvidenceStore) SetRunReapedUnproven(_ context.Context, _ filament.TenantID, run filament.RunID, unproven bool) error {
	s.unproven[run] = unproven
	*s.writes = append(*s.writes, fmt.Sprintf("hold=%v", unproven))
	return nil
}

func (s reapEvidenceStore) SaveResourceCheckpoint(context.Context, filament.TenantID, filament.ResourceCheckpointState) error {
	*s.writes = append(*s.writes, "position")
	return nil
}

func (s reapEvidenceStore) LoadReplicationStream(_ context.Context, id string) (filament.ReplicationStream, error) {
	return filament.ReplicationStream{ID: id, Tenant: "tenant", Status: filament.ReplicationStreamActive}, nil
}

// A reap without proof that the worker stopped holds the run's stream until
// the run's own outcome has folded, its saved position included. A proven
// reap holds nothing, and a reap that reaches a run its worker already ended
// is stale.
func TestReapEvidence(t *testing.T) {
	envelope := events.Envelope{Tenant: "tenant", Run: "run-a"}
	unproven := events.NewFact(events.RunFailed, envelope, events.RunFailedEvent{Error: "reaped", Unproven: true})
	completed := events.NewFact(events.RunCompleted, envelope, events.RunCompletedEvent{})
	for _, tt := range []struct {
		name string
		// cursorBefore is the fact before which a batch cursor folds.
		cursorBefore string
		facts        []events.Fact
		held         bool
		// kept is how many cursors the tracker still holds after the facts.
		kept   int
		status filament.RunStatus
		error  string
		writes []string
		age    time.Duration
	}{
		{name: "unproven reap", facts: []events.Fact{unproven}, held: true, status: filament.RunFailed, error: "reaped"},
		{
			name:         "unproven reap keeps the run's cursor",
			cursorBefore: events.RunFailed.Name(),
			facts:        []events.Fact{unproven},
			held:         true, kept: 1, status: filament.RunFailed, error: "reaped",
		},
		{
			name:         "proven reap",
			cursorBefore: events.RunFailed.Name(),
			facts:        []events.Fact{events.NewFact(events.RunFailed, envelope, events.RunFailedEvent{Error: "reaped"})},
			status:       filament.RunFailed, error: "reaped",
		},
		{
			name:         "the run completes after an unproven reap",
			cursorBefore: events.RunCompleted.Name(),
			facts:        []events.Fact{unproven, completed},
			// A completion keeps the reaper's error text, as before.
			status: filament.RunCompleted, error: "reaped",
			// The position is saved before the hold ends.
			writes: []string{"hold=true", "position", "hold=false"},
		},
		{
			name:         "the run completes with a cursor folded before an unproven reap",
			cursorBefore: events.RunFailed.Name(),
			facts:        []events.Fact{unproven, completed},
			status:       filament.RunCompleted, error: "reaped",
			writes: []string{"hold=true", "position", "hold=false"},
		},
		{
			name:         "the run completes after the retention deadline before the next sweep",
			cursorBefore: events.RunFailed.Name(),
			facts:        []events.Fact{unproven, completed},
			status:       filament.RunCompleted, error: "reaped",
			writes: []string{"hold=true", "hold=false"}, age: heldRetention,
		},
		{
			name: "a reap that reaches a run its worker failed",
			facts: []events.Fact{
				events.NewFact(events.RunFailed, envelope, events.RunFailedEvent{Error: "sink is down"}),
				unproven,
			},
			status: filament.RunFailed, error: "sink is down",
		},
		{
			name:   "an ordinary completion",
			facts:  []events.Fact{events.NewFact(events.RunCompleted, envelope, events.RunCompletedEvent{})},
			status: filament.RunCompleted,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			var writes []string
			store := reapEvidenceStore{Store: sqlite.NewMemory(), unproven: map[filament.RunID]bool{}, writes: &writes}
			request := filament.RunRequest{
				PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
				ReplicationStream: &filament.StreamRef{ID: "stream", Generation: 1},
				IngestionTypes:    map[string]filament.IngestionType{"": filament.IngestionCDCMerge},
			}
			if err := store.SaveRun(ctx, filament.RunState{Run: "run-a", Tenant: "tenant", Status: filament.RunRunning, Request: request}); err != nil {
				t.Fatal(err)
			}
			m := New()
			m.ds = store
			now := time.Now()
			m.now = func() time.Time { return now }
			for _, f := range tt.facts {
				if f.Name == events.RunCompleted.Name() {
					now = now.Add(tt.age)
				}
				if f.Name == tt.cursorBefore {
					m.cp[ckKey{run: "run-a", resource: "users"}] = checkpoint.NewStreamDelta("users", "0/16B6C50", 8)
				}
				if err := m.apply(ctx, f); err != nil {
					t.Fatal(err)
				}
			}
			if store.unproven["run-a"] != tt.held {
				t.Fatalf("held = %v, want %v", store.unproven["run-a"], tt.held)
			}
			if len(m.cp) != tt.kept {
				t.Fatalf("kept %d cursors, want %d", len(m.cp), tt.kept)
			}
			state, err := store.LoadRun(ctx, "tenant", "run-a")
			if err != nil {
				t.Fatal(err)
			}
			if state.Status != tt.status || state.Error != tt.error {
				t.Fatalf("run = %v %q, want %v %q", state.Status, state.Error, tt.status, tt.error)
			}
			if tt.writes != nil && !slices.Equal(writes, tt.writes) {
				t.Fatalf("writes %v, want %v", writes, tt.writes)
			}
		})
	}
}

// The accumulators of a run reaped without proof wait a bounded time for its
// worker, so runs whose workers never report do not accumulate.
func TestHeldAccumulatorsExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		m := New()
		key := ckKey{run: "run-a", resource: "users"}
		m.cp[key] = checkpoint.NewStreamDelta("users", "0/16B6C50", 8)
		m.held[key.run] = time.Now()
		m.Start(ctx)
		synctest.Wait()

		time.Sleep(heldRetention - time.Second)
		synctest.Wait()
		m.mu.Lock()
		_, retained := m.cp[key]
		m.mu.Unlock()
		if !retained {
			t.Fatal("cursor dropped within the retention")
		}

		time.Sleep(time.Second)
		synctest.Wait()
		m.mu.Lock()
		_, retained = m.cp[key]
		_, held := m.held[key.run]
		m.mu.Unlock()
		if retained {
			t.Fatal("cursor kept past the retention")
		}
		if held {
			t.Fatal("run still held past the retention")
		}
	})
}
