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

	// First batch flushes its totals at once. The second lands inside
	// the flush interval, so its totals are still pending when its
	// cursor fold tries to flush them.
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
