// Package tracker folds bus facts into DataStore run/resource/checkpoint state.
package tracker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/telemetry"
)

// Module consumes every ingestion fact and persists the derived run state.
type Module struct {
	ds  filament.DataStore
	bus eventbus.Bus
	log filament.Logger
	mx  *telemetry.Set

	// Resumable-checkpoint accumulators, keyed by (run, resource). A single durable
	// consumer folds facts serially, but the maps are mutex-guarded in case the host
	// delivers concurrently. cp holds the live merged cursor; since counts written
	// batches toward the per-run persist cadence.
	modes map[runKey]runInfo
	mu    sync.Mutex
	cp    map[ckKey]filament.Checkpoint
	since map[ckKey]int
	every map[filament.RunID]int // cached per-run CheckpointEvery cadence
	bm    map[ckKey]*bmAccount   // bitmap per-shard ack/want counters
	// persisted is the last cursor state known durable per resource. A
	// shard fold whose state differs from it still owes a save, so a
	// redelivered fact retries the save instead of acking past it.
	persisted map[ckKey]filament.Checkpoint
	// boundary records whether the sink acknowledgement is durable enough to
	// persist each resource's accumulated cursor.
	boundary map[ckKey]filament.CheckpointPolicy
	// folds holds each bounded run's dedup mark and unsaved batch totals.
	folds map[runKey]*runFold
	now   func() time.Time // the clock, replaced in tests
}

// bmAccount counts written rows per bitmap shard against the shard's expected total. A
// shard is marked Done (in the checkpoint) only once acked reaches want — order-independent
// of when the want marker vs the acks arrive, so it is safe under parallel writers.
type bmAccount struct {
	acked   map[int]int
	want    map[int]int
	wantSet map[int]bool
	// seen holds the stream sequences already counted, so a redelivered
	// ack is not added twice. Entries live as long as the account: one
	// per coarse batch of the run, evicted with it at the terminal fact.
	seen map[uint64]bool
}

func newBmAccount() *bmAccount {
	return &bmAccount{acked: map[int]int{}, want: map[int]int{}, wantSet: map[int]bool{}, seen: map[uint64]bool{}}
}

type ckKey struct {
	run      filament.RunID
	resource string
}

type checkpointReason string

const (
	checkpointReasonProgress          checkpointReason = "progress"
	checkpointReasonResourceCompleted checkpointReason = "resource_completed"
)

// New returns an unmounted tracker. Providers are injected by Mount.
func New() *Module {
	return &Module{
		cp: map[ckKey]filament.Checkpoint{}, since: map[ckKey]int{}, every: map[filament.RunID]int{},
		bm: map[ckKey]*bmAccount{}, persisted: map[ckKey]filament.Checkpoint{},
		boundary: map[ckKey]filament.CheckpointPolicy{},
	}
}

// compile-time check that we satisfy the Module contract.
var _ module.Module = (*Module)(nil)

// Name identifies this module.
func (m *Module) Name() string { return "tracker" }

// Subscriptions declares one durable consumer over the whole versioned namespace, so the
// tracker sees every fact and survives restarts (resuming where it left off).
func (m *Module) Subscriptions() []host.Subscription {
	return []host.Subscription{
		// MaxInFlight 1 serializes folding across replicas: the fold is
		// read-modify-write, so concurrent or out-of-order delivery loses
		// updates (a stale save can clobber a folded terminal).
		{Pattern: events.AllPattern(), Durable: "tracker", Replay: true, MaxInFlight: 1, Handler: m.onFact},
	}
}

// Mount captures the providers this module uses. Cheap, no I/O.
func (m *Module) Mount(ctx context.Context, d module.Deps) error {
	m.ds = d.DataStore
	m.bus = d.Bus
	if d.Log != nil {
		m.log = d.Log.With(filament.Field{Key: "component", Value: "tracker"})
	}
	m.mx = d.Metrics
	m.mx.Started(ctx, telemetry.Tracker)
	return nil
}

// onFact folds a fact into persisted state. Returning nil acks the message;
// returning an error naks it for redelivery.
//
// Dedup keys on the bus stream sequence (msg.Seq), not the event's embedded Seq:
// the stream sequence is broker-assigned and unique per message, so facts from
// different producers for the same run (e.g. the orchestrator's run.requested and
// the engine's run.started) never collide, and a redelivered message keeps its
// sequence so the fold stays idempotent.
func (m *Module) onFact(ctx context.Context, msg eventbus.Message) error {
	f, err := events.Decode(msg)
	if err != nil {
		if m.log != nil {
			m.log.Trace("foreign event ignored",
				filament.Field{Key: "event.name", Value: "tracker.fact.ignored"},
				filament.Field{Key: "stream_sequence", Value: msg.Seq()},
				filament.Field{Key: "reason", Value: "decode_failed"})
		}
		return nil // not a Fact: a foreign publisher on our pattern — skip
	}
	if m.log != nil {
		m.log.Trace("fact received",
			filament.Field{Key: "event.name", Value: "tracker.fact.received"},
			filament.Field{Key: "fact_name", Value: f.Name},
			filament.Field{Key: "tenant_id", Value: string(f.Tenant)},
			filament.Field{Key: "run_id", Value: string(f.Run)},
			filament.Field{Key: "resource_name", Value: f.Resource},
			filament.Field{Key: "stream_sequence", Value: msg.Seq()})
	}
	// Records read and rejected change no run state: they are counted and acked.
	if m.observeRecords(ctx, f) {
		return nil
	}
	// Facts apply would ignore (notification reports, per-batch observability)
	// change neither run state nor the dedup mark, so they cost no store call.
	if !folds(f.Data) {
		return nil
	}
	// Continuous lifecycle and progress are owned by runtime persistence.
	mode, err := m.executionMode(ctx, f.Tenant, f.Run)
	if err != nil {
		return err
	}
	if mode == filament.ExecutionContinuous {
		return nil
	}
	// Batch totals fold in memory and reach the store in bulk (batches.go).
	if d, ok := f.Data.(events.BatchWrittenEvent); ok {
		hw, err := m.highWater(ctx, f.Tenant, f.Run)
		if err != nil {
			return err
		}
		if hw > 0 && msg.Seq() <= hw {
			m.logDuplicate(f, msg.Seq())
			// Totals are deduped, but a cursor save from the first
			// delivery may still be owed after a failed persist.
			return m.retryCursor(ctx, f.Envelope, msg.Seq(), d)
		}
		return m.foldBatch(ctx, f.Envelope, msg.Seq(), d)
	}
	// Every other fold sees the run's batch totals saved first.
	if err := m.flushTotals(ctx, f.Tenant, f.Run); err != nil {
		return err
	}
	// Terminal folds promote checkpoints and are idempotent. Apply them before
	// advancing the dedup high-water mark so a failed promotion can be retried.
	if status, terminal := terminalFactStatus(f.Data); terminal {
		if err := m.applyWithSeq(ctx, f, msg.Seq()); err != nil {
			return err
		}
		seen, err := m.advance(ctx, f.Tenant, f.Run, msg.Seq())
		if err != nil {
			return err
		}
		if m.log != nil {
			if seen {
				m.log.Debug("duplicate terminal fact reapplied",
					filament.Field{Key: "event.name", Value: "tracker.fact.duplicate"},
					filament.Field{Key: "fact_name", Value: f.Name},
					filament.Field{Key: "run_id", Value: string(f.Run)},
					filament.Field{Key: "stream_sequence", Value: msg.Seq()})
			} else {
				m.log.Info("run terminal state persisted",
					filament.Field{Key: "event.name", Value: "tracker.run.terminal_persisted"},
					filament.Field{Key: "tenant_id", Value: string(f.Tenant)},
					filament.Field{Key: "run_id", Value: string(f.Run)},
					filament.Field{Key: "status", Value: status})
			}
		}
		return nil
	}

	// Check the high-water mark without advancing it, so a fold that fails is
	// redelivered and applied instead of being skipped as already seen. Advance
	// only after the fold succeeds, as the terminal path does.
	hw, err := m.highWater(ctx, f.Tenant, f.Run)
	if err != nil {
		return err
	}
	if hw > 0 && msg.Seq() <= hw {
		m.logDuplicate(f, msg.Seq())
		return nil // already applied — idempotent no-op
	}
	if err := m.applyWithSeq(ctx, f, msg.Seq()); err != nil {
		return err
	}
	// The mark advances in memory before the store write, so a failed write
	// does not get the fact applied twice on redelivery within this process.
	_, err = m.advance(ctx, f.Tenant, f.Run, msg.Seq())
	return err
}

func (m *Module) logDuplicate(f events.Fact, seq uint64) {
	if m.log != nil {
		m.log.Debug("duplicate fact ignored",
			filament.Field{Key: "event.name", Value: "tracker.fact.duplicate"},
			filament.Field{Key: "fact_name", Value: f.Name},
			filament.Field{Key: "run_id", Value: string(f.Run)},
			filament.Field{Key: "stream_sequence", Value: seq})
	}
}

func terminalFactStatus(data any) (string, bool) {
	switch data.(type) {
	case events.RunCompletedEvent:
		return "completed", true
	case events.RunFailedEvent:
		return "failed", true
	case events.RunPartialEvent:
		return "partial", true
	case events.RunCanceledEvent:
		return "canceled", true
	case events.RunPausedEvent:
		return "paused", true
	default:
		return "", false
	}
}

// apply folds one fact into persisted run/resource/checkpoint state. Pause,
// resume, and cancel commands fold in commands.go. Other facts not listed here
// (page-fetched, batch-buffered, integrity-verified, rate-limited,
// schedule-fired) carry no durable state change and are ignored.
func (m *Module) apply(ctx context.Context, f events.Fact) error {
	return m.applyWithSeq(ctx, f, 0)
}

// applyCompleted folds a run completion. A run that isolated resource
// failures committed only its healthy resources. A failed resource's cursor
// is promoted only when its writes were durable on Apply; commit-gated
// progress was aborted.
func (m *Module) applyCompleted(ctx context.Context, env events.Envelope, d events.RunCompletedEvent) error {
	skip := m.uncommittedFailures(env.Run, d.FailedResources)
	return m.terminalExcept(ctx, env, "completed", "", true, skip, true, drainExceptFor(d.FailedResources), func(r *filament.RunState) {
		r.Status = filament.RunCompleted
		// The terminal fact carries the engine's authoritative totals.
		r.Records = d.Records
		r.Bytes = d.Bytes
		// resource.failed is best effort, so mark the failed resources
		// here too or a lost one leaves the run looking complete.
		for _, name := range d.FailedResources {
			resourceRef(r, name).Status = filament.RunFailed
		}
	})
}

// applyPaused folds a run pause. A committed pause after isolated failures
// commits only the healthy resources. Failed resources' writes were
// aborted, so their progress is discarded or held from draining exactly as
// at run completion.
func (m *Module) applyPaused(ctx context.Context, env events.Envelope, d events.RunPausedEvent) error {
	skip := m.uncommittedFailures(env.Run, d.FailedResources)
	return m.terminalExcept(ctx, env, "paused", "", d.Committed, skip, false, drainExceptFor(d.FailedResources), func(r *filament.RunState) {
		r.Status = filament.RunPaused
		for _, name := range d.FailedResources {
			resourceRef(r, name).Status = filament.RunFailed
		}
	})
}

func (m *Module) applyWithSeq(ctx context.Context, f events.Fact, seq uint64) error {
	env := f.Envelope
	if stale, err := m.staleOutcome(ctx, f); err != nil || stale {
		return err
	}
	switch d := f.Data.(type) {
	case events.RunStartedEvent:
		return m.applyStarted(ctx, env)

	case events.RunCompletedEvent:
		return m.applyCompleted(ctx, env, d)

	case events.RunFailedEvent:
		return m.terminalExcept(ctx, env, "failed", d.ErrorType, false, nil, false, nil, func(r *filament.RunState) {
			r.Status = filament.RunFailed
			r.Error = d.Error
			raiseTotals(r, d.Records, d.Bytes, d.Resources)
		})

	case events.RunPartialEvent:
		return m.terminal(ctx, env, "partial", false, func(r *filament.RunState) {
			r.Status = filament.RunPartial
			r.Error = d.Error
			raiseTotals(r, d.Records, d.Bytes, d.Resources)
		})

	case events.RunCanceledEvent:
		return m.terminal(ctx, env, "canceled", false, func(r *filament.RunState) {
			r.Status = filament.RunCanceled
			raiseTotals(r, d.Records, d.Bytes, d.Resources)
		})

	case events.RunPausedEvent:
		return m.applyPaused(ctx, env, d)

	case events.ResourceStartedEvent:
		return m.mutate(ctx, env, func(r *filament.RunState) {
			rs := resourceRef(r, env.Resource)
			rs.Enabled = true
			// A start after a failure is a retry attempt: the
			// historical failure no longer describes the resource.
			if rs.Status == filament.RunRequested || rs.Status == filament.RunFailed {
				rs.Status = filament.RunRunning
			}
		})

	case events.ResourceCompletedEvent:
		if err := m.mutate(ctx, env, func(r *filament.RunState) {
			rs := resourceRef(r, env.Resource)
			rs.Status = filament.RunCompleted
			rs.Records = d.Records
			rs.Bytes = d.Bytes
		}); err != nil {
			return err
		}
		return m.flushResource(ctx, env.Tenant, env.Run, env.Resource)

	case events.ResourceFailedEvent:
		if err := m.mutate(ctx, env, func(r *filament.RunState) {
			rs := resourceRef(r, env.Resource)
			// Aborted writes never landed: take them out of the totals once,
			// so a redelivered fact cannot subtract twice.
			if d.Discarded && rs.Status != filament.RunFailed {
				r.Records -= rs.Records
				r.Bytes -= rs.Bytes
				rs.Records, rs.Bytes = 0, 0
			}
			rs.Status = filament.RunFailed
			rs.Error = d.Error
		}); err != nil {
			return err
		}
		if d.Discarded {
			m.discardResource(env.Run, env.Resource)
		}
		return nil

	case events.BatchWrittenEvent:
		return m.applyBatchWritten(ctx, env, d)

	case events.HeartbeatEvent:
		// Usage counters are cumulative (CPU) or high-water (memory), so max
		// keeps the fold idempotent under redelivery and reordering.
		return m.mutate(ctx, env, func(r *filament.RunState) {
			r.CPUSeconds = max(r.CPUSeconds, d.CPUSeconds)
			r.MemoryPeakBytes = max(r.MemoryPeakBytes, d.MemoryPeakBytes, d.MemoryBytes)
		})

	case events.CheckpointSavedEvent:
		return m.applyCheckpoint(ctx, env, d.Checkpoint)

	case events.WatermarkAdvancedEvent:
		// Observational only: a source has seen a newer cursor, but the rows
		// carrying it may not be durable yet. batch.written remains the sole
		// input to checkpoint persistence.
		return nil

	default:
		return m.applyCommand(ctx, env, seq, f.Data) // commands.go, or ignored
	}
}

func (m *Module) applyBatchWritten(ctx context.Context, env events.Envelope, d events.BatchWrittenEvent) error {
	m.rememberBoundary(env, d.CheckpointPolicy)
	// Incremental progress: accumulate per-resource and run totals as chunks
	// land, so observers see counts climb before the run finishes.
	var pipeline string
	if err := m.mutate(ctx, env, func(r *filament.RunState) {
		r.Records += d.Records
		r.Bytes += d.Bytes
		rs := resourceRef(r, env.Resource)
		rs.Records += d.Records
		rs.Bytes += d.Bytes
		if rs.Status == filament.RunRequested {
			rs.Status = filament.RunRunning
		}
		pipeline = r.Request.PipelineID
	}); err != nil {
		return err
	}
	m.observeBatch(ctx, env, pipeline, d.Records, d.Bytes)
	cp, persist, err := m.foldCursor(ctx, env, 0, d.Checkpoint)
	if err != nil {
		return err
	}
	if cp != nil && persist {
		if err := m.saveCheckpoint(ctx, env.Tenant, env.Run, cp); err != nil {
			m.observeCheckpointFailure(ctx)
			if m.log != nil {
				m.log.Error("checkpoint persistence failed", err,
					filament.Field{Key: "event.name", Value: "tracker.checkpoint.persist_failed"},
					filament.Field{Key: "run_id", Value: string(env.Run)})
			}
			return err // nak: the redelivery retries the cursor save
		}
		m.markPersisted(env, cp)
	}
	return nil
}

// terminal folds a run's terminal fact: first make its cursors durable, then
// apply the status mutation, stamp the finish time, and record run metrics.
func (m *Module) terminal(
	ctx context.Context,
	env events.Envelope,
	status string,
	promoteCommitGated bool,
	fn func(*filament.RunState),
) error {
	return m.terminalExcept(ctx, env, status, "", promoteCommitGated, nil, false, nil, fn)
}

// terminalExcept is terminal that discards, rather than persists, the
// tentative cursors of the resources in skip. errorType classifies a failed
// run's failure. drainExcept names resources whose buffered shard deltas
// must not drain across a lost sequence at this terminal (see
// flushRunFor); it is only consulted when drain is set.
func (m *Module) terminalExcept(
	ctx context.Context,
	env events.Envelope,
	status, errorType string,
	promoteCommitGated bool,
	skip map[string]bool,
	drain bool,
	drainExcept map[string]bool,
	fn func(*filament.RunState),
) error {
	for resource := range skip {
		m.discardResource(env.Run, resource)
	}
	if err := m.flushRunFor(ctx, env.Tenant, env.Run, promoteCommitGated, checkpointReason(status), drain, drainExcept, skip); err != nil {
		return err
	}
	var labels runLabels
	if err := m.mutate(ctx, env, func(r *filament.RunState) {
		fn(r)
		finishedAt(r, env.At)
		labels = labelsFor(r)
	}); err != nil {
		return err
	}
	m.observeRun(ctx, env, status, errorType, labels)
	m.evictRun(env.Run)
	return nil
}

// evictRun drops the run's accumulator entries once it is terminal, so the
// maps don't grow with every run the process ever tracked.
func (m *Module) evictRun(run filament.RunID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key := range m.cp {
		if key.run == run {
			delete(m.cp, key)
		}
	}
	for key := range m.since {
		if key.run == run {
			delete(m.since, key)
		}
	}
	for key := range m.bm {
		if key.run == run {
			delete(m.bm, key)
		}
	}
	for key := range m.persisted {
		if key.run == run {
			delete(m.persisted, key)
		}
	}
	for key := range m.boundary {
		if key.run == run {
			delete(m.boundary, key)
		}
	}
	delete(m.every, run)
	for key := range m.modes {
		if key.run == run {
			delete(m.modes, key)
		}
	}
	for key := range m.folds {
		if key.run == run {
			delete(m.folds, key)
		}
	}
}

// discardResource drops a resource's tentative progress after its sink writes
// were aborted while the run went on. Persisted progress is untouched: only
// apply-durable cursors are ever persisted before commit, and those rows stay.
func (m *Module) discardResource(run filament.RunID, resource string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := ckKey{run: run, resource: resource}
	delete(m.cp, key)
	delete(m.since, key)
	delete(m.bm, key)
	delete(m.persisted, key)
}

// drainExceptFor names the resources whose buffered shard deltas must not
// drain at run completion. Completion proves every non-failed resource's
// batches landed, so their deltas drain across any sequence lost to a
// tracker restart; a failed resource keeps the stranded cursor because
// its missing batches must be re-read.
func drainExceptFor(failed []string) map[string]bool {
	except := make(map[string]bool, len(failed))
	for _, name := range failed {
		except[name] = true
	}
	return except
}

// uncommittedFailures returns the failed resources whose progress the run's
// commit does not cover. Only a cursor known to be durable on Apply survives
// its resource's failure; an unknown boundary is treated as commit-gated.
func (m *Module) uncommittedFailures(run filament.RunID, failed []string) map[string]bool {
	if len(failed) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	skip := make(map[string]bool, len(failed))
	for _, resource := range failed {
		if m.boundary[ckKey{run: run, resource: resource}] != filament.CheckpointAfterBatch {
			skip[resource] = true
		}
	}
	return skip
}

// applyCheckpoint persists a cursor fact's checkpoint.
func (m *Module) applyCheckpoint(ctx context.Context, env events.Envelope, cp *filament.CheckpointData) error {
	if cp == nil {
		return nil
	}
	return m.saveCheckpoint(ctx, env.Tenant, env.Run, cp)
}

func (m *Module) rememberBoundary(env events.Envelope, policy filament.CheckpointPolicy) {
	if policy == "" {
		return
	}
	m.mu.Lock()
	m.boundary[ckKey{run: env.Run, resource: env.Resource}] = policy
	m.mu.Unlock()
}

// foldCursor merges a batch.written keyset delta into the resource's accumulated
// checkpoint and reports whether the run's persist cadence is due. Returns (nil,false)
// for a non-keyset batch or before the shard layout (the plan) has been seeded.
// seq is the fact's stream sequence, used to dedupe coarse acks; zero means
// the caller has no sequence and the fold counts the delivery as new. A
// checkpoint load failure is returned as an error so the fact naks and its
// redelivery folds the delta, instead of acking past it.
func (m *Module) foldCursor(ctx context.Context, env events.Envelope, seq uint64, cp *filament.CheckpointData) (filament.Checkpoint, bool, error) {
	if cp == nil {
		return nil, false, nil
	}
	delta := checkpoint.DecodeDelta(cp)
	switch delta.Kind {
	case checkpoint.DeltaCoarse:
		return m.foldBitmap(ctx, env, seq, delta.Part, delta.Ack, delta.Want, delta.HasWant)
	case checkpoint.DeltaStream:
		return m.foldStream(ctx, env, cp)
	case checkpoint.DeltaShard:
		return m.foldShard(ctx, env, delta)
	case checkpoint.DeltaUnknown:
		return nil, false, nil
	}
	return nil, false, nil
}

// foldShard folds a keyset shard delta in per-part sequence order. A delta
// ahead of its predecessors waits in the shard's pending buffer, which
// lives inside the checkpoint: when the missing batch lands, the buffered
// deltas replay in order. The shard cursor therefore never passes a batch
// that has not been written, and never moves backwards when writers finish
// out of order.
//
// Every state change persists before the fact is acked, bypassing the
// cadence the stream and bitmap folds use. A contiguous fold cannot be
// rebuilt from later deltas after a restart: an acked-but-unpersisted fold
// leaves a sequence gap no redelivery fills, and the shard checkpoint
// strands behind it. Persisting the fold (buffer included) makes the ack
// safe. Commit-gated resources persist the fold as tentative run progress
// inside persistCheckpoint, durable across a tracker restart but not the
// resume cursor until completion promotes it.
func (m *Module) foldShard(ctx context.Context, env events.Envelope, delta checkpoint.Delta) (filament.Checkpoint, bool, error) {
	key := ckKey{env.Run, env.Resource}

	m.mu.Lock()
	base, ok := m.cp[key]
	if !ok {
		loaded, err := m.loadCheckpoint(ctx, env.Tenant, env.Run, env.Resource) // recover layout after a restart
		if err != nil {
			m.mu.Unlock()
			return nil, false, err // leave the cache unseeded so the redelivery loads again
		}
		base = loaded
		if base != nil {
			m.cp[key] = base
			m.persisted[key] = base
		}
	}
	ks, ok := checkpoint.ParseKeyset(base)
	if !ok || delta.Part < 0 || delta.Part >= len(ks.Shards) {
		m.mu.Unlock()
		return nil, false, nil // layout not seeded yet, or delta for an unknown shard
	}
	if !ks.ApplyShardDelta(delta.Part, delta.Seq, delta.Key) {
		// Already folded, or a redelivery of a buffered delta. A save is
		// still owed when an earlier persist failed, so the redelivery
		// retries it instead of acking past the gap.
		owed := m.cp[key] != m.persisted[key]
		cp := m.cp[key]
		m.mu.Unlock()
		return cp, owed, nil
	}
	merged := ks.ToCheckpoint(base.Resource())
	m.cp[key] = merged
	m.mu.Unlock()
	return merged, true, nil
}

// markPersisted records cp as the resource's durable cursor state after a
// successful save, so later folds know no save is owed for it.
func (m *Module) markPersisted(env events.Envelope, cp filament.Checkpoint) {
	m.mu.Lock()
	key := ckKey{run: env.Run, resource: env.Resource}
	m.persisted[key] = cp
	m.since[key] = 0
	m.mu.Unlock()
}

// retryCursor re-attempts a cursor save a redelivered batch fact still
// owes. The fact's totals were already applied and deduped, so only the
// cursor fold runs again; every fold is idempotent under redelivery
// (shard and stream by sequence, coarse acks by stream sequence) and
// reports a save as owed only while the folded state is not yet durable.
// Pending totals flush first, keeping the foldBatch ordering: totals
// reach the store before the cursor that covers them.
func (m *Module) retryCursor(ctx context.Context, env events.Envelope, seq uint64, d events.BatchWrittenEvent) error {
	// A restarted tracker has no boundary memory: restore it from the
	// redelivered fact so a commit-gated fold still saves tentatively.
	m.rememberBoundary(env, d.CheckpointPolicy)
	cp, persist, err := m.foldCursor(ctx, env, seq, d.Checkpoint)
	if err != nil {
		return err
	}
	if cp == nil || !persist {
		return nil
	}
	if err := m.flushTotals(ctx, env.Tenant, env.Run); err != nil {
		return err
	}
	if err := m.saveCheckpoint(ctx, env.Tenant, env.Run, cp); err != nil {
		m.observeCheckpointFailure(ctx)
		return err
	}
	m.markPersisted(env, cp)
	return nil
}

// foldStream folds a change-stream position delta: the newer position (guarded by the
// per-run seq, since concurrent writers can publish batch facts out of order) replaces
// the resource's cursor wholesale — a stream cursor has no shard layout to merge into.
func (m *Module) foldStream(ctx context.Context, env events.Envelope, cp *filament.CheckpointData) (filament.Checkpoint, bool, error) {
	key := ckKey{env.Run, env.Resource}

	m.mu.Lock()
	base, ok := m.cp[key]
	if !ok {
		loaded, err := m.loadCheckpoint(ctx, env.Tenant, env.Run, env.Resource) // recover position after a restart
		if err != nil {
			m.mu.Unlock()
			return nil, false, err // leave the cache unseeded so the redelivery loads again
		}
		base = loaded
		m.cp[key] = base
	}
	merged := checkpoint.MergeStream(base, cp)
	if merged == nil {
		m.mu.Unlock()
		return nil, false, nil
	}
	m.cp[key] = merged
	m.since[key]++
	// The cadence counter resets only when the save lands
	// (markPersisted), so a failed save stays owed and the
	// redelivery retries it instead of counting toward cadence again.
	persist := m.since[key] >= m.cadence(ctx, env.Tenant, env.Run)
	m.mu.Unlock()
	return merged, persist, nil
}

// foldBitmap accumulates a bitmap shard's write acks against its expected total and, when
// the part is fully written, flips its Done flag in the resource checkpoint and persists.
// Returns (nil, false) for a plain ack or before completion. Order-independent of whether
// the want marker or the acks land first, so it is correct under parallel writers.
func (m *Module) foldBitmap(ctx context.Context, env events.Envelope, seq uint64, part, ack, want int, hasWant bool) (filament.Checkpoint, bool, error) {
	key := ckKey{env.Run, env.Resource}

	m.mu.Lock()
	defer m.mu.Unlock()

	base, ok := m.cp[key]
	if !ok {
		loaded, err := m.loadCheckpoint(ctx, env.Tenant, env.Run, env.Resource) // recover layout after a restart
		if err != nil {
			return nil, false, err // leave the cache unseeded so the redelivery loads again
		}
		base = loaded
		if base != nil {
			m.cp[key] = base
		}
	}
	acct, ok := m.bm[key]
	if !ok {
		acct = newBmAccount()
		m.bm[key] = acct
	}
	if seq > 0 && acct.seen[seq] {
		// Already counted. A save is still owed when the Done flip from
		// the first delivery did not persist, so the redelivery retries
		// it instead of counting the ack again.
		cp := m.cp[key]
		return cp, cp != nil && cp != m.persisted[key], nil
	}
	if seq > 0 {
		acct.seen[seq] = true
	}
	acct.acked[part] += ack
	if hasWant {
		acct.want[part] = want
		acct.wantSet[part] = true
	}
	if !acct.wantSet[part] || acct.acked[part] < acct.want[part] {
		return nil, false, nil // shard not fully written yet
	}

	ks, ok := checkpoint.ParseKeyset(base)
	if !ok || part < 0 || part >= len(ks.Shards) || ks.Shards[part].Done {
		return nil, false, nil // layout not seeded yet, or already complete
	}
	ks.Shards[part].Done = true
	merged := ks.ToCheckpoint(base.Resource())
	m.cp[key] = merged
	return merged, true, nil // a completed shard is durable progress — persist immediately
}

// flushResource flushes apply-durable progress at resource completion. A
// commit-gated cursor remains tentative until the completed run fact proves
// that sink Commit succeeded. A load or persist failure is returned so the
// completion fact naks and its redelivery retries the flush.
func (m *Module) flushResource(ctx context.Context, tenant filament.TenantID, run filament.RunID, resource string) error {
	key := ckKey{run, resource}
	m.mu.Lock()
	cp := m.cp[key]
	if cp == nil {
		loaded, err := m.loadCheckpoint(ctx, tenant, run, resource)
		if err != nil {
			m.mu.Unlock()
			return err
		}
		cp = loaded
	}
	// Resource completion is published only after the sink commit
	// succeeds and every writer has finished, so a shard sequence
	// still missing here belongs to a batch that landed but whose
	// fact never folded (a dropped publish, or a nak still awaiting
	// redelivery), never to a batch in flight. Drain the buffered
	// deltas across it instead of persisting a stranded cursor. A
	// resource whose batch failed never completes, and failed
	// resources are excluded from the run-level drain.
	if ks, ok := checkpoint.ParseKeyset(cp); ok && ks.DrainShardPending() {
		cp = ks.ToCheckpoint(cp.Resource())
		m.cp[key] = cp
	}
	if promoted, ok := checkpoint.PromoteIncrementalBackfill(cp); ok {
		cp = promoted
		m.cp[key] = promoted
	}
	m.since[key] = 0
	m.mu.Unlock()
	if cp != nil {
		if _, err := m.persistCheckpoint(ctx, tenant, run, cp, false, checkpointReasonResourceCompleted); err != nil {
			m.observeCheckpointFailure(ctx)
			if m.log != nil {
				m.log.Error("checkpoint flush failed", err,
					filament.Field{Key: "event.name", Value: "tracker.checkpoint.flush_failed"},
					filament.Field{Key: "run_id", Value: string(run)},
					filament.Field{Key: "resource_name", Value: resource},
					filament.Field{Key: "reason", Value: string(checkpointReasonResourceCompleted)},
				)
			}
			return err
		}
		m.markPersisted(events.Envelope{Run: run, Resource: resource}, cp)
	}
	return nil
}

// flushRunFor persists every accumulated cursor for the run. Incremental and CDC
// cursors become durable only after a terminal fact proves the worker reached a
// committed pause/completion boundary; other cursor modes retain their existing
// attempt-local resume behavior.
//
// When drain is set (run completion), each resource not in drainExcept has
// its buffered shard deltas drained across any missing sequence first, as
// in flushResource: completion follows a successful sink commit with every
// writer finished, so a missing sequence belongs to a landed batch whose
// fact never folded. A committed pause proves the same boundary for the
// resources that did not fail and drains those too; failed resources are
// excluded, because their missing sequences can be batches that never
// landed. Failed, partial, canceled and uncommitted-pause terminals
// never drain.
// excludeStoredFailures folds the stored run state's failed resources
// into the terminal's skip and drain-exclusion sets and returns the
// loaded state for recovery. Resource failure facts are best effort,
// so the stored state is the second source for the failed set: a
// resource recorded failed whose writes were aborted must not drain
// or promote even when the terminal fact's list is missing.
func (m *Module) excludeStoredFailures(ctx context.Context, tenant filament.TenantID, run filament.RunID, skip, drainExcept map[string]bool) (*filament.RunState, error) {
	state, err := m.ds.LoadRun(ctx, tenant, run)
	if errors.Is(err, filament.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	for _, resource := range state.Resources {
		if resource.Status != filament.RunFailed {
			continue
		}
		if m.boundary[ckKey{run: run, resource: resource.Resource}] != filament.CheckpointAfterBatch {
			skip[resource.Resource] = true
		} else {
			drainExcept[resource.Resource] = true
		}
	}
	m.mu.Unlock()
	for resource := range skip {
		m.discardResource(run, resource)
	}
	return &state, nil
}

func (m *Module) flushRunFor(ctx context.Context, tenant filament.TenantID, run filament.RunID, promoteCommitGated bool, reason checkpointReason, drain bool, drainExcept, skip map[string]bool) error {
	// A promoting terminal (run completion, or a pause whose sink
	// commit succeeded) proves every non-failed resource's emitted
	// batches landed and its writers finished, so buffered shard
	// deltas drain across a lost sequence there too. Failed
	// resources never drain below: a commit-gated failure is
	// excluded from promotion as well, while a failed resource on
	// per-batch checkpoints still promotes the progress it already
	// persisted batch by batch. Failed, partial and canceled
	// terminals never promote and never drain.
	completed := drain
	drain = drain || promoteCommitGated
	var runState *filament.RunState
	if promoteCommitGated {
		if skip == nil {
			skip = make(map[string]bool)
		}
		if drainExcept == nil {
			drainExcept = make(map[string]bool)
		}
		state, err := m.excludeStoredFailures(ctx, tenant, run, skip, drainExcept)
		if err != nil {
			return err
		}
		runState = state
	}
	m.mu.Lock()
	pending := make(map[string]filament.Checkpoint)
	for key, cp := range m.cp {
		if key.run == run && cp != nil {
			if drain && !drainExcept[key.resource] {
				if ks, ok := checkpoint.ParseKeyset(cp); ok && ks.DrainShardPending() {
					cp = ks.ToCheckpoint(cp.Resource())
					m.cp[key] = cp
				}
			}
			pending[key.resource] = cp
		}
		if key.run == run {
			m.since[key] = 0
		}
	}
	m.mu.Unlock()
	if promoteCommitGated {
		// A tracker restart empties the cache, and resource completion
		// is best effort, so this terminal fact can be the first
		// completion signal the restarted tracker sees. Recover each
		// missing resource's saved progress from the store instead of
		// promoting nothing and re-reading the whole increment.
		recovered, err := m.recoverRunCheckpoints(ctx, tenant, run, runState, pending, skip, drain, drainExcept)
		if err != nil {
			return err
		}
		for resource, cp := range recovered {
			pending[resource] = cp
		}
	}
	if completed {
		// Run completion converts finished backfills to the initial
		// incremental watermark for every eligible checkpoint, cached
		// or recovered: a lost resource-completion fact must not leave
		// a backfill checkpoint where the watermark belongs. Failed
		// resources keep their backfill form; their backfill did not
		// finish.
		for resource, cp := range pending {
			if drainExcept[resource] {
				continue
			}
			if promoted, ok := checkpoint.PromoteIncrementalBackfill(cp); ok {
				pending[resource] = promoted
				m.mu.Lock()
				m.cp[ckKey{run: run, resource: resource}] = promoted
				m.mu.Unlock()
			}
		}
	}
	persisted := 0
	failed := 0
	var failures []error
	for resource, cp := range pending {
		wrote, err := m.persistCheckpoint(ctx, tenant, run, cp, promoteCommitGated, reason)
		if err != nil {
			failed++
			failures = append(failures, fmt.Errorf("persist checkpoint for resource %q (%s): %w", resource, reason, err))
			m.observeCheckpointFailure(ctx)
		} else {
			m.markPersisted(events.Envelope{Run: run, Resource: resource}, cp)
			if wrote {
				persisted++
			}
		}
	}
	if m.log != nil {
		m.log.Debug("checkpoint flush completed",
			filament.Field{Key: "event.name", Value: "tracker.checkpoint.flush_completed"},
			filament.Field{Key: "run_id", Value: string(run)},
			filament.Field{Key: "reason", Value: string(reason)},
			filament.Field{Key: "promote_commit_gated", Value: promoteCommitGated},
			filament.Field{Key: "pending_checkpoints", Value: len(pending)},
			filament.Field{Key: "persisted_checkpoints", Value: persisted},
			filament.Field{Key: "deferred_checkpoints", Value: len(pending) - persisted - failed},
			filament.Field{Key: "failed_checkpoints", Value: failed},
		)
	}
	return errors.Join(failures...)
}

// recoverRunCheckpoints loads saved progress for run resources the
// cache no longer holds, as after a tracker restart. Resources in skip
// (commit-gated failures whose writes were aborted) never recover.
// Recovered keyset progress drains across lost sequences, as
// flushResource does at resource completion: a promoting terminal
// proves every emitted batch of a resource that did not fail landed.
// Backfill conversion happens centrally in flushRunFor at run
// completion, for cached and recovered checkpoints alike.
func (m *Module) recoverRunCheckpoints(ctx context.Context, tenant filament.TenantID, run filament.RunID, state *filament.RunState, pending map[string]filament.Checkpoint, skip map[string]bool, drain bool, drainExcept map[string]bool) (map[string]filament.Checkpoint, error) {
	if state == nil {
		return nil, nil
	}
	resources := make(map[string]bool)
	for _, resource := range state.Request.Resources {
		resources[resource] = true
	}
	for resource := range state.Request.IngestionTypes {
		if resource != "" {
			resources[resource] = true
		}
	}
	for _, resource := range state.Resources {
		resources[resource.Resource] = true
	}
	recovered := make(map[string]filament.Checkpoint)
	for resource := range resources {
		if _, held := pending[resource]; held || skip[resource] {
			continue
		}
		cp, err := m.loadCheckpoint(ctx, tenant, run, resource)
		if err != nil {
			return nil, err
		}
		if cp == nil {
			continue
		}
		if ks, ok := checkpoint.ParseKeyset(cp); ok && drain && !drainExcept[resource] {
			if ks.DrainShardPending() {
				cp = ks.ToCheckpoint(cp.Resource())
			}
		}
		recovered[resource] = cp
	}
	return recovered, nil
}

// durableKeyset returns the promoted keyset state a tentative save must
// freeze at: the pipeline checkpoint for incremental and CDC resources,
// the run checkpoint otherwise. An absent durable checkpoint yields the
// zero state, matching a first run with no promoted progress yet.
func (m *Module) durableKeyset(ctx context.Context, tenant filament.TenantID, run filament.RunID, cp filament.Checkpoint, mode filament.ReadMode, state filament.RunState) (checkpoint.KeysetCheckpoint, error) {
	if mode == filament.ModeIncremental || mode == filament.ModeCDC {
		if key, ok := state.Request.ResourceCheckpointKey(cp.Resource()); ok {
			stored, err := m.ds.LoadResourceCheckpoint(ctx, tenant, key)
			if errors.Is(err, filament.ErrNotFound) {
				return checkpoint.KeysetCheckpoint{}, nil
			}
			if err != nil {
				return checkpoint.KeysetCheckpoint{}, err
			}
			if checkpoint.IsResetCheckpoint(stored.Checkpoint) {
				// A reset marker carries no promoted progress to
				// freeze at.
				return checkpoint.KeysetCheckpoint{}, nil
			}
			durable, _ := checkpoint.ParseKeyset(stored.Checkpoint)
			// Batch sequences restart each run: freeze at the
			// promoted key with sequence zero, whatever sequence
			// the previous run's promotion left behind.
			durable.ResetShardSeq()
			return durable, nil
		}
	}
	stored, err := m.ds.LoadCheckpoint(ctx, tenant, run, cp.Resource())
	if errors.Is(err, filament.ErrNotFound) {
		return checkpoint.KeysetCheckpoint{}, nil
	}
	if err != nil {
		return checkpoint.KeysetCheckpoint{}, err
	}
	durable, _ := checkpoint.ParseKeyset(stored)
	return durable, nil
}

// cadence is the run's CheckpointEvery (cached; default when unset).
func (m *Module) cadence(ctx context.Context, tenant filament.TenantID, run filament.RunID) int {
	if n, ok := m.every[run]; ok {
		return n
	}
	n := filament.DefaultCheckpointEvery
	if r, err := m.ds.LoadRun(ctx, tenant, run); err == nil && r.Request.Options.CheckpointEvery > 0 {
		n = r.Request.Options.CheckpointEvery
	}
	m.every[run] = n
	return n
}

// saveCheckpoint persists attempt-local progress. Cross-run incremental and CDC
// progress remains tentative until flushRun promotes it after the sink commits.
func (m *Module) saveCheckpoint(ctx context.Context, tenant filament.TenantID, run filament.RunID, cp filament.Checkpoint) error {
	_, err := m.persistCheckpoint(ctx, tenant, run, cp, false, checkpointReasonProgress)
	return err
}

func (m *Module) persistCheckpoint(
	ctx context.Context,
	tenant filament.TenantID,
	run filament.RunID,
	cp filament.Checkpoint,
	promoteCommitGated bool,
	reason checkpointReason,
) (bool, error) {
	// These markers retain upstream job identities, not permission to skip rows.
	// Sources opting in replay artifacts after failure, including rolled-back data.
	if !promoteCommitGated && checkpoint.RequiresReplay(cp) {
		if err := m.ds.SaveCheckpoint(ctx, tenant, run, cp); err != nil {
			return false, err
		}
		return true, nil
	}
	m.mu.Lock()
	boundary := m.boundary[ckKey{run: run, resource: cp.Resource()}]
	m.mu.Unlock()
	state, err := m.ds.LoadRun(ctx, tenant, run)
	if err != nil {
		return false, err
	}
	mode := filament.SourcePolicyForIngestion(filament.TypeFor(state.Request.IngestionTypes, cp.Resource())).Mode
	if boundary == filament.CheckpointAfterCommit && !promoteCommitGated {
		// Keyset progress is saved in tentative form: the stored
		// resume key stays at its promoted value and folded progress
		// moves into the shard pending buffer, so a tracker restart
		// recovers it without the checkpoint advancing before commit.
		// Incremental and CDC resources freeze at the pipeline
		// checkpoint; completion promotes the full state through the
		// path below. Non-keyset incremental cursors have no tentative
		// encoding and stay memory-only until promotion.
		if ks, ok := checkpoint.ParseKeyset(cp); ok {
			durable, err := m.durableKeyset(ctx, tenant, run, cp, mode, state)
			if err != nil {
				return false, err
			}
			// A layout change (a backfill converted to its
			// incremental watermark at resource completion) has no
			// shard-by-shard projection onto the durable layout:
			// Tentative would replace the new key with the old
			// layout's and lose the watermark. Save the converted
			// checkpoint as run progress instead; promotion still
			// waits for the terminal fact, and sources resume from
			// the pipeline checkpoint until then.
			if len(durable.Shards) > 0 && (ks.Mode != durable.Mode || len(ks.Shards) != len(durable.Shards) || !slices.Equal(ks.Cols, durable.Cols)) || tentativeLosesKey(ks, durable) {
				if err := m.ds.SaveCheckpoint(ctx, tenant, run, cp); err != nil {
					return false, err
				}
				m.logCheckpointPersisted(run, cp, mode, "run", reason)
				return true, nil
			}
			save := ks.Tentative(durable).ToCheckpoint(cp.Resource())
			if err := m.ds.SaveCheckpoint(ctx, tenant, run, save); err != nil {
				return false, err
			}
			m.logCheckpointPersisted(run, save, mode, "run", reason)
			return true, nil
		}
		if mode == filament.ModeIncremental || mode == filament.ModeCDC {
			return false, nil
		}
		if err := m.ds.SaveCheckpoint(ctx, tenant, run, cp); err != nil {
			return false, err
		}
		m.logCheckpointPersisted(run, cp, mode, "run", reason)
		return true, nil
	}
	if mode == filament.ModeIncremental || mode == filament.ModeCDC {
		if !promoteCommitGated {
			// Writes are durable on apply at this boundary, so keyset
			// progress is restart-safe run progress: saving it lets a
			// restarted tracker recover the folds at the terminal
			// fact instead of re-reading the increment. Promotion to
			// the pipeline checkpoint still waits for that fact.
			if _, ok := checkpoint.ParseKeyset(cp); ok {
				if err := m.ds.SaveCheckpoint(ctx, tenant, run, cp); err != nil {
					return false, err
				}
				m.logCheckpointPersisted(run, cp, mode, "run", reason)
				return true, nil
			}
			return false, nil
		}
		if key, ok := state.Request.ResourceCheckpointKey(cp.Resource()); ok {
			return m.promotePipelineCheckpoint(ctx, tenant, run, key, cp, state, mode, reason)
		}
	}
	if err := m.ds.SaveCheckpoint(ctx, tenant, run, cp); err != nil {
		return false, err
	}
	m.logCheckpointPersisted(run, cp, mode, "run", reason)
	return true, nil
}

// promotePipelineCheckpoint saves cp as the route's pipeline
// checkpoint unless a newer run already promoted the route. A stale
// terminal fact is a late redelivery; saving would move the route
// checkpoint backward, so it counts as persisted without writing.
func (m *Module) promotePipelineCheckpoint(ctx context.Context, tenant filament.TenantID, run filament.RunID, key filament.ResourceCheckpointKey, cp filament.Checkpoint, state filament.RunState, mode filament.ReadMode, reason checkpointReason) (bool, error) {
	// The decision and its write run inside PromoteResourceCheckpoint's
	// transaction, which locks the stored checkpoint (and, for stream
	// checkpoints, the membership rows a reset writes) before
	// deciding. A reset marker or a newer promotion therefore cannot
	// land between the decision and the write: it commits first and
	// the decision reads it, or it waits and overwrites after.
	var promoted filament.Checkpoint
	saved, err := m.ds.PromoteResourceCheckpoint(ctx, tenant, key, run, func(stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
		save, ok, err := m.promotionDecision(ctx, tenant, run, key, cp, state, stored, runs)
		if ok {
			promoted = save
		}
		return save, ok, err
	})
	if err != nil {
		return false, err
	}
	if saved {
		m.logCheckpointPersisted(run, promoted, mode, "pipeline", reason)
	}
	return true, nil
}

// promotionDecision decides what a promotion may save. Run order
// decides first: a promotion from a run that started before the
// run that promoted the stored checkpoint is stale, and a
// promotion from a later run saves even when its progress is
// lower, because a resync resets progress on purpose. A resync
// reset saves a marker under the resync run, so run order also
// rejects a pre-reset promotion redelivering before the resync
// run plans or promotes. Run stamps
// can tie (millisecond storage) or invert (a scheduled run is
// created before it fires), so run order falls through every
// stamp both runs carry. On a full stamp tie the runs cannot be
// ordered at all, and progress cannot order them either: greater
// progress is exactly what a pre-resync terminal redelivering
// after a reset carries, and saving it would resurrect pre-reset
// progress past rows the reset run had not reached. Runs carry
// no durable sequence to break the tie with (their ids are
// random), so a full tie keeps the stored checkpoint unless the
// incoming progress is equal, which resumes at the same point
// either way. Keeping the stored checkpoint only costs a
// re-read: the next run resumes from it and its stamps order it
// newer.
// promotionDecision returns the checkpoint a promotion may save
// and whether saving is allowed at all, deciding from the stored
// checkpoint the promotion transaction locked (nil when absent).
// Run records are read through runs, inside the same transaction,
// so the decision and its write stay atomic against reset writes.
func (m *Module) promotionDecision(ctx context.Context, tenant filament.TenantID, run filament.RunID, key filament.ResourceCheckpointKey, cp filament.Checkpoint, state filament.RunState, stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
	if stored == nil {
		// An absent route checkpoint is a first promotion, unless a
		// resync reset the route first. A version-scoped reset saves
		// a marker under the resync run, so it lands in the stored
		// path below and run order rejects this promotion. A stream
		// reset returns the member to pending instead, which hides
		// its checkpoint: when a resync run started at or after this
		// run, the promotion is pre-reset progress and must not save.
		if key.ReplicationStreamID != "" {
			if reset, err := m.streamResetPending(ctx, tenant, key, run, state, runs); err != nil {
				return nil, false, err
			} else if reset {
				return nil, false, nil
			}
		}
		return cp, true, nil
	}
	if stored.Run == run {
		return cp, true, nil
	}
	storedRun, err := runs.LoadRun(ctx, tenant, stored.Run)
	if errors.Is(err, filament.ErrNotFound) {
		return cp, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	switch order := compareRunOrder(storedRun, state); {
	case order > 0:
		return nil, false, nil
	case order < 0:
		return cp, true, nil
	}
	// Full stamp tie: the runs are unordered, so only progress
	// that resumes at exactly the stored point may save. Greater,
	// lesser, merged and unorderable progress all keep the stored
	// checkpoint, because none of them can prove the incoming run
	// is the newer one.
	if incoming, ok := checkpoint.ParseKeyset(cp); ok {
		if current, ok := checkpoint.ParseKeyset(stored.Checkpoint); ok {
			if checkpoint.CompareKeysetProgress(incoming, current) == checkpoint.ProgressEqual {
				return cp, true, nil
			}
			return nil, false, nil
		}
	}
	if checkpoint.CompareStreamProgress(cp, stored.Checkpoint) == checkpoint.ProgressEqual {
		return cp, true, nil
	}
	return nil, false, nil
}

// streamResetPending reports whether a resync run that started at
// or after the promoting run discarded this stream resource's
// progress. A stream reset returns the member to pending, which
// looks the same as a member that has never bootstrapped, so
// membership alone cannot separate a reset from a first bootstrap:
// the resync run itself is the record. The promoting run is never
// its own reset. A resync run older than the promoting run already
// had its reset read past, so it does not block the promotion.
func (m *Module) streamResetPending(ctx context.Context, tenant filament.TenantID, key filament.ResourceCheckpointKey, run filament.RunID, state filament.RunState, runs filament.PromotionRunReader) (bool, error) {
	filter := filament.RunFilter{Tenant: tenant, PipelineID: key.PipelineID, Limit: 100}
	if !state.StartedAt.IsZero() {
		filter.Since = state.StartedAt
	}
	for {
		page, total, err := runs.ListRuns(ctx, filter)
		if err != nil {
			return false, err
		}
		for _, candidate := range page {
			if candidate.Run == run || !slices.Contains(candidate.Request.Resync, key.Resource) {
				continue
			}
			candidateKey, ok := candidate.Request.ResourceCheckpointKey(key.Resource)
			if !ok || candidateKey != key {
				continue
			}
			if compareRunOrder(candidate, state) >= 0 {
				return true, nil
			}
		}
		filter.Offset += len(page)
		if len(page) == 0 || filter.Offset >= total {
			return false, nil
		}
	}
}

// compareRunOrder orders two runs by execution: started, then
// requested, then scheduled, then created, then ended. Started
// leads because a scheduled run is created long before it fires,
// so creation order can invert execution order. A stamp both
// runs carry decides only when it differs: tied stamps fall
// through to the next stamp instead of declaring the runs
// unordered, because millisecond storage ties one stamp while a
// later stamp still orders the runs. It returns a positive value
// when a ran after b, negative when a ran before b, and zero
// when every comparable stamp ties or neither run carries one.
func compareRunOrder(a, b filament.RunState) int {
	stamps := [][2]time.Time{
		{a.StartedAt, b.StartedAt},
		{a.RequestedAt, b.RequestedAt},
		{a.ScheduledAt, b.ScheduledAt},
		{a.CreatedAt, b.CreatedAt},
	}
	if a.EndedAt != nil && b.EndedAt != nil {
		stamps = append(stamps, [2]time.Time{*a.EndedAt, *b.EndedAt})
	}
	for _, pair := range stamps {
		if pair[0].IsZero() || pair[1].IsZero() {
			continue
		}
		if cmp := pair[0].Compare(pair[1]); cmp != 0 {
			return cmp
		}
	}
	return 0
}

// tentativeLosesKey reports whether projecting folded progress onto
// the durable layout would drop a shard key entirely. A converted
// backfill watermark sits at sequence zero, where Tentative has no
// pending slot for it when the durable base is empty, so the
// projection would silently discard the watermark.
func tentativeLosesKey(folded, durable checkpoint.KeysetCheckpoint) bool {
	tentative := folded.Tentative(durable)
	for i, shard := range folded.Shards {
		if len(shard.Key) == 0 || i >= len(tentative.Shards) {
			continue
		}
		kept := tentative.Shards[i]
		if slices.Equal(kept.Key, shard.Key) {
			continue
		}
		found := false
		for _, pending := range kept.Pending {
			if slices.Equal(pending, shard.Key) {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	return false
}

func (m *Module) logCheckpointPersisted(
	run filament.RunID,
	cp filament.Checkpoint,
	mode filament.ReadMode,
	scope string,
	reason checkpointReason,
) {
	if m.log == nil {
		return
	}
	fields := []filament.Field{
		{Key: "run_id", Value: string(run)},
		{Key: "resource_name", Value: cp.Resource()},
		{Key: "checkpoint_scope", Value: scope},
		{Key: "read_mode", Value: mode.String()},
		{Key: "checkpoint_kind", Value: filament.CheckpointKind(cp)},
		{Key: "reason", Value: string(reason)},
	}
	if reason == checkpointReasonProgress {
		fields = append(fields, filament.Field{Key: "event.name", Value: "tracker.checkpoint.persisted"})
		m.log.Trace("checkpoint persisted", fields...)
		return
	}
	fields = append(fields, filament.Field{Key: "event.name", Value: "tracker.checkpoint.persisted"})
	m.log.Debug("checkpoint persisted", fields...)
}

// loadCheckpoint returns the persisted cursor for (run, resource). A
// genuinely absent cursor returns (nil, nil); a store failure returns
// the error, so callers nak and retry instead of caching the failure as
// an absent layout.
func (m *Module) loadCheckpoint(ctx context.Context, tenant filament.TenantID, run filament.RunID, resource string) (filament.Checkpoint, error) {
	cp, cpErr := m.ds.LoadCheckpoint(ctx, tenant, run, resource)
	if cpErr != nil && !errors.Is(cpErr, filament.ErrNotFound) {
		return nil, cpErr
	}
	if cpErr == nil && checkpoint.RequiresReplay(cp) {
		return cp, nil
	}
	if cpErr == nil {
		// Run-scoped keyset progress is this run's fold base: tentative
		// progress saved before commit, or durable-on-apply progress.
		// It carries folds the pipeline checkpoint does not, so it
		// wins over the pipeline checkpoint for folding. Sources still
		// resume from the pipeline checkpoint, whose key the tentative
		// form preserves.
		if _, ok := checkpoint.ParseKeyset(cp); ok {
			return cp, nil
		}
	}

	state, err := m.ds.LoadRun(ctx, tenant, run)
	if err != nil && !errors.Is(err, filament.ErrNotFound) {
		return nil, err
	}
	if err == nil {
		mode := filament.SourcePolicyForIngestion(filament.TypeFor(state.Request.IngestionTypes, resource)).Mode
		if mode == filament.ModeIncremental || mode == filament.ModeCDC {
			if key, ok := state.Request.ResourceCheckpointKey(resource); ok {
				stored, err := m.ds.LoadResourceCheckpoint(ctx, tenant, key)
				if errors.Is(err, filament.ErrNotFound) {
					return nil, nil
				}
				if err != nil {
					return nil, err
				}
				if checkpoint.IsResetCheckpoint(stored.Checkpoint) {
					// A resync discarded this route's progress:
					// folds start from no base, like a first run.
					return nil, nil
				}
				// Batch sequences restart each run: the fold base
				// expects sequence zero at the promoted key, even
				// when the stored checkpoint still carries the
				// previous run's sequence.
				if ks, ok := checkpoint.ParseKeyset(stored.Checkpoint); ok {
					ks.ResetShardSeq()
					return ks.ToCheckpoint(resource), nil
				}
				return stored.Checkpoint, nil
			}
		}
	}
	if errors.Is(cpErr, filament.ErrNotFound) {
		return nil, nil
	}
	return cp, nil
}

// mutate loads the run, applies fn, and saves it back — the read-modify-write
// every fold shares. The run is created on first sight (a fact may arrive before
// any prior state exists). Loading the full state first preserves fields this
// fact doesn't touch (notably the original Request). The tracker's single pump
// goroutine serializes these, so no row is lost to a concurrent fold.
func (m *Module) mutate(ctx context.Context, env events.Envelope, fn func(*filament.RunState)) error {
	r, err := m.ds.LoadRun(ctx, env.Tenant, env.Run)
	if errors.Is(err, filament.ErrNotFound) {
		r = filament.RunState{Run: env.Run, Tenant: env.Tenant}
	} else if err != nil {
		return err
	}
	fn(&r)
	return m.ds.SaveRun(ctx, r)
}

// resourceRef returns a pointer to the named resource's state on the run,
// appending a fresh one if absent. Saving the run cascades the slice back to the
// store, so mutations through this pointer persist.
func resourceRef(r *filament.RunState, name string) *filament.ResourceState {
	for i := range r.Resources {
		if r.Resources[i].Resource == name {
			return &r.Resources[i]
		}
	}
	r.Resources = append(r.Resources, filament.ResourceState{
		Run:      r.Run,
		Tenant:   r.Tenant,
		Resource: name,
		Enabled:  true,
		Status:   filament.RunRunning,
	})
	return &r.Resources[len(r.Resources)-1]
}

// finishedAt stamps the run's finish time once.
func finishedAt(r *filament.RunState, at time.Time) {
	if r.EndedAt == nil {
		t := at
		r.EndedAt = &t
	}
}
