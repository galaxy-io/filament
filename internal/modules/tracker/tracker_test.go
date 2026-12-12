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

// fakeMsg delivers a fact by reference with a broker-style stream sequence.
type fakeMsg struct {
	fact events.Fact
	seq  uint64
}

func (m fakeMsg) Subject() string { return "" }
func (m fakeMsg) Payload() any    { return m.fact }
func (m fakeMsg) Seq() uint64     { return m.seq }
func (m fakeMsg) Ack() error      { return nil }
func (m fakeMsg) Nak() error      { return nil }

func mounted(t *testing.T) (*Module, *sqlite.Store) {
	t.Helper()
	m := New()
	ds := sqlite.NewMemory()
	if err := m.Mount(context.Background(), module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	return m, ds
}

func deliver[T any](t *testing.T, m *Module, seq uint64, typ events.EventType[T], env events.Envelope, data T) {
	t.Helper()
	if err := m.onFact(context.Background(), fakeMsg{fact: events.NewFact(typ, env, data), seq: seq}); err != nil {
		t.Fatalf("onFact seq %d: %v", seq, err)
	}
}

func TestTrackerFoldsRunLifecycle(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	started := time.Now()
	env := events.Envelope{Tenant: "t1", Run: "r1", At: started}
	res := events.Envelope{Tenant: "t1", Run: "r1", Resource: "users", At: started}

	deliver(t, m, 1, events.RunStarted, env, events.RunStartedEvent{})
	state, err := ds.LoadRun(ctx, "t1", "r1")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if state.Status != filament.RunRunning {
		t.Fatalf("status after run.started = %v, want running", state.Status)
	}
	if state.StartedAt.IsZero() {
		t.Fatal("run.started did not stamp StartedAt")
	}

	deliver(t, m, 2, events.BatchWritten, res, events.BatchWrittenEvent{Records: 5, Bytes: 100})
	state, _ = ds.LoadRun(ctx, "t1", "r1")
	if state.Records != 5 || state.Bytes != 100 {
		t.Fatalf("run totals = %d/%d, want 5/100", state.Records, state.Bytes)
	}
	if len(state.Resources) != 1 || state.Resources[0].Records != 5 {
		t.Fatalf("resource state = %#v, want users with 5 records", state.Resources)
	}

	deliver(t, m, 3, events.RunCompleted, env, events.RunCompletedEvent{Records: 5, Bytes: 100})
	state, _ = ds.LoadRun(ctx, "t1", "r1")
	if state.Status != filament.RunCompleted {
		t.Fatalf("status after run.completed = %v, want completed", state.Status)
	}
	if state.EndedAt == nil {
		t.Fatal("run.completed did not stamp EndedAt")
	}
}

func TestTrackerDedupsRedeliveredFacts(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	res := events.Envelope{Tenant: "t1", Run: "r1", Resource: "users", At: time.Now()}

	deliver(t, m, 7, events.BatchWritten, res, events.BatchWrittenEvent{Records: 5, Bytes: 100})
	deliver(t, m, 7, events.BatchWritten, res, events.BatchWrittenEvent{Records: 5, Bytes: 100})
	state, err := ds.LoadRun(ctx, "t1", "r1")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if state.Records != 5 {
		t.Fatalf("records after redelivery = %d, want 5 (folded once)", state.Records)
	}
}

// failSaveRunOnce fails the first SaveRun, simulating a transient datastore error
// during a fold.
type failSaveRunOnce struct {
	*sqlite.Store
	failed bool
}

func (s *failSaveRunOnce) SaveRun(ctx context.Context, r filament.RunState) error {
	if !s.failed {
		s.failed = true
		return errors.New("injected save failure")
	}
	return s.Store.SaveRun(ctx, r)
}

func TestTrackerRedeliversFactWhenApplyFails(t *testing.T) {
	m := New()
	ds := &failSaveRunOnce{Store: sqlite.NewMemory()}
	if err := m.Mount(context.Background(), module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	ctx := context.Background()
	res := events.Envelope{Tenant: "t1", Run: "r1", Resource: "users", At: time.Now()}
	batch := events.NewFact(events.BatchWritten, res, events.BatchWrittenEvent{Records: 5, Bytes: 100})

	if err := m.onFact(ctx, fakeMsg{fact: batch, seq: 7}); err == nil {
		t.Fatal("first delivery: want the injected apply error")
	}
	hw, ok, err := ds.DedupHighWater(ctx, "t1", "r1")
	if err != nil {
		t.Fatalf("DedupHighWater after failed apply: %v", err)
	}
	if ok {
		t.Fatalf("high-water mark advanced to %d after a failed apply, want no mark", hw)
	}

	if err := m.onFact(ctx, fakeMsg{fact: batch, seq: 7}); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	state, err := ds.LoadRun(ctx, "t1", "r1")
	if err != nil {
		t.Fatalf("load run after redelivery: %v", err)
	}
	if state.Records != 5 {
		t.Fatalf("records after failed apply and redelivery = %d, want 5 (folded once)", state.Records)
	}
	hw, ok, err = ds.DedupHighWater(ctx, "t1", "r1")
	if err != nil || !ok || hw != 7 {
		t.Fatalf("DedupHighWater after redelivery = (%d, %t, %v), want (7, true, nil)", hw, ok, err)
	}
}

func TestTrackerTerminalStampIsFirstWriteWins(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	// Truncated to the store's stamp precision (unix milliseconds).
	first := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	env := events.Envelope{Tenant: "t1", Run: "r1", At: first}

	deliver(t, m, 1, events.RunCompleted, env, events.RunCompletedEvent{})
	late := env
	late.At = first.Add(time.Minute)
	deliver(t, m, 2, events.RunFailed, late, events.RunFailedEvent{Error: "late straggler"})

	state, err := ds.LoadRun(ctx, "t1", "r1")
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if state.EndedAt == nil || !state.EndedAt.Equal(first) {
		t.Fatalf("EndedAt = %v, want first stamp %v", state.EndedAt, first)
	}
}

func TestTrackerEvictsAccumulatorsOnTerminal(t *testing.T) {
	m, ds := mounted(t)
	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	res := events.Envelope{Tenant: "t1", Run: "r1", Resource: "users", At: time.Now()}
	if err := ds.SaveRun(context.Background(), filament.RunState{Run: "r1", Tenant: "t1", Status: filament.RunRunning}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(context.Background(), "t1", "r1", plan); err != nil {
		t.Fatal(err)
	}

	deliver(t, m, 1, events.BatchWritten, res, events.BatchWrittenEvent{
		Records: 5, Bytes: 100, Checkpoint: checkpoint.NewCoarseAck("users", 0, 5),
	})
	m.mu.Lock()
	seeded := len(m.cp) > 0 && len(m.bm) > 0
	m.mu.Unlock()
	if !seeded {
		t.Fatal("batch fact did not seed accumulator entries")
	}

	deliver(t, m, 2, events.RunCompleted, env, events.RunCompletedEvent{Records: 5, Bytes: 100})
	m.mu.Lock()
	leaked := len(m.cp) + len(m.since) + len(m.bm) + len(m.persisted) + len(m.every) + len(m.boundary)
	m.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("accumulator entries after terminal = %d, want 0", leaked)
	}
}

func TestTrackerDefersCommitGatedCheckpoint(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert}}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(ctx, "t1", run, plan); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	deliver(t, m, 1, events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"42"}, 0),
		CheckpointPolicy: filament.CheckpointAfterCommit,
	})
	deliver(t, m, 2, events.ResourceCompleted, resource, events.ResourceCompletedEvent{Records: 1})
	stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
	if err != nil {
		t.Fatal(err)
	}
	before, _ := checkpoint.ParseKeyset(stored)
	if len(before.Shards[0].Key) != 0 {
		t.Fatalf("checkpoint before commit = %v, want initial plan", before.Shards[0].Key)
	}

	runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
	deliver(t, m, 3, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})
	stored, err = ds.LoadCheckpoint(ctx, "t1", run, "users")
	if err != nil {
		t.Fatal(err)
	}
	after, _ := checkpoint.ParseKeyset(stored)
	if len(after.Shards[0].Key) != 1 || after.Shards[0].Key[0] != "42" {
		t.Fatalf("checkpoint after commit = %v, want [42]", after.Shards[0].Key)
	}
}

// TestTrackerFoldsShardDeltasInSequenceOrder delivers batch facts the way
// parallel writers publish them: completion order, not read order. The
// shard checkpoint must wait for the missing batch instead of jumping past
// it, then replay the buffered delta once the gap fills.
func TestTrackerFoldsShardDeltasInSequenceOrder(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert},
		Options:        filament.RunOptions{CheckpointEvery: 1},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(ctx, "t1", run, plan); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	storedKey := func() []string {
		t.Helper()
		stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
		if err != nil {
			t.Fatal(err)
		}
		ks, ok := checkpoint.ParseKeyset(stored)
		if !ok {
			t.Fatalf("stored checkpoint is not a keyset: %#v", stored.Raw())
		}
		return ks.Shards[0].Key
	}
	written := func(factSeq uint64, key string, batchSeq uint64) {
		t.Helper()
		deliver(t, m, factSeq, events.BatchWritten, resource, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{key}, batchSeq),
			CheckpointPolicy: filament.CheckpointAfterBatch,
		})
	}

	// Batch seq 1 (key 200) finishes first. The checkpoint must not move:
	// batch seq 0 has not landed, so resuming from 200 would skip its rows.
	written(1, "200", 1)
	if got := storedKey(); len(got) != 0 {
		t.Fatalf("checkpoint after out-of-order batch = %v, want empty", got)
	}

	// Batch seq 0 (key 100) lands. The buffered seq 1 replays, so the
	// checkpoint advances straight to 200.
	written(2, "100", 0)
	if got := storedKey(); len(got) != 1 || got[0] != "200" {
		t.Fatalf("checkpoint after gap filled = %v, want [200]", got)
	}

	// A redelivered seq 0 changes nothing, and seq 2 advances normally.
	written(3, "100", 0)
	if got := storedKey(); len(got) != 1 || got[0] != "200" {
		t.Fatalf("checkpoint after redelivered batch = %v, want [200]", got)
	}
	written(4, "300", 2)
	if got := storedKey(); len(got) != 1 || got[0] != "300" {
		t.Fatalf("checkpoint after seq 2 = %v, want [300]", got)
	}
}

// TestTrackerShardCheckpointSurvivesRestart buffers an out-of-order shard
// delta, restarts the tracker, and then delivers the missing predecessor.
// The buffered delta was acked before the restart, so the bus will not
// redeliver it: the fold must recover it from durable state instead of
// stranding the shard checkpoint behind a sequence that never returns.
func TestTrackerShardCheckpointSurvivesRestart(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(ctx, "t1", run, plan); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	written := func(mod *Module, factSeq uint64, key string, batchSeq uint64) {
		t.Helper()
		deliver(t, mod, factSeq, events.BatchWritten, resource, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{key}, batchSeq),
			CheckpointPolicy: filament.CheckpointAfterBatch,
		})
	}

	// Batch seq 1 lands first and is buffered. The tracker restarts before
	// seq 0 arrives, so the buffered delta survives only if it was durable.
	written(m, 1, "200", 1)
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	written(restarted, 2, "100", 0)
	written(restarted, 3, "300", 2)

	stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored)
	if !ok {
		t.Fatalf("stored checkpoint is not a keyset: %#v", stored.Raw())
	}
	if got := ks.Shards[0].Key; len(got) != 1 || got[0] != "300" {
		t.Fatalf("checkpoint after restart = %v, want [300] (buffered seq 1 must survive the restart)", got)
	}
}

// TestTrackerShardCheckpointDrainsAtCompletionAfterRestart covers the
// commit-gated policy, where progress checkpoints are deferred by design
// and a restart can still lose a buffered delta. Resource completion
// proves every batch landed, so the completion flush must drain the
// buffered deltas across the lost sequence instead of persisting a
// checkpoint stranded behind it.
func TestTrackerShardCheckpointDrainsAtCompletionAfterRestart(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(ctx, "t1", run, plan); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	written := func(mod *Module, factSeq uint64, key string, batchSeq uint64) {
		t.Helper()
		deliver(t, mod, factSeq, events.BatchWritten, resource, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{key}, batchSeq),
			CheckpointPolicy: filament.CheckpointAfterCommit,
		})
	}

	written(m, 1, "200", 1)
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	written(restarted, 2, "100", 0)
	written(restarted, 3, "300", 2)
	deliver(t, restarted, 4, events.ResourceCompleted, resource, events.ResourceCompletedEvent{Records: 3})
	runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
	deliver(t, restarted, 5, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 3})

	stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored)
	if !ok {
		t.Fatalf("stored checkpoint is not a keyset: %#v", stored.Raw())
	}
	if got := ks.Shards[0].Key; len(got) != 1 || got[0] != "300" {
		t.Fatalf("checkpoint after completion = %v, want [300] (completion must drain across the lost seq 1)", got)
	}
}

// flakyCheckpointStore fails the first SaveCheckpoint call after arming,
// standing in for a transient store error during a shard fold.
type flakyCheckpointStore struct {
	filament.DataStore
	failNext bool
}

func (s *flakyCheckpointStore) SaveCheckpoint(ctx context.Context, tenant filament.TenantID, run filament.RunID, cp filament.Checkpoint) error {
	if s.failNext {
		s.failNext = false
		return errors.New("store unavailable")
	}
	return s.DataStore.SaveCheckpoint(ctx, tenant, run, cp)
}

// TestTrackerShardSaveFailureNaksAndRetries pins the ack contract: a
// shard fold whose checkpoint save fails naks the fact, and the
// redelivery retries the cursor save (totals stay deduped) instead of
// acking past an undurable fold.
func TestTrackerShardSaveFailureNaksAndRetries(t *testing.T) {
	ds := sqlite.NewMemory()
	store := &flakyCheckpointStore{DataStore: ds}
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: store}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	run := filament.RunID("r1")
	request := filament.RunRequest{
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(ctx, "t1", run, plan); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	fact := events.NewFact(events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"100"}, 0),
		CheckpointPolicy: filament.CheckpointAfterBatch,
	})

	store.failNext = true
	if err := m.onFact(ctx, fakeMsg{fact: fact, seq: 1}); err == nil {
		t.Fatal("onFact with failing checkpoint save = nil, want nak error")
	}
	if err := m.onFact(ctx, fakeMsg{fact: fact, seq: 1}); err != nil {
		t.Fatalf("redelivered onFact: %v", err)
	}

	stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored)
	if !ok {
		t.Fatalf("stored checkpoint is not a keyset: %#v", stored.Raw())
	}
	if got := ks.Shards[0].Key; len(got) != 1 || got[0] != "100" {
		t.Fatalf("checkpoint after retry = %v, want [100]", got)
	}
}

// flakyLoadStore fails LoadCheckpoint while armed, standing in for a
// transient store error while a fold recovers its layout.
type flakyLoadStore struct {
	filament.DataStore
	failLoad bool
}

func (s *flakyLoadStore) LoadCheckpoint(ctx context.Context, tenant filament.TenantID, run filament.RunID, resource string) (filament.Checkpoint, error) {
	if s.failLoad {
		return nil, errors.New("store unavailable")
	}
	return s.DataStore.LoadCheckpoint(ctx, tenant, run, resource)
}

// TestTrackerShardLoadFailureNaksAndRetries pins the load contract: a
// transient checkpoint load failure must nak the fact and leave the
// layout uncached, so the redelivery folds the delta instead of acking
// past it and stranding the shard for the rest of the run.
func TestTrackerShardLoadFailureNaksAndRetries(t *testing.T) {
	ds := sqlite.NewMemory()
	store := &flakyLoadStore{DataStore: ds}
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: store}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	run := filament.RunID("r1")
	request := filament.RunRequest{
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(ctx, "t1", run, plan); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	fact := events.NewFact(events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"100"}, 0),
		CheckpointPolicy: filament.CheckpointAfterBatch,
	})

	store.failLoad = true
	if err := m.onFact(ctx, fakeMsg{fact: fact, seq: 1}); err == nil {
		t.Fatal("onFact with failing checkpoint load = nil, want nak error")
	}
	store.failLoad = false
	if err := m.onFact(ctx, fakeMsg{fact: fact, seq: 1}); err != nil {
		t.Fatalf("redelivered onFact: %v", err)
	}

	stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored)
	if !ok {
		t.Fatalf("stored checkpoint is not a keyset: %#v", stored.Raw())
	}
	if got := ks.Shards[0].Key; len(got) != 1 || got[0] != "100" {
		t.Fatalf("checkpoint after retry = %v, want [100]", got)
	}
}

// TestTrackerCoarseRedeliveryDoesNotDoubleCount delivers a coarse ack,
// redelivers it through the duplicate path, and checks the ack is counted
// once: counting it twice would flip the shard Done before its last
// chunk lands and resume past rows that were never written.
func TestTrackerCoarseRedeliveryDoesNotDoubleCount(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(ctx, "t1", run, plan); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	done := func() bool {
		t.Helper()
		stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
		if err != nil {
			t.Fatal(err)
		}
		ks, ok := checkpoint.ParseKeyset(stored)
		if !ok {
			t.Fatalf("stored checkpoint is not a keyset: %#v", stored.Raw())
		}
		return ks.Shards[0].Done
	}
	ack := events.NewFact(events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 2, Checkpoint: checkpoint.NewCoarseAck("users", 0, 2),
		CheckpointPolicy: filament.CheckpointAfterBatch,
	})
	if err := m.onFact(ctx, fakeMsg{fact: ack, seq: 1}); err != nil {
		t.Fatalf("ack onFact: %v", err)
	}
	// The redelivery takes the duplicate path; it must not count the ack again.
	if err := m.onFact(ctx, fakeMsg{fact: ack, seq: 1}); err != nil {
		t.Fatalf("redelivered ack onFact: %v", err)
	}
	deliver(t, m, 2, events.BatchWritten, resource, events.BatchWrittenEvent{
		Checkpoint:       checkpoint.NewCoarseDone("users", 0, 3),
		CheckpointPolicy: filament.CheckpointAfterBatch,
	})
	if done() {
		t.Fatal("shard Done after want=3 with 2 acked rows, want not done (redelivered ack counted twice)")
	}
	deliver(t, m, 3, events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewCoarseAck("users", 0, 1),
		CheckpointPolicy: filament.CheckpointAfterBatch,
	})
	if !done() {
		t.Fatal("shard not Done after the third acked row, want done")
	}
}

// TestTrackerCommitGatedShardSurvivesRestartAllAcked covers the
// commit-gated restart gap: every shard fact is acked, then the tracker
// restarts before completion. Tentative progress must survive the
// restart without becoming the resume cursor before commit, so
// completion promotes the final key instead of the initial layout.
func TestTrackerCommitGatedShardSurvivesRestartAllAcked(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(ctx, "t1", run, plan); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	written := func(mod *Module, factSeq uint64, key string, batchSeq uint64) {
		t.Helper()
		deliver(t, mod, factSeq, events.BatchWritten, resource, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{key}, batchSeq),
			CheckpointPolicy: filament.CheckpointAfterCommit,
		})
	}

	written(m, 1, "100", 0)
	written(m, 2, "200", 1)
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	deliver(t, restarted, 3, events.ResourceCompleted, resource, events.ResourceCompletedEvent{Records: 2})
	runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
	deliver(t, restarted, 4, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 2})

	stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored)
	if !ok {
		t.Fatalf("stored checkpoint is not a keyset: %#v", stored.Raw())
	}
	if got := ks.Shards[0].Key; len(got) != 1 || got[0] != "200" {
		t.Fatalf("checkpoint after restart and completion = %v, want [200] (acked tentative progress must survive the restart)", got)
	}
}

// TestTrackerIncrementalShardSurvivesRestartAllAcked is the incremental
// form of the commit-gated restart gap. Incremental shard folds acked
// before a tracker restart must survive it as tentative run progress:
// the pipeline checkpoint stays at its durable key until completion,
// then promotes to the folded key instead of losing the acked progress
// and re-reading the whole increment on the next run.
func TestTrackerIncrementalShardSurvivesRestartAllAcked(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Mode: checkpoint.ModeIncremental, Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []checkpoint.KeysetShard{{Key: []string{"50"}}},
	}.ToCheckpoint("users")
	key, ok := request.ResourceCheckpointKey("users")
	if !ok {
		t.Fatal("resource checkpoint key unavailable")
	}
	if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: run, Checkpoint: plan}); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	written := func(mod *Module, factSeq uint64, k string, batchSeq uint64) {
		t.Helper()
		deliver(t, mod, factSeq, events.BatchWritten, resource, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{k}, batchSeq),
			CheckpointPolicy: filament.CheckpointAfterCommit,
		})
	}
	pipelineKey := func() []string {
		t.Helper()
		stored, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
		if err != nil {
			t.Fatal(err)
		}
		ks, ok := checkpoint.ParseKeyset(stored.Checkpoint)
		if !ok {
			t.Fatalf("pipeline checkpoint is not a keyset: %#v", stored.Checkpoint.Raw())
		}
		return ks.Shards[0].Key
	}

	written(m, 1, "100", 0)
	written(m, 2, "200", 1)
	if got := pipelineKey(); len(got) != 1 || got[0] != "50" {
		t.Fatalf("pipeline checkpoint before commit = %v, want [50] (tentative progress must not promote early)", got)
	}

	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	deliver(t, restarted, 3, events.ResourceCompleted, resource, events.ResourceCompletedEvent{Records: 2})
	runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
	deliver(t, restarted, 4, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 2})

	if got := pipelineKey(); len(got) != 1 || got[0] != "200" {
		t.Fatalf("pipeline checkpoint after restart and completion = %v, want [200] (acked incremental progress must survive the restart)", got)
	}
}

// TestTrackerRunCompletedRecoversTentativeWithoutResourceCompleted
// covers the lost-fact form of the restart gap: resource completion is
// best effort, so a tracker restart can leave the run completion fact
// as the only completion signal. The run flush must recover the saved
// tentative checkpoint from the store and promote it, not only flush
// what the restarted tracker still holds in memory.
func TestTrackerRunCompletedRecoversTentativeWithoutResourceCompleted(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(ctx, "t1", run, plan); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	written := func(mod *Module, factSeq uint64, k string, batchSeq uint64) {
		t.Helper()
		deliver(t, mod, factSeq, events.BatchWritten, resource, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{k}, batchSeq),
			CheckpointPolicy: filament.CheckpointAfterCommit,
		})
	}

	written(m, 1, "100", 0)
	written(m, 2, "200", 1)
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	// No ResourceCompleted fact: it was lost with the restart.
	runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
	deliver(t, restarted, 3, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 2})

	stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored)
	if !ok {
		t.Fatalf("stored checkpoint is not a keyset: %#v", stored.Raw())
	}
	if got := ks.Shards[0].Key; len(got) != 1 || got[0] != "200" {
		t.Fatalf("checkpoint after run completion = %v, want [200] (run completion must recover the tentative checkpoint)", got)
	}
}

// TestTrackerPausedCommittedRecoversIncrementalTentative covers the
// committed-pause form: a pause whose sink commit succeeded promotes
// recovered tentative progress after a tracker restart. The commit
// proves every emitted batch landed, so buffered deltas drain across a
// lost sequence exactly as at run completion.
func TestTrackerPausedCommittedRecoversIncrementalTentative(t *testing.T) {
	setup := func(t *testing.T) (*Module, *sqlite.Store, filament.ResourceCheckpointKey, events.Envelope) {
		t.Helper()
		m, ds := mounted(t)
		ctx := context.Background()
		run := filament.RunID("r1")
		request := filament.RunRequest{
			PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
			IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
		}
		if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
			t.Fatal(err)
		}
		plan := checkpoint.KeysetCheckpoint{
			Mode: checkpoint.ModeIncremental, Cols: []string{"id"}, Types: []string{"bigint"},
			Shards: []checkpoint.KeysetShard{{Key: []string{"50"}}},
		}.ToCheckpoint("users")
		key, ok := request.ResourceCheckpointKey("users")
		if !ok {
			t.Fatal("resource checkpoint key unavailable")
		}
		if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: run, Checkpoint: plan}); err != nil {
			t.Fatal(err)
		}
		resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
		return m, ds, key, resource
	}
	written := func(t *testing.T, mod *Module, resource events.Envelope, factSeq uint64, k string, batchSeq uint64) {
		t.Helper()
		deliver(t, mod, factSeq, events.BatchWritten, resource, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{k}, batchSeq),
			CheckpointPolicy: filament.CheckpointAfterCommit,
		})
	}
	pipelineKey := func(t *testing.T, ds *sqlite.Store, key filament.ResourceCheckpointKey) []string {
		t.Helper()
		stored, err := ds.LoadResourceCheckpoint(context.Background(), "t1", key)
		if err != nil {
			t.Fatal(err)
		}
		ks, ok := checkpoint.ParseKeyset(stored.Checkpoint)
		if !ok {
			t.Fatalf("pipeline checkpoint is not a keyset: %#v", stored.Checkpoint.Raw())
		}
		return ks.Shards[0].Key
	}
	restart := func(t *testing.T, ds *sqlite.Store) *Module {
		t.Helper()
		restarted := New()
		if err := restarted.Mount(context.Background(), module.Deps{DataStore: ds}); err != nil {
			t.Fatalf("remount: %v", err)
		}
		return restarted
	}

	t.Run("contiguous progress promotes", func(t *testing.T) {
		m, ds, key, resource := setup(t)
		written(t, m, resource, 1, "100", 0)
		written(t, m, resource, 2, "200", 1)
		restarted := restart(t, ds)
		runEnv := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
		deliver(t, restarted, 3, events.RunPaused, runEnv, events.RunPausedEvent{Committed: true})
		if got := pipelineKey(t, ds, key); len(got) != 1 || got[0] != "200" {
			t.Fatalf("pipeline checkpoint after committed pause = %v, want [200]", got)
		}
	})

	t.Run("gap drains at committed pause", func(t *testing.T) {
		m, ds, key, resource := setup(t)
		// Only seq 1 folds; the seq 0 fact was lost. A committed pause
		// proves the sink commit succeeded with every writer finished,
		// so the missing sequence belongs to a landed batch and the
		// buffered delta drains across it, as at completion.
		written(t, m, resource, 1, "200", 1)
		restarted := restart(t, ds)
		runEnv := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
		deliver(t, restarted, 2, events.RunPaused, runEnv, events.RunPausedEvent{Committed: true})
		if got := pipelineKey(t, ds, key); len(got) != 1 || got[0] != "200" {
			t.Fatalf("pipeline checkpoint after committed pause = %v, want [200] (a committed pause drains across the lost sequence)", got)
		}
	})

	t.Run("completion drains the gap", func(t *testing.T) {
		m, ds, key, resource := setup(t)
		written(t, m, resource, 1, "200", 1)
		restarted := restart(t, ds)
		runEnv := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
		deliver(t, restarted, 2, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})
		if got := pipelineKey(t, ds, key); len(got) != 1 || got[0] != "200" {
			t.Fatalf("pipeline checkpoint after completion = %v, want [200] (completion proves the missing batch landed)", got)
		}
	})
}

// flakySaveRunStore fails SaveRun while armed, standing in for a
// transient store error during a totals flush.
type flakySaveRunStore struct {
	filament.DataStore
	failSaveRun bool
}

func (s *flakySaveRunStore) SaveRun(ctx context.Context, state filament.RunState) error {
	if s.failSaveRun {
		return errors.New("store unavailable")
	}
	return s.DataStore.SaveRun(ctx, state)
}

// TestTrackerRetryFlushesTotalsBeforeCursor pins the fold ordering on
// the retry path: totals reach the store before the cursor that covers
// them, so a redelivery whose totals flush still fails must not make
// the cursor durable first.
func TestTrackerRetryFlushesTotalsBeforeCursor(t *testing.T) {
	ds := sqlite.NewMemory()
	store := &flakySaveRunStore{DataStore: ds}
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: store}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	run := filament.RunID("r1")
	request := filament.RunRequest{
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(ctx, "t1", run, plan); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	storedKey := func() []string {
		t.Helper()
		stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
		if err != nil {
			t.Fatal(err)
		}
		ks, ok := checkpoint.ParseKeyset(stored)
		if !ok {
			t.Fatalf("stored checkpoint is not a keyset: %#v", stored.Raw())
		}
		return ks.Shards[0].Key
	}

	// A fixed clock keeps the second batch inside the totals flush
	// interval however long the test takes, so its totals are still
	// pending when its cursor fold tries to flush them.
	m.now = func() time.Time { return time.Unix(1700000000, 0) }
	deliver(t, m, 1, events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"100"}, 0),
		CheckpointPolicy: filament.CheckpointAfterBatch,
	})
	second := events.NewFact(events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"200"}, 1),
		CheckpointPolicy: filament.CheckpointAfterBatch,
	})
	store.failSaveRun = true
	if err := m.onFact(ctx, fakeMsg{fact: second, seq: 2}); err == nil {
		t.Fatal("onFact with failing totals flush = nil, want nak error")
	}
	// The redelivery retries the cursor save, but the totals flush
	// still fails: the cursor must not become durable first.
	if err := m.onFact(ctx, fakeMsg{fact: second, seq: 2}); err == nil {
		t.Fatal("redelivered onFact with failing totals flush = nil, want nak error")
	}
	if got := storedKey(); len(got) != 1 || got[0] != "100" {
		t.Fatalf("checkpoint while totals flush fails = %v, want [100]", got)
	}
	store.failSaveRun = false
	if err := m.onFact(ctx, fakeMsg{fact: second, seq: 2}); err != nil {
		t.Fatalf("redelivered onFact after store recovers: %v", err)
	}
	if got := storedKey(); len(got) != 1 || got[0] != "200" {
		t.Fatalf("checkpoint after retry = %v, want [200]", got)
	}
	state, err := ds.LoadRun(ctx, "t1", run)
	if err != nil {
		t.Fatal(err)
	}
	if state.Records != 2 {
		t.Fatalf("run records after retry = %d, want 2", state.Records)
	}
}

// TestTrackerRetryCursorRestoresBoundaryAfterRestart pins the retry
// path's checkpoint policy: a commit-gated batch whose checkpoint save
// failed is redelivered to a restarted tracker, which must restore the
// after-commit boundary from the fact before saving. Without it the
// folded key lands as the resume cursor before the sink commits, and
// an abort followed by a resume skips those rows.
func TestTrackerRetryCursorRestoresBoundaryAfterRestart(t *testing.T) {
	ds := sqlite.NewMemory()
	store := &flakyCheckpointStore{DataStore: ds}
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: store}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	run := filament.RunID("r1")
	request := filament.RunRequest{
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}},
	}.ToCheckpoint("users")
	if err := ds.SaveCheckpoint(ctx, "t1", run, plan); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	fact := events.NewFact(events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"42"}, 0),
		CheckpointPolicy: filament.CheckpointAfterCommit,
	})

	store.failNext = true
	if err := m.onFact(ctx, fakeMsg{fact: fact, seq: 1}); err == nil {
		t.Fatal("onFact with failing checkpoint save = nil, want nak error")
	}
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: store}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	if err := restarted.onFact(ctx, fakeMsg{fact: fact, seq: 1}); err != nil {
		t.Fatalf("redelivered onFact: %v", err)
	}

	stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored)
	if !ok {
		t.Fatalf("stored checkpoint is not a keyset: %#v", stored.Raw())
	}
	if got := ks.Shards[0].Key; len(got) != 0 {
		t.Fatalf("stored resume key after retry = %v, want empty (tentative progress must not become the resume cursor before commit)", got)
	}
	if got := ks.Shards[0].Pending[0]; len(got) != 1 || got[0] != "42" {
		t.Fatalf("stored pending = %v, want [42] at sequence 0", ks.Shards[0].Pending)
	}
}

// TestTrackerStreamSaveFailureRetriesOnRedelivery pins the stream
// fold's retry contract: when the cadence save fails, the redelivery
// retries the outstanding save instead of counting the batch toward
// cadence again and acking past an undurable cursor.
func TestTrackerStreamSaveFailureRetriesOnRedelivery(t *testing.T) {
	ds := sqlite.NewMemory()
	store := &flakyCheckpointStore{DataStore: ds}
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: store}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	run := filament.RunID("r1")
	request := filament.RunRequest{
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullUpsert},
		Options:        filament.RunOptions{CheckpointEvery: 2},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	deliver(t, m, 1, events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewStreamDelta("users", "0/100", 1),
		CheckpointPolicy: filament.CheckpointAfterBatch,
	})
	second := events.NewFact(events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewStreamDelta("users", "0/200", 2),
		CheckpointPolicy: filament.CheckpointAfterBatch,
	})
	store.failNext = true
	if err := m.onFact(ctx, fakeMsg{fact: second, seq: 2}); err == nil {
		t.Fatal("onFact with failing checkpoint save = nil, want nak error")
	}
	if err := m.onFact(ctx, fakeMsg{fact: second, seq: 2}); err != nil {
		t.Fatalf("redelivered onFact: %v", err)
	}

	stored, err := ds.LoadCheckpoint(ctx, "t1", run, "users")
	if err != nil {
		t.Fatal(err)
	}
	lsn, _, ok := checkpoint.ParseStream(stored)
	if !ok || lsn != "0/200" {
		t.Fatalf("stored stream cursor = %q (ok=%v), want 0/200 (redelivery must retry the outstanding save)", lsn, ok)
	}
}

// TestTrackerRunCompletedConvertsCachedBackfillWithoutResourceCompleted
// covers a lost resource-completion fact with the tracker still up:
// the cached backfill checkpoint must convert to the initial
// incremental watermark at run completion, exactly as the recovered
// path converts it after a restart.
func TestTrackerRunCompletedConvertsCachedBackfillWithoutResourceCompleted(t *testing.T) {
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
	m.cp[ckKey{run: "run-a", resource: "users"}] = backfill
	// No flushResource: the resource-completion fact was lost.
	if err := m.flushRunFor(ctx, "tenant", "run-a", true, checkpointReason("completed"), true, nil, nil); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadResourceCheckpoint(ctx, "tenant", key)
	if err != nil {
		t.Fatal(err)
	}
	plan, ok := checkpoint.ParseKeyset(stored.Checkpoint)
	if !ok || plan.Mode != checkpoint.ModeIncremental {
		t.Fatalf("checkpoint was not converted at run completion: %#v", stored.Checkpoint.Raw())
	}
	if got := plan.Shards[0].Key; len(got) != 2 || got[0] != "2026-08-04T00:00:00Z" || got[1] != "9" {
		t.Fatalf("promoted watermark = %v, want [2026-08-04T00:00:00Z 9]", got)
	}
}

// TestTrackerBackfillTentativeSurvivesRestart covers the converted
// backfill's tentative save: resource completion converts the layout
// to the incremental watermark, and the tentative form must keep that
// watermark recoverable across a restart instead of projecting it
// onto the old backfill layout.
func TestTrackerBackfillTentativeSurvivesRestart(t *testing.T) {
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
	if err := m.flushResource(ctx, "tenant", "run-a", "users"); err != nil {
		t.Fatal(err)
	}

	restarted := New()
	restarted.ds = store
	if err := restarted.flushRunFor(ctx, "tenant", "run-a", true, checkpointReason("completed"), true, nil, nil); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadResourceCheckpoint(ctx, "tenant", key)
	if err != nil {
		t.Fatal(err)
	}
	plan, ok := checkpoint.ParseKeyset(stored.Checkpoint)
	if !ok || plan.Mode != checkpoint.ModeIncremental {
		t.Fatalf("checkpoint was not promoted after restart: %#v", stored.Checkpoint.Raw())
	}
	if got := plan.Shards[0].Key; len(got) != 2 || got[0] != "2026-08-04T00:00:00Z" || got[1] != "9" {
		t.Fatalf("promoted watermark after restart = %v, want [2026-08-04T00:00:00Z 9]", got)
	}
}

// TestTrackerPausedCommittedSkipsFailedResource covers the committed
// pause after an isolated resource failure: the failed resource's
// writes were aborted, so its buffered deltas must not drain and its
// commit-gated progress must not promote. The healthy resource still
// promotes and drains.
func TestTrackerPausedCommittedSkipsFailedResource(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		Resources:      []string{"users", "orders"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert, "orders": filament.IngestionIncrementalUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	seed := func(resource string) filament.ResourceCheckpointKey {
		t.Helper()
		plan := checkpoint.KeysetCheckpoint{
			Mode: checkpoint.ModeIncremental, Cols: []string{"id"}, Types: []string{"bigint"},
			Shards: []checkpoint.KeysetShard{{Key: []string{"50"}}},
		}.ToCheckpoint(resource)
		key, ok := request.ResourceCheckpointKey(resource)
		if !ok {
			t.Fatal("resource checkpoint key unavailable")
		}
		if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: run, Checkpoint: plan}); err != nil {
			t.Fatal(err)
		}
		return key
	}
	usersKey := seed("users")
	ordersKey := seed("orders")
	users := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	orders := events.Envelope{Tenant: "t1", Run: run, Resource: "orders", At: time.Now()}
	written := func(mod *Module, env events.Envelope, factSeq uint64, k string, batchSeq uint64) {
		t.Helper()
		deliver(t, mod, factSeq, events.BatchWritten, env, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta(env.Resource, 0, []string{k}, batchSeq),
			CheckpointPolicy: filament.CheckpointAfterCommit,
		})
	}
	// users: seq 0 never lands, seq 1 buffers, then the resource fails
	// and its writes are discarded. orders: both batches land.
	written(m, users, 1, "200", 1)
	written(m, orders, 2, "100", 0)
	written(m, orders, 3, "200", 1)
	deliver(t, m, 4, events.ResourceFailed, users, events.ResourceFailedEvent{Error: "write failed", Discarded: true})

	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
	deliver(t, restarted, 5, events.RunPaused, runEnv, events.RunPausedEvent{Committed: true})

	pipelineKey := func(key filament.ResourceCheckpointKey) []string {
		t.Helper()
		stored, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
		if err != nil {
			t.Fatal(err)
		}
		ks, ok := checkpoint.ParseKeyset(stored.Checkpoint)
		if !ok {
			t.Fatalf("pipeline checkpoint is not a keyset: %#v", stored.Checkpoint.Raw())
		}
		return ks.Shards[0].Key
	}
	if got := pipelineKey(usersKey); len(got) != 1 || got[0] != "50" {
		t.Fatalf("failed resource checkpoint after committed pause = %v, want [50] (aborted writes must not promote or drain)", got)
	}
	if got := pipelineKey(ordersKey); len(got) != 1 || got[0] != "200" {
		t.Fatalf("healthy resource checkpoint after committed pause = %v, want [200]", got)
	}
}

// TestTrackerIncrementalTentativeWithStalePipelineSeq covers a
// pipeline checkpoint that still carries the previous run's batch
// sequence: batch sequences restart each run, so folds and tentative
// saves must freeze against the promoted key at sequence zero, not
// reject the new run's first batches as already folded.
func TestTrackerIncrementalTentativeWithStalePipelineSeq(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	stale := checkpoint.KeysetCheckpoint{
		Mode: checkpoint.ModeIncremental, Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []checkpoint.KeysetShard{{Key: []string{"50"}, Seq: 2}},
	}.ToCheckpoint("users")
	key, ok := request.ResourceCheckpointKey("users")
	if !ok {
		t.Fatal("resource checkpoint key unavailable")
	}
	if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: run, Checkpoint: stale}); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	deliver(t, m, 1, events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"100"}, 0),
		CheckpointPolicy: filament.CheckpointAfterCommit,
	})
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
	deliver(t, restarted, 2, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})

	stored, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored.Checkpoint)
	if !ok {
		t.Fatalf("pipeline checkpoint is not a keyset: %#v", stored.Checkpoint.Raw())
	}
	if got := ks.Shards[0].Key; len(got) != 1 || got[0] != "100" {
		t.Fatalf("pipeline checkpoint = %v, want [100] (the new run's first batch must fold against sequence zero)", got)
	}
}

// TestTrackerPausedCommittedUsesEventFailedList covers the lost-fact
// form of the failed-resource pause: the resource-failed fact never
// reached the tracker, so the pause event's failed list is the only
// signal keeping the aborted resource's deltas from draining.
func TestTrackerPausedCommittedUsesEventFailedList(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Mode: checkpoint.ModeIncremental, Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []checkpoint.KeysetShard{{Key: []string{"50"}}},
	}.ToCheckpoint("users")
	key, ok := request.ResourceCheckpointKey("users")
	if !ok {
		t.Fatal("resource checkpoint key unavailable")
	}
	if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: run, Checkpoint: plan}); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	deliver(t, m, 1, events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"200"}, 1),
		CheckpointPolicy: filament.CheckpointAfterCommit,
	})
	// No ResourceFailed fact: it was lost. The pause event names the
	// failed resource instead.
	runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
	deliver(t, m, 2, events.RunPaused, runEnv, events.RunPausedEvent{Committed: true, FailedResources: []string{"users"}})

	stored, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored.Checkpoint)
	if !ok {
		t.Fatalf("pipeline checkpoint is not a keyset: %#v", stored.Checkpoint.Raw())
	}
	if got := ks.Shards[0].Key; len(got) != 1 || got[0] != "50" {
		t.Fatalf("failed resource checkpoint after committed pause = %v, want [50] (the pause event's failed list must exclude the drain)", got)
	}
}

// TestTrackerResumedFailedResourcePromotes covers the pause-resume
// cycle: a resource marked failed at a committed pause retries after
// the resume, and its successful retry must promote at run completion
// instead of staying excluded by its historical failure.
func TestTrackerResumedFailedResourcePromotes(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	run := filament.RunID("r1")
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	plan := checkpoint.KeysetCheckpoint{
		Mode: checkpoint.ModeIncremental, Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []checkpoint.KeysetShard{{Key: []string{"50"}}},
	}.ToCheckpoint("users")
	key, ok := request.ResourceCheckpointKey("users")
	if !ok {
		t.Fatal("resource checkpoint key unavailable")
	}
	if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: run, Checkpoint: plan}); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
	runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
	// First attempt: seq 0 never lands, seq 1 buffers, resource fails,
	// committed pause holds the checkpoint at 50.
	deliver(t, m, 1, events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"200"}, 1),
		CheckpointPolicy: filament.CheckpointAfterCommit,
	})
	deliver(t, m, 2, events.ResourceFailed, resource, events.ResourceFailedEvent{Error: "write failed", Discarded: true})
	deliver(t, m, 3, events.RunPaused, runEnv, events.RunPausedEvent{Committed: true, FailedResources: []string{"users"}})
	// Resume: the retry starts, both batches land this time, and the
	// run completes with no failed resources.
	deliver(t, m, 4, events.ResourceStarted, resource, events.ResourceStartedEvent{})
	deliver(t, m, 5, events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"100"}, 0),
		CheckpointPolicy: filament.CheckpointAfterCommit,
	})
	deliver(t, m, 6, events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"200"}, 1),
		CheckpointPolicy: filament.CheckpointAfterCommit,
	})
	deliver(t, m, 7, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 2})

	stored, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored.Checkpoint)
	if !ok {
		t.Fatalf("pipeline checkpoint is not a keyset: %#v", stored.Checkpoint.Raw())
	}
	if got := ks.Shards[0].Key; len(got) != 1 || got[0] != "200" {
		t.Fatalf("pipeline checkpoint after resumed retry = %v, want [200] (a successful retry must clear the historical failure)", got)
	}
}

// TestTrackerStaleTerminalDoesNotMoveRouteBackward covers a
// redelivered terminal fact from an older run arriving after a newer
// run promoted the same route: the stale promotion must not replace
// the newer checkpoint.
func TestTrackerStaleTerminalDoesNotMoveRouteBackward(t *testing.T) {
	m, ds := mounted(t)
	ctx := context.Background()
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	key, ok := request.ResourceCheckpointKey("users")
	if !ok {
		t.Fatal("resource checkpoint key unavailable")
	}
	plan := checkpoint.KeysetCheckpoint{
		Mode: checkpoint.ModeIncremental, Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []checkpoint.KeysetShard{{Key: []string{"50"}}},
	}.ToCheckpoint("users")
	if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: "r0", Checkpoint: plan}); err != nil {
		t.Fatal(err)
	}
	// SaveRun stamps its own creation time, so this test cannot
	// order the runs by a supplied CreatedAt. The runs execute in
	// delivery order here, and the tied-stamp case below covers
	// the ordering the stamps cannot prove.
	runOnce := func(run filament.RunID, factSeq uint64, k string) {
		t.Helper()
		if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
			t.Fatal(err)
		}
		resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
		deliver(t, m, factSeq, events.BatchWritten, resource, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{k}, 0),
			CheckpointPolicy: filament.CheckpointAfterCommit,
		})
		runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
		deliver(t, m, factSeq+1, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})
	}
	runOnce("r1", 1, "100")
	runOnce("r2", 3, "200")

	// Run r1's terminal fact redelivers late, after r2 promoted.
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	runEnv := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	deliver(t, restarted, 2, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})

	stored, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored.Checkpoint)
	if !ok {
		t.Fatalf("pipeline checkpoint is not a keyset: %#v", stored.Checkpoint.Raw())
	}
	if got := ks.Shards[0].Key; len(got) != 1 || got[0] != "200" {
		t.Fatalf("pipeline checkpoint after stale terminal = %v, want [200] (a stale run must not move the route backward)", got)
	}
}

// TestTrackerStaleTerminalWithTiedRunTimes covers runs created
// inside one storage tick: creation, request and start stamps tie,
// and only the end stamps order the runs. The later-ending run
// still promotes, and the earlier run's redelivered terminal still
// cannot move the route backward.
func TestTrackerStaleTerminalWithTiedRunTimes(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ended1 := base.Add(time.Minute)
	ended2 := base.Add(2 * time.Minute)
	ds := &runStampsStore{Store: sqlite.NewMemory(), stamps: map[filament.RunID]filament.RunState{
		"r1": {StartedAt: base, RequestedAt: base, CreatedAt: base, UpdatedAt: base, EndedAt: &ended1},
		"r2": {StartedAt: base, RequestedAt: base, CreatedAt: base, UpdatedAt: base, EndedAt: &ended2},
	}}
	before, stored := runStaleTerminalScenario(t, ds, []string{"bigint"}, map[filament.RunID]string{"r1": "100", "r2": "200"}, []filament.RunID{"r1", "r2"})
	ks, ok := checkpoint.ParseKeyset(before)
	if !ok || len(ks.Shards[0].Key) != 1 || ks.Shards[0].Key[0] != "200" {
		t.Fatalf("pipeline checkpoint after newer run = %#v, want key [200]", before.Raw())
	}
	ks, ok = checkpoint.ParseKeyset(stored)
	if !ok || len(ks.Shards[0].Key) != 1 || ks.Shards[0].Key[0] != "200" {
		t.Fatalf("pipeline checkpoint after stale terminal with tied run times = %#v, want key [200] (a stale run must not move the route backward)", stored.Raw())
	}
}

// runStampsStore overrides lifecycle stamps per run, the way
// millisecond storage ties one stamp while a later stamp still
// orders the runs.
type runStampsStore struct {
	*sqlite.Store
	stamps map[filament.RunID]filament.RunState
}

func (s runStampsStore) LoadRun(ctx context.Context, tenant filament.TenantID, run filament.RunID) (filament.RunState, error) {
	state, err := s.Store.LoadRun(ctx, tenant, run)
	if err != nil {
		return state, err
	}
	return s.applyStamps(state), nil
}

func (s runStampsStore) applyStamps(state filament.RunState) filament.RunState {
	if override, ok := s.stamps[state.Run]; ok {
		state.CreatedAt = override.CreatedAt
		state.ScheduledAt = override.ScheduledAt
		state.RequestedAt = override.RequestedAt
		state.StartedAt = override.StartedAt
		state.EndedAt = override.EndedAt
		state.UpdatedAt = override.UpdatedAt
	}
	return state
}

// PromoteResourceCheckpoint keeps the stamp overrides visible to
// the promotion decision, which now reads run records through the
// transaction reader instead of the store.
func (s runStampsStore) PromoteResourceCheckpoint(ctx context.Context, tenant filament.TenantID, key filament.ResourceCheckpointKey, run filament.RunID, decide filament.CheckpointPromotionDecider) (bool, error) {
	return s.Store.PromoteResourceCheckpoint(ctx, tenant, key, run, func(stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
		return decide(stored, stampRunReader{store: s, runs: runs})
	})
}

type stampRunReader struct {
	store runStampsStore
	runs  filament.PromotionRunReader
}

func (r stampRunReader) LoadRun(ctx context.Context, tenant filament.TenantID, id filament.RunID) (filament.RunState, error) {
	state, err := r.runs.LoadRun(ctx, tenant, id)
	if err != nil {
		return state, err
	}
	return r.store.applyStamps(state), nil
}

func (r stampRunReader) ListRuns(ctx context.Context, f filament.RunFilter) ([]filament.RunState, int, error) {
	return r.runs.ListRuns(ctx, f)
}

func runStaleTerminalScenario(t *testing.T, ds *runStampsStore, types []string, keys map[filament.RunID]string, order []filament.RunID) (filament.Checkpoint, filament.Checkpoint) {
	t.Helper()
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	key, ok := request.ResourceCheckpointKey("users")
	if !ok {
		t.Fatal("resource checkpoint key unavailable")
	}
	plan := checkpoint.KeysetCheckpoint{
		Mode: checkpoint.ModeIncremental, Cols: []string{"id"}, Types: types,
		Shards: []checkpoint.KeysetShard{{Key: []string{keys[order[0]]}}},
	}.ToCheckpoint("users")
	if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: "r0", Checkpoint: plan}); err != nil {
		t.Fatal(err)
	}
	seq := uint64(1)
	for _, run := range order {
		if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
			t.Fatal(err)
		}
		resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
		deliver(t, m, seq, events.BatchWritten, resource, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{keys[run]}, 0),
			CheckpointPolicy: filament.CheckpointAfterCommit,
		})
		runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
		deliver(t, m, seq+1, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})
		seq += 2
	}
	before, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
	if err != nil {
		t.Fatal(err)
	}
	// The first run's terminal fact redelivers late, after the later
	// runs promoted.
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	runEnv := events.Envelope{Tenant: "t1", Run: order[0], At: time.Now()}
	deliver(t, restarted, 2, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})
	stored, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
	if err != nil {
		t.Fatal(err)
	}
	return before.Checkpoint, stored.Checkpoint
}

// TestTrackerStaleTerminalWithTiedStartTimes covers runs whose start
// stamps tie at storage precision while their request stamps still
// order them: the stale run's redelivered terminal must not replace
// a newer string cursor, whose keys cannot be ordered by progress.
func TestTrackerStaleTerminalWithTiedStartTimes(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ds := &runStampsStore{Store: sqlite.NewMemory(), stamps: map[filament.RunID]filament.RunState{
		"r1": {StartedAt: base, RequestedAt: base, CreatedAt: base, UpdatedAt: base},
		"r2": {StartedAt: base, RequestedAt: base.Add(time.Second), CreatedAt: base, UpdatedAt: base},
	}}
	_, stored := runStaleTerminalScenario(t, ds, []string{"text"}, map[filament.RunID]string{"r1": "cursor-b", "r2": "cursor-c"}, []filament.RunID{"r1", "r2"})
	ks, ok := checkpoint.ParseKeyset(stored)
	if !ok || len(ks.Shards[0].Key) != 1 || ks.Shards[0].Key[0] != "cursor-c" {
		t.Fatalf("pipeline checkpoint after stale terminal with tied start times = %#v, want key [cursor-c]", stored.Raw())
	}
}

// TestTrackerResyncWithTiedStartTimesPromotesLowerCheckpoint covers
// the mirror case: a resync run whose start stamp ties with the
// stored run's but whose request stamp is later orders newer, so
// its intentionally lower checkpoint still promotes.
func TestTrackerResyncWithTiedStartTimesPromotesLowerCheckpoint(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ds := &runStampsStore{Store: sqlite.NewMemory(), stamps: map[filament.RunID]filament.RunState{
		"r1": {StartedAt: base, RequestedAt: base, CreatedAt: base, UpdatedAt: base},
		"r2": {StartedAt: base, RequestedAt: base.Add(time.Second), CreatedAt: base, UpdatedAt: base},
		"r3": {StartedAt: base, RequestedAt: base.Add(2 * time.Second), CreatedAt: base, UpdatedAt: base},
	}}
	_, stored := runStaleTerminalScenario(t, ds, []string{"bigint"}, map[filament.RunID]string{"r1": "100", "r2": "200", "r3": "150"}, []filament.RunID{"r1", "r2", "r3"})
	ks, ok := checkpoint.ParseKeyset(stored)
	if !ok || len(ks.Shards[0].Key) != 1 || ks.Shards[0].Key[0] != "150" {
		t.Fatalf("pipeline checkpoint after resync with tied start times = %#v, want key [150] (the resync reset must promote, and the stale terminal after it must not move the route)", stored.Raw())
	}
}

// TestTrackerFullTieKeepsStoredStringCursor covers the limiting
// case where every stamp ties and the string keys cannot be ordered
// by progress: the stored checkpoint stays rather than risk a stale
// terminal moving the route backward.
func TestTrackerFullTieKeepsStoredStringCursor(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ended := base.Add(time.Minute)
	tied := filament.RunState{StartedAt: base, RequestedAt: base, CreatedAt: base, UpdatedAt: base, EndedAt: &ended}
	ds := &runStampsStore{Store: sqlite.NewMemory(), stamps: map[filament.RunID]filament.RunState{"r1": tied, "r2": tied}}
	before, stored := runStaleTerminalScenario(t, ds, []string{"text"}, map[filament.RunID]string{"r1": "cursor-b", "r2": "cursor-c"}, []filament.RunID{"r1", "r2"})
	ks, ok := checkpoint.ParseKeyset(before)
	if !ok || len(ks.Shards[0].Key) != 1 || ks.Shards[0].Key[0] != "cursor-b" {
		t.Fatalf("pipeline checkpoint after the newer run on a full tie = %#v, want key [cursor-b] (unorderable progress on a full tie keeps the stored checkpoint)", before.Raw())
	}
	ks, ok = checkpoint.ParseKeyset(stored)
	if !ok || len(ks.Shards[0].Key) != 1 || ks.Shards[0].Key[0] != "cursor-b" {
		t.Fatalf("pipeline checkpoint with every stamp tied = %#v, want key [cursor-b] (unorderable progress on a full tie keeps the stored checkpoint)", stored.Raw())
	}
}

// TestTrackerFullTieKeepsStoredGreaterProgress covers the numeric
// case of the full tie: greater progress alone cannot prove the
// incoming run is newer, because the same shape is a pre-resync
// terminal redelivering after a reset. The stored checkpoint stays
// and the next run re-reads the overlap.
func TestTrackerFullTieKeepsStoredGreaterProgress(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ended := base.Add(time.Minute)
	tied := filament.RunState{StartedAt: base, RequestedAt: base, CreatedAt: base, UpdatedAt: base, EndedAt: &ended}
	ds := &runStampsStore{Store: sqlite.NewMemory(), stamps: map[filament.RunID]filament.RunState{"r1": tied, "r2": tied}}
	before, stored := runStaleTerminalScenario(t, ds, []string{"bigint"}, map[filament.RunID]string{"r1": "150", "r2": "200"}, []filament.RunID{"r1", "r2"})
	ks, ok := checkpoint.ParseKeyset(before)
	if !ok || len(ks.Shards[0].Key) != 1 || ks.Shards[0].Key[0] != "150" {
		t.Fatalf("pipeline checkpoint after the greater-progress run on a full tie = %#v, want key [150] (greater progress on a full tie keeps the stored checkpoint)", before.Raw())
	}
	ks, ok = checkpoint.ParseKeyset(stored)
	if !ok || len(ks.Shards[0].Key) != 1 || ks.Shards[0].Key[0] != "150" {
		t.Fatalf("pipeline checkpoint with every stamp tied = %#v, want key [150] (greater progress on a full tie keeps the stored checkpoint)", stored.Raw())
	}
}

// TestTrackerResyncResetFullTieRejectsPreResetTerminal covers the
// resync shape of the full tie: run r1 promotes 200, a resync run
// resets the route checkpoint and promotes 150, then r1's terminal
// redelivers with every stamp tied. Saving r1's greater progress
// would resurrect pre-reset progress and skip rows the reset run
// had not reached, so the stored checkpoint stays at 150.
func TestTrackerResyncResetFullTieRejectsPreResetTerminal(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ended := base.Add(time.Minute)
	tied := filament.RunState{StartedAt: base, RequestedAt: base, CreatedAt: base, UpdatedAt: base, EndedAt: &ended}
	ds := &runStampsStore{Store: sqlite.NewMemory(), stamps: map[filament.RunID]filament.RunState{"r1": tied, "r2": tied}}
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	key, ok := request.ResourceCheckpointKey("users")
	if !ok {
		t.Fatal("resource checkpoint key unavailable")
	}
	plan := checkpoint.KeysetCheckpoint{
		Mode: checkpoint.ModeIncremental, Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []checkpoint.KeysetShard{{Key: []string{"50"}}},
	}.ToCheckpoint("users")
	if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: "r0", Checkpoint: plan}); err != nil {
		t.Fatal(err)
	}
	runOnce := func(run filament.RunID, factSeq uint64, k string) {
		t.Helper()
		if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
			t.Fatal(err)
		}
		resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
		deliver(t, m, factSeq, events.BatchWritten, resource, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{k}, 0),
			CheckpointPolicy: filament.CheckpointAfterCommit,
		})
		runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
		deliver(t, m, factSeq+1, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})
	}
	storedKey := func() string {
		t.Helper()
		stored, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
		if err != nil {
			t.Fatal(err)
		}
		ks, ok := checkpoint.ParseKeyset(stored.Checkpoint)
		if !ok || len(ks.Shards[0].Key) != 1 {
			t.Fatalf("pipeline checkpoint is not a single-key keyset: %#v", stored.Checkpoint.Raw())
		}
		return ks.Shards[0].Key[0]
	}

	runOnce("r1", 1, "200")
	if got := storedKey(); got != "200" {
		t.Fatalf("pipeline checkpoint after r1 = %v, want [200]", got)
	}

	// The resync run forgets the route progress before reading, the
	// way the runner resets a resynced resource. The extractor then
	// seeds the run checkpoint with the shard plan, which is the
	// fold base the resync run's deltas apply onto.
	if err := ds.DeleteResourceCheckpoint(ctx, "t1", key); err != nil {
		t.Fatal(err)
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: "r2", Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	if err := ds.SaveCheckpoint(ctx, "t1", "r2", plan); err != nil {
		t.Fatal(err)
	}
	runOnce("r2", 3, "150")
	if got := storedKey(); got != "150" {
		t.Fatalf("pipeline checkpoint after resync run = %v, want [150]", got)
	}

	// Run r1's terminal fact redelivers late, after the resync run
	// promoted, with every comparable stamp tied.
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	runEnv := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	deliver(t, restarted, 2, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})

	if got := storedKey(); got != "150" {
		t.Fatalf("pipeline checkpoint after pre-reset terminal redelivery = %v, want [150] (a pre-reset terminal must not resurrect progress past the reset)", got)
	}
}

// TestTrackerResyncResetWindowRejectsPreResetTerminal covers the
// window between a resync reset and the resync run's planning: run
// r1 promotes 200, the resync run r2 saves its reset marker, then
// r1's terminal redelivers before r2 plans or promotes. The marker
// stands under r2, so run order rejects r1's promotion and the
// discarded progress stays discarded; r2 then promotes its own
// lower progress normally.
func TestTrackerResyncResetWindowRejectsPreResetTerminal(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ended := base.Add(time.Minute)
	r1Stamps := filament.RunState{StartedAt: base, RequestedAt: base, CreatedAt: base, UpdatedAt: base, EndedAt: &ended}
	r2Stamps := filament.RunState{StartedAt: base.Add(time.Hour), RequestedAt: base.Add(time.Hour), CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(time.Hour)}
	ds := &runStampsStore{Store: sqlite.NewMemory(), stamps: map[filament.RunID]filament.RunState{"r1": r1Stamps, "r2": r2Stamps}}
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	key, ok := request.ResourceCheckpointKey("users")
	if !ok {
		t.Fatal("resource checkpoint key unavailable")
	}
	plan := checkpoint.KeysetCheckpoint{
		Mode: checkpoint.ModeIncremental, Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []checkpoint.KeysetShard{{Key: []string{"50"}}},
	}.ToCheckpoint("users")
	if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: "r0", Checkpoint: plan}); err != nil {
		t.Fatal(err)
	}
	runOnce := func(mod *Module, run filament.RunID, factSeq uint64, k string) {
		t.Helper()
		if err := ds.SaveRun(ctx, filament.RunState{Run: run, Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
			t.Fatal(err)
		}
		resource := events.Envelope{Tenant: "t1", Run: run, Resource: "users", At: time.Now()}
		deliver(t, mod, factSeq, events.BatchWritten, resource, events.BatchWrittenEvent{
			Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{k}, 0),
			CheckpointPolicy: filament.CheckpointAfterCommit,
		})
		runEnv := events.Envelope{Tenant: "t1", Run: run, At: time.Now()}
		deliver(t, mod, factSeq+1, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})
	}

	runOnce(m, "r1", 1, "200")

	// The resync run resets the route before planning, the way the
	// runner does: a reset marker under the resync run.
	if err := ds.SaveRun(ctx, filament.RunState{Run: "r2", Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: "r2", Checkpoint: checkpoint.NewResetCheckpoint("users")}); err != nil {
		t.Fatal(err)
	}

	// Run r1's terminal fact redelivers inside the reset window,
	// before r2 has planned or promoted anything.
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	runEnv := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	deliver(t, restarted, 2, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})

	stored, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Run != "r2" || !checkpoint.IsResetCheckpoint(stored.Checkpoint) {
		t.Fatalf("route checkpoint after reset-window redelivery = run %s raw %v, want the r2 reset marker (a pre-reset terminal must not resurrect discarded progress)", stored.Run, stored.Checkpoint.Raw())
	}

	// The resync run plans from the beginning and promotes its own
	// progress over the marker.
	if err := ds.SaveCheckpoint(ctx, "t1", "r2", plan); err != nil {
		t.Fatal(err)
	}
	runOnce(restarted, "r2", 3, "150")
	stored, err = ds.LoadResourceCheckpoint(ctx, "t1", key)
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := checkpoint.ParseKeyset(stored.Checkpoint)
	if !ok || len(ks.Shards) != 1 || len(ks.Shards[0].Key) != 1 || ks.Shards[0].Key[0] != "150" {
		t.Fatalf("route checkpoint after resync promotion = %v, want key [150]", stored.Checkpoint.Raw())
	}
}

// resetRaceStore attempts a competing checkpoint write while a
// promotion transaction is mid-decision: the write starts after
// the decision returns and before the promotion saves, the
// concurrent interleaving of the reset window. On the sqlite
// store the write blocks on the promotion transaction's
// connection, which the wrapper records.
type resetRaceStore struct {
	*runStampsStore
	key     filament.ResourceCheckpointKey
	armed   bool
	fired   bool
	blocked bool
	done    chan error
	write   func(ctx context.Context) error
}

func (s *resetRaceStore) PromoteResourceCheckpoint(ctx context.Context, tenant filament.TenantID, key filament.ResourceCheckpointKey, run filament.RunID, decide filament.CheckpointPromotionDecider) (bool, error) {
	return s.runStampsStore.PromoteResourceCheckpoint(ctx, tenant, key, run, func(stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
		save, ok, err := decide(stored, runs)
		if err == nil && ok && s.armed && !s.fired {
			s.fired = true
			attempted := make(chan struct{})
			s.done = make(chan error, 1)
			go func() {
				close(attempted)
				s.done <- s.write(ctx)
			}()
			<-attempted
			select {
			case writeErr := <-s.done:
				s.done <- writeErr
			case <-time.After(100 * time.Millisecond):
				s.blocked = true
			}
		}
		return save, ok, err
	})
}

// TestTrackerConcurrentResetMarkerSurvivesStalePromotion covers the
// concurrent form of the reset window: run r1's redelivered
// terminal reads the pre-reset checkpoint, the resync run r2 saves
// its reset marker, and only then does r1 write. The marker must
// survive: a promotion decided from a checkpoint that no longer
// stands must not overwrite the reset.
func TestTrackerConcurrentResetMarkerSurvivesStalePromotion(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ended := base.Add(time.Minute)
	r1Stamps := filament.RunState{StartedAt: base, RequestedAt: base, CreatedAt: base, UpdatedAt: base, EndedAt: &ended}
	r2Stamps := filament.RunState{StartedAt: base.Add(time.Hour), RequestedAt: base.Add(time.Hour), CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(time.Hour)}
	ds := &resetRaceStore{runStampsStore: &runStampsStore{Store: sqlite.NewMemory(), stamps: map[filament.RunID]filament.RunState{"r1": r1Stamps, "r2": r2Stamps}}}
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	key, ok := request.ResourceCheckpointKey("users")
	if !ok {
		t.Fatal("resource checkpoint key unavailable")
	}
	ds.key = key
	ds.write = func(ctx context.Context) error {
		return ds.Store.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: "r2", Checkpoint: checkpoint.NewResetCheckpoint(key.Resource)})
	}
	plan := checkpoint.KeysetCheckpoint{
		Mode: checkpoint.ModeIncremental, Cols: []string{"id"}, Types: []string{"bigint"},
		Shards: []checkpoint.KeysetShard{{Key: []string{"50"}}},
	}.ToCheckpoint("users")
	if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: "r0", Checkpoint: plan}); err != nil {
		t.Fatal(err)
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: "r1", Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: "r1", Resource: "users", At: time.Now()}
	deliver(t, m, 1, events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewShardDelta("users", 0, []string{"200"}, 0),
		CheckpointPolicy: filament.CheckpointAfterCommit,
	})
	runEnv := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	deliver(t, m, 2, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})

	// The resync run exists but has not reset yet. Arm the race:
	// the marker lands between the redelivered terminal's
	// promotion check and its write.
	if err := ds.SaveRun(ctx, filament.RunState{Run: "r2", Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	ds.armed = true
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	deliver(t, restarted, 2, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})
	if !ds.fired {
		t.Fatal("reset race never fired: the promotion made no decision to race")
	}
	if !ds.blocked {
		t.Fatal("reset marker write completed during the promotion: the decision and write are not atomic")
	}
	if err := <-ds.done; err != nil {
		t.Fatalf("reset marker write: %v", err)
	}

	stored, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Run != "r2" || !checkpoint.IsResetCheckpoint(stored.Checkpoint) {
		t.Fatalf("route checkpoint after concurrent reset = run %s raw %v, want the r2 reset marker (a promotion decided before the reset must not overwrite it)", stored.Run, stored.Checkpoint.Raw())
	}
}

// TestTrackerConcurrentStreamResetSurvivesStalePromotion covers
// the stream form of the reset window: the bootstrap run's
// terminal redelivers after a tracker restart while the resync
// run resets the member. The reset write blocks on the
// promotion transaction, then deletes the promoted checkpoint,
// so the resync run plans from a pending member instead of the
// pre-reset progress.
func TestTrackerConcurrentStreamResetSurvivesStalePromotion(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ds := &resetRaceStore{runStampsStore: &runStampsStore{Store: sqlite.NewMemory(), stamps: map[filament.RunID]filament.RunState{}}}
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		Resources:         []string{"users"},
		IngestionTypes:    map[string]filament.IngestionType{"users": filament.IngestionCDCMerge},
		ReplicationStream: &filament.StreamRef{ID: "stream-1"},
	}
	key, ok := request.ResourceCheckpointKey("users")
	if !ok || key.ReplicationStreamID != "stream-1" {
		t.Fatal("stream resource checkpoint key unavailable")
	}
	resyncRequest := request
	resyncRequest.Resync = []string{"users"}
	ds.write = func(ctx context.Context) error {
		return ds.Store.DeleteResourceCheckpoint(ctx, "t1", key)
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: "r1", Tenant: "t1", Status: filament.RunRunning, Request: request, StartedAt: base, RequestedAt: base, CreatedAt: base}); err != nil {
		t.Fatal(err)
	}
	resource := events.Envelope{Tenant: "t1", Run: "r1", Resource: "users", At: time.Now()}
	deliver(t, m, 1, events.BatchWritten, resource, events.BatchWrittenEvent{
		Records: 1, Checkpoint: checkpoint.NewStreamDelta("users", "0/200", 7),
		CheckpointPolicy: filament.CheckpointAfterCommit,
	})
	runEnv := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	deliver(t, m, 2, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})
	if _, err := ds.LoadResourceCheckpoint(ctx, "t1", key); err != nil {
		t.Fatalf("stream checkpoint after bootstrap completion: %v", err)
	}

	// The resync run exists but has not reset yet. Arm the race:
	// the reset lands between the redelivered terminal's
	// promotion decision and its write.
	if err := ds.SaveRun(ctx, filament.RunState{Run: "r2", Tenant: "t1", Status: filament.RunRunning, Request: resyncRequest, StartedAt: base.Add(time.Hour), RequestedAt: base.Add(time.Hour), CreatedAt: base.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	ds.armed = true
	restarted := New()
	if err := restarted.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("remount: %v", err)
	}
	deliver(t, restarted, 2, events.RunCompleted, runEnv, events.RunCompletedEvent{Records: 1})
	if !ds.fired {
		t.Fatal("stream reset race never fired: the promotion made no decision to race")
	}
	if !ds.blocked {
		t.Fatal("stream reset completed during the promotion: the decision and write are not atomic")
	}
	if err := <-ds.done; err != nil {
		t.Fatalf("stream reset write: %v", err)
	}
	if _, err := ds.LoadResourceCheckpoint(ctx, "t1", key); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("stream checkpoint after concurrent reset err = %v, want absent (the reset must discard the pre-reset promotion)", err)
	}
}

// TestPromotionDecisionStreamResetWindow covers the stream side of
// the reset window: a stream reset hides the route checkpoint, so
// an absent checkpoint with a newer resync run on record rejects a
// pre-reset promotion, while the resync run's own promotion and a
// first bootstrap with no resync on record still save.
func TestPromotionDecisionStreamResetWindow(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ds := sqlite.NewMemory()
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		Resources:         []string{"users"},
		IngestionTypes:    map[string]filament.IngestionType{"users": filament.IngestionCDCMerge},
		ReplicationStream: &filament.StreamRef{ID: "stream-1"},
	}
	key, ok := request.ResourceCheckpointKey("users")
	if !ok || key.ReplicationStreamID != "stream-1" {
		t.Fatal("stream resource checkpoint key unavailable")
	}
	stale := filament.RunState{Run: "r1", Tenant: "t1", Request: request, StartedAt: base, RequestedAt: base, CreatedAt: base}
	cp := checkpoint.NewStreamDelta("users", "0/200", 7)

	if _, save, err := m.promotionDecision(ctx, "t1", "r1", key, cp, stale, nil, ds); err != nil || !save {
		t.Fatalf("first bootstrap promotion = save %v, err %v, want save", save, err)
	}

	resyncRequest := request
	resyncRequest.Resync = []string{"users"}
	if err := ds.SaveRun(ctx, filament.RunState{Run: "r2", Tenant: "t1", Status: filament.RunRunning, Request: resyncRequest, StartedAt: base.Add(time.Hour), RequestedAt: base.Add(time.Hour), CreatedAt: base.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, save, err := m.promotionDecision(ctx, "t1", "r1", key, cp, stale, nil, ds); err != nil || save {
		t.Fatalf("pre-reset promotion in the reset window = save %v, err %v, want no save", save, err)
	}

	resync := filament.RunState{Run: "r2", Tenant: "t1", Request: resyncRequest, StartedAt: base.Add(time.Hour), RequestedAt: base.Add(time.Hour), CreatedAt: base.Add(time.Hour)}
	if _, save, err := m.promotionDecision(ctx, "t1", "r2", key, cp, resync, nil, ds); err != nil || !save {
		t.Fatalf("resync run promotion = save %v, err %v, want save", save, err)
	}
}

// TestPromotionDecisionFullTieStreamProgress covers the stream side
// of the full tie: a higher sequence from an unordered run does
// not save, while the identical position does.
func TestPromotionDecisionFullTieStreamProgress(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ended := base.Add(time.Minute)
	tied := filament.RunState{StartedAt: base, RequestedAt: base, CreatedAt: base, UpdatedAt: base, EndedAt: &ended}
	ds := &runStampsStore{Store: sqlite.NewMemory(), stamps: map[filament.RunID]filament.RunState{"r1": tied, "r2": tied}}
	m := New()
	ctx := context.Background()
	if err := m.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
		t.Fatalf("mount: %v", err)
	}
	request := filament.RunRequest{
		PipelineID: "pipe", PipelineVersionID: "version-3", CheckpointRoute: "route/source/sink",
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionCDCMerge},
	}
	key, ok := request.ResourceCheckpointKey("users")
	if !ok {
		t.Fatal("resource checkpoint key unavailable")
	}
	if err := ds.SaveRun(ctx, filament.RunState{Run: "r2", Tenant: "t1", Status: filament.RunRunning, Request: request}); err != nil {
		t.Fatal(err)
	}
	stored := checkpoint.NewStreamDelta("users", "0/100", 5)
	if err := ds.SaveResourceCheckpoint(ctx, "t1", filament.ResourceCheckpointState{Key: key, Run: "r2", Checkpoint: stored}); err != nil {
		t.Fatal(err)
	}
	state := tied
	state.Run = "r1"
	state.Tenant = "t1"
	state.Request = request
	storedState, err := ds.LoadResourceCheckpoint(ctx, "t1", key)
	if err != nil {
		t.Fatal(err)
	}

	if _, save, err := m.promotionDecision(ctx, "t1", "r1", key, checkpoint.NewStreamDelta("users", "0/200", 7), state, &storedState, ds); err != nil || save {
		t.Fatalf("promotionDecision with greater stream progress on a full tie = save %v, err %v, want no save", save, err)
	}
	if _, save, err := m.promotionDecision(ctx, "t1", "r1", key, checkpoint.NewStreamDelta("users", "0/300", 5), state, &storedState, ds); err != nil || save {
		t.Fatalf("promotionDecision with tied stream sequence at another position = save %v, err %v, want no save", save, err)
	}
	if _, save, err := m.promotionDecision(ctx, "t1", "r1", key, checkpoint.NewStreamDelta("users", "0/100", 5), state, &storedState, ds); err != nil || !save {
		t.Fatalf("promotionDecision with equal stream progress on a full tie = save %v, err %v, want save", save, err)
	}
}

// TestTrackerBackfillWatermarkWithoutPipelineCheckpoint covers a
// run-scoped backfill finishing before any pipeline checkpoint
// exists: the converted watermark must survive a tracker restart.
func TestTrackerBackfillWatermarkWithoutPipelineCheckpoint(t *testing.T) {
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
	// Run-scoped only: no pipeline checkpoint exists yet.
	if err := store.SaveCheckpoint(ctx, "tenant", "run-a", backfill); err != nil {
		t.Fatal(err)
	}
	m := New()
	m.ds = store
	m.boundary[ckKey{run: "run-a", resource: "users"}] = filament.CheckpointAfterCommit
	if err := m.flushResource(ctx, "tenant", "run-a", "users"); err != nil {
		t.Fatal(err)
	}

	restarted := New()
	restarted.ds = store
	if err := restarted.flushRunFor(ctx, "tenant", "run-a", true, checkpointReason("completed"), true, nil, nil); err != nil {
		t.Fatal(err)
	}
	key, _ := request.ResourceCheckpointKey("users")
	stored, err := store.LoadResourceCheckpoint(ctx, "tenant", key)
	if err != nil {
		t.Fatal(err)
	}
	plan, ok := checkpoint.ParseKeyset(stored.Checkpoint)
	if !ok || plan.Mode != checkpoint.ModeIncremental {
		t.Fatalf("checkpoint was not promoted after restart: %#v", stored.Checkpoint.Raw())
	}
	if got := plan.Shards[0].Key; len(got) != 2 || got[0] != "2026-08-04T00:00:00Z" || got[1] != "9" {
		t.Fatalf("promoted watermark after restart = %v, want [2026-08-04T00:00:00Z 9]", got)
	}
}
