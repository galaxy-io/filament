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
	m, _ := mounted(t)
	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	res := events.Envelope{Tenant: "t1", Run: "r1", Resource: "users", At: time.Now()}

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
	leaked := len(m.cp) + len(m.since) + len(m.bm) + len(m.shard) + len(m.every) + len(m.boundary)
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
