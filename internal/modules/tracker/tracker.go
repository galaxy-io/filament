// Package tracker folds bus facts into DataStore run/resource/checkpoint state.
package tracker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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

	// Keep the expiry sweep between fact folds so it cannot clear a cursor's
	// durability boundary while a fold is deciding whether to persist it.
	foldMu sync.Mutex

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
	// boundary records whether the sink acknowledgement is durable enough to
	// persist each resource's accumulated cursor.
	boundary map[ckKey]filament.CheckpointPolicy
	// folds holds each bounded run's dedup mark and unsaved batch totals.
	folds map[runKey]*runFold
	// held marks the runs an unproven reap failed, with when. Their
	// accumulators outlive the reap's fold, so a worker that was still
	// executing can commit its position when its own outcome folds. They are
	// dropped after heldRetention, or when the tracker restarts, as every
	// run's unsaved cursors are, and the next run then rereads from the
	// position saved before.
	held map[filament.RunID]time.Time
	now  func() time.Time // the clock, replaced in tests
}

func (m *Module) schemaFact(ctx context.Context, f events.Fact, seq uint64) (bool, error) {
	switch d := f.Data.(type) {
	case events.SchemaVerifiedEvent:
		return true, m.confirmSchema(ctx, f, seq)
	case events.SchemaCheckedEvent:
		return true, m.recordCheck(ctx, f, d, seq)
	case events.SchemaRevisionEvent:
		return true, m.recordSchema(ctx, f, d, seq)
	default:
		return false, nil
	}
}

// bmAccount counts written rows per bitmap shard against the shard's expected total. A
// shard is marked Done (in the checkpoint) only once acked reaches want — order-independent
// of when the want marker vs the acks arrive, so it is safe under parallel writers.
type bmAccount struct {
	acked   map[int]int
	want    map[int]int
	wantSet map[int]bool
}

func newBmAccount() *bmAccount {
	return &bmAccount{acked: map[int]int{}, want: map[int]int{}, wantSet: map[int]bool{}}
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
		bm: map[ckKey]*bmAccount{}, boundary: map[ckKey]filament.CheckpointPolicy{},
		held: map[filament.RunID]time.Time{},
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

// Start periodically expires the in-memory checkpoint holds until ctx is canceled.
func (m *Module) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.expireHeld()
			}
		}
	}()
}

func (m *Module) confirmSchema(ctx context.Context, f events.Fact, seq uint64) error {
	store, ok := m.ds.(filament.SchemaProposalStore)
	if !ok {
		return nil
	}
	return store.ConfirmSchema(ctx, f.Tenant, f.Run, seq, f.Resource)
}

func (m *Module) recordCheck(ctx context.Context, f events.Fact, check events.SchemaCheckedEvent, seq uint64) error {
	store, ok := m.ds.(filament.SchemaCheckStore)
	if !ok {
		return nil
	}
	opened, err := store.ObserveSchemaCheck(ctx, f.Tenant, seq, filament.SchemaCheck(check))
	if err != nil || !opened || m.bus == nil {
		return err
	}
	return events.Emit(ctx, m.bus, events.SchemaReview, f.Envelope, events.SchemaReviewEvent{Outcome: check.Review.Revision.Outcome, PipelineID: check.PipelineID})
}

func (m *Module) applyCompleted(ctx context.Context, f events.Fact, seq uint64, d events.RunCompletedEvent) error {
	// A run that isolated resource failures committed only its healthy
	// resources. A failed resource's cursor is promoted only when its
	// writes were durable on Apply; commit-gated progress was aborted.
	skip := m.uncommittedFailures(f.Run, d.FailedResources)
	for _, name := range slices.Concat(d.PendingResources, d.RejectedResources) {
		if skip == nil {
			skip = map[string]bool{}
		}
		skip[name] = true
	}
	return m.terminalExcept(ctx, f, seq, "completed", "", true, skip, d.Resources, func(r *filament.RunState) {
		r.Status = filament.RunCompleted
		// The terminal fact carries the engine's authoritative totals.
		r.Records = d.Records
		r.Bytes = d.Bytes
		// resource.failed is best effort, so mark the failed resources
		// here too or a lost one leaves the run looking complete.
		for _, name := range d.RejectedResources {
			resourceRef(r, name).Status = filament.ResourceSchemaRejected
		}
		for _, name := range d.PendingResources {
			resourceRef(r, name).Status = filament.ResourceAwaitingReview
		}
		for _, name := range d.FailedResources {
			resourceRef(r, name).Status = filament.RunFailed
		}
	})
}

func (m *Module) recordSchema(ctx context.Context, f events.Fact, revision events.SchemaRevisionEvent, seq uint64) error {
	if store, ok := m.ds.(filament.SchemaHistoryStore); ok {
		if err := store.RecordSchema(ctx, f.Tenant, f.Run, seq, filament.SchemaRevision(revision)); err != nil {
			return err
		}
	}
	if store, ok := m.ds.(filament.SchemaReviewStore); ok {
		opened, err := store.ObserveSchema(ctx, f.Tenant, f.Run, seq, filament.SchemaRevision(revision))
		if err != nil || !opened || m.bus == nil {
			return err
		}
		return events.Emit(ctx, m.bus, events.SchemaReview, f.Envelope, events.SchemaReviewEvent{Outcome: revision.Outcome})
	}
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
	// Schema observations never move progress or the dedup high-water mark.
	if handled, err := m.schemaFact(ctx, f, msg.Seq()); handled {
		return err
	}
	// Facts apply would ignore (notification reports, per-batch observability)
	// change neither run state nor the dedup mark, so they cost no store call.
	if !folds(f.Data) {
		return nil
	}
	m.foldMu.Lock()
	defer m.foldMu.Unlock()

	// Continuous lifecycle and progress are owned by runtime persistence.
	mode, err := m.executionMode(ctx, f.Tenant, f.Run)
	if err != nil {
		return err
	}
	if mode == filament.ExecutionContinuous {
		return nil
	}
	// Batch totals fold in memory and reach the store in bulk (batches.go).
	if d, ok := f.Data.(events.BatchConformedEvent); ok && len(d.Totals) != 0 {
		hw, err := m.highWater(ctx, f.Tenant, f.Run)
		if err != nil {
			return err
		}
		if msg.Seq() <= hw {
			return nil
		}
		return m.foldChanges(ctx, f.Envelope, msg.Seq(), d.Totals)
	}
	if d, ok := f.Data.(events.BatchWrittenEvent); ok {
		hw, err := m.highWater(ctx, f.Tenant, f.Run)
		if err != nil {
			return err
		}
		if hw > 0 && msg.Seq() <= hw {
			m.logDuplicate(f, msg.Seq())
			return nil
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

func (m *Module) applyWithSeq(ctx context.Context, f events.Fact, seq uint64) error {
	if skip, err := m.beforeFold(ctx, f); err != nil || skip {
		return err
	}
	return m.applyFact(ctx, f, seq)
}

func (m *Module) applyFact(ctx context.Context, f events.Fact, seq uint64) error {
	env := f.Envelope
	switch d := f.Data.(type) {
	case events.RunStartedEvent:
		return m.applyStarted(ctx, env)

	case events.RunCompletedEvent:
		return m.applyCompleted(ctx, f, seq, d)

	case events.RunFailedEvent:
		return m.terminalExcept(ctx, f, seq, "failed", d.ErrorType, false, nil, d.Resources, func(r *filament.RunState) {
			r.Status = filament.RunFailed
			r.Error = d.Error
			raiseTotals(r, d.Records, d.Bytes, d.Resources)
		})

	case events.RunPartialEvent:
		return m.terminal(ctx, f, seq, "partial", false, d.Resources, func(r *filament.RunState) {
			r.Status = filament.RunPartial
			r.Error = d.Error
			raiseTotals(r, d.Records, d.Bytes, d.Resources)
		})

	case events.RunCanceledEvent:
		return m.terminal(ctx, f, seq, "canceled", false, d.Resources, func(r *filament.RunState) {
			r.Status = filament.RunCanceled
			raiseTotals(r, d.Records, d.Bytes, d.Resources)
		})

	case events.RunPausedEvent:
		return m.terminal(ctx, f, seq, "paused", d.Committed, d.Resources, func(r *filament.RunState) {
			r.Status = filament.RunPaused
		})

	case events.ResourceStartedEvent:
		return m.mutate(ctx, env, func(r *filament.RunState) {
			rs := resourceRef(r, env.Resource)
			rs.Enabled = true
			if rs.Status == filament.RunRequested {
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
		m.flushResource(ctx, env.Tenant, env.Run, env.Resource)
		return nil

	case events.ResourceSchemaRejectedEvent:
		return m.mutate(ctx, env, func(r *filament.RunState) { resourceRef(r, env.Resource).Status = filament.ResourceSchemaRejected })
	case events.ResourceAwaitingReviewEvent:
		return m.mutate(ctx, env, func(r *filament.RunState) { resourceRef(r, env.Resource).Status = filament.ResourceAwaitingReview })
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

	case events.BatchConformedEvent:
		return m.applyConformed(ctx, env, d)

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
	if cp, persist := m.foldCursor(ctx, env, d.Checkpoint); cp != nil && persist {
		if err := m.saveCheckpoint(ctx, env.Tenant, env.Run, cp); err != nil {
			m.observeCheckpointFailure(ctx)
			if m.log != nil {
				m.log.Error("checkpoint persistence failed", err,
					filament.Field{Key: "event.name", Value: "tracker.checkpoint.persist_failed"},
					filament.Field{Key: "run_id", Value: string(env.Run)})
			}
		}
	}
	return nil
}

// applyConformed adds a batch's alteration counts to its resource, so the run
// reports what was changed to fit the sink. A bounded run's values are also
// counted here; a continuous run's worker counts its own.
func (m *Module) applyConformed(ctx context.Context, env events.Envelope, d events.BatchConformedEvent) error {
	var pipeline string
	var continuous bool
	if err := m.mutate(ctx, env, func(r *filament.RunState) {
		rs := resourceRef(r, env.Resource)
		for _, a := range d.Alterations {
			rs.AddConformed(a.Column, a.Rule, a.Action, a.Values, a.Repeated)
		}
		pipeline = r.Request.PipelineID
		continuous = r.Request.Options.Execution.Normalize() == filament.ExecutionContinuous
	}); err != nil {
		return err
	}
	if continuous {
		return nil
	}
	for _, a := range d.Alterations {
		m.mx.ValuesConformed(ctx, pipeline, env.Resource, a.Rule, a.Action, a.Values)
	}
	return nil
}

// terminal folds a run's terminal fact: first make its cursors durable, then
// apply the status mutation, stamp the finish time, and record run metrics.
func (m *Module) terminal(
	ctx context.Context,
	f events.Fact,
	seq uint64,
	status string,
	promoteCommitGated bool,
	totals []events.ResourceTotal,
	fn func(*filament.RunState),
) error {
	return m.terminalExcept(ctx, f, seq, status, "", promoteCommitGated, nil, totals, fn)
}

// terminalExcept is terminal that discards, rather than persists, the
// tentative cursors of the resources in skip. errorType classifies a failed
// run's failure.
func (m *Module) terminalExcept(
	ctx context.Context,
	f events.Fact,
	seq uint64,
	status, errorType string,
	promoteCommitGated bool,
	skip map[string]bool,
	totals []events.ResourceTotal,
	fn func(*filament.RunState),
) error {
	env := f.Envelope
	for resource := range skip {
		m.discardResource(env.Run, resource)
	}
	refused, err := m.flushRunFor(ctx, env.Tenant, env.Run, promoteCommitGated, checkpointReason(status))
	if err != nil {
		return err
	}
	// An outcome that commits a position, completion or a committed pause,
	// cannot stand on a retired stream. The cursors of a reaped run were
	// evicted when the reap folded, so the store may have refused nothing.
	retired := len(refused) != 0
	if !retired && promoteCommitGated {
		if retired, err = m.reapedOnRetiredStream(ctx, env.Tenant, env.Run); err != nil {
			return err
		}
	}
	var labels runLabels
	var recovered []events.ResourceTotal
	alreadyFailed := false
	var refusal string
	if err := m.mutate(ctx, env, func(r *filament.RunState) {
		alreadyFailed = r.Status == filament.RunFailed
		if alreadyFailed && seq != 0 && r.RefusedOutcomeSeq == seq {
			// Redelivery republishes the stored decision and its original error.
			retired = true
			refusal = r.Error
			return
		}
		fn(r)
		if retired {
			refuseOutcome(r, refused)
			r.RefusedOutcomeSeq = seq
			refusal = r.Error
		} else {
			r.RefusedOutcomeSeq = 0
		}
		for _, total := range totals {
			if len(total.Conformed) == 0 {
				continue
			}
			total.Conformed = mergeChanges(resourceRef(r, total.Resource), total.Conformed)
			recovered = append(recovered, total)
		}
		finishedAt(r, env.At)
		labels = labelsFor(r)
	}); err != nil {
		return err
	}
	for _, total := range recovered {
		for _, a := range total.Conformed {
			m.mx.ValuesConformed(ctx, labels.pipeline, total.Resource, a.Rule, a.Action, a.Values)
		}
	}
	switch {
	case !retired:
		m.observeRun(ctx, env, status, errorType, labels)
	case !alreadyFailed:
		m.observeRun(ctx, env, "failed", telemetry.ErrorTypeWorkerLost, labels)
	default:
		// The run's first terminal fold, the reap, already counted it failed.
	}
	keepHold := unprovenReap(f.Data)
	m.evictRun(env.Run, keepHold)
	if !keepHold {
		if err := m.clearReapHold(ctx, env); err != nil {
			return err
		}
	}
	if retired {
		return m.publishRefusal(ctx, f, refusal)
	}
	return nil
}

// reapedOnRetiredStream reports whether a run that already failed, as a reaped
// run has, reads a replication stream that has since been retired. A
// run that ended any other way keeps its outcome: a completion redelivered
// after its pipeline was deleted must not turn failed.
func (m *Module) reapedOnRetiredStream(ctx context.Context, tenant filament.TenantID, run filament.RunID) (bool, error) {
	streams, ok := m.ds.(streamLoader)
	if !ok {
		return false, nil
	}
	state, err := m.ds.LoadRun(ctx, tenant, run)
	if errors.Is(err, filament.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if state.Status != filament.RunFailed {
		return false, nil
	}
	ref := state.Request.ReplicationStream
	if ref == nil || ref.ID == "" {
		return false, nil
	}
	stream, err := streams.LoadReplicationStream(ctx, ref.ID)
	if errors.Is(err, filament.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return stream.Tenant == tenant && stream.Status == filament.ReplicationStreamRetired, nil
}

// beforeFold drops a stale outcome, and records an unproven reap before it
// folds, so the run's stream is held from the moment the run turns failed.
func (m *Module) beforeFold(ctx context.Context, f events.Fact) (skip bool, err error) {
	if stale, err := m.staleOutcome(ctx, f); err != nil || stale {
		return stale, err
	}
	if !unprovenReap(f.Data) {
		if _, terminal := terminalFactStatus(f.Data); terminal {
			// The run's own outcome folds its accumulators and evicts them.
			m.expireRunHold(f.Run)
		}
		return false, nil
	}
	state, err := m.ds.LoadRun(ctx, f.Tenant, f.Run)
	if errors.Is(err, filament.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The reaper read the run before it ended. A reap that reaches a run its
	// worker has since ended is stale: it would replace the worker's outcome
	// and hold a stream that no worker will report on again.
	if workerReported(state.Status) {
		return true, nil
	}
	if store, ok := m.ds.(filament.RunReapEvidenceStore); ok {
		if err := store.SetRunReapedUnproven(ctx, f.Tenant, f.Run, true); err != nil {
			return false, err
		}
	}
	// A CDC cursor is saved only when the run commits, so the reap's fold
	// saves none. Keep it for the worker's outcome to promote.
	m.mu.Lock()
	m.held[f.Run] = m.clock()
	m.mu.Unlock()
	return false, nil
}

// heldRetention bounds how long the accumulators of a run reaped without proof
// wait for its worker to report. The stored hold on the stream lasts until the
// worker reports its outcome, regardless of the in-memory checkpoint retention.
const heldRetention = 24 * time.Hour

// expireRunHold checks the deadline before a terminal fold can use the cursors.
func (m *Module) expireRunHold(run filament.RunID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireHoldLocked(run, m.clock())
}

func (m *Module) expireHeld() {
	m.foldMu.Lock()
	defer m.foldMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock()
	for run := range m.held {
		m.expireHoldLocked(run, now)
	}
}

func (m *Module) expireHoldLocked(run filament.RunID, now time.Time) {
	if since, ok := m.held[run]; ok && now.Sub(since) >= heldRetention {
		delete(m.held, run)
		m.evictCheckpointsLocked(run)
	}
}

// clearReapHold ends an unproven reap's hold on the run's stream once the run's
// own outcome has folded, checkpoint promotion included. The worker that
// sends one has finished the run, and any position it saved is durable before
// the stream can be given up.
func (m *Module) clearReapHold(ctx context.Context, env events.Envelope) error {
	store, ok := m.ds.(filament.RunReapEvidenceStore)
	if !ok {
		return nil
	}
	return store.SetRunReapedUnproven(ctx, env.Tenant, env.Run, false)
}

// unprovenReap reports whether data is the reaper's failure of a run whose
// worker no dispatcher could prove stopped.
func unprovenReap(data any) bool {
	d, ok := data.(events.RunFailedEvent)
	return ok && d.Unproven
}

// workerReported reports whether a run has left the running states, by its
// worker's outcome or a command, so a reaper that saw it running is out of
// date.
func workerReported(status filament.RunStatus) bool {
	switch status {
	case filament.RunCompleted, filament.RunFailed, filament.RunCanceled, filament.RunPaused, filament.RunPartial:
		return true
	}
	return false
}

// publishRefusal tells a client tailing the run that the tracker folded its
// late outcome as failed. It reuses the outcome's envelope, so a fold
// redelivered after the publish repeats the same message.
func (m *Module) publishRefusal(ctx context.Context, outcome events.Fact, refusal string) error {
	if m.bus == nil {
		return nil
	}
	if err := events.Emit(ctx, m.bus, events.RunOutcomeRefused, outcome.Envelope, events.RunOutcomeRefusedEvent{Outcome: outcome.Name, Error: refusal}); err != nil {
		return fmt.Errorf("tracker: publish %s for run %q: %w", events.RunOutcomeRefused.Name(), outcome.Run, err)
	}
	return nil
}

// streamLoader is the part of filament.ReplicationStreamStore the tracker reads.
type streamLoader interface {
	LoadReplicationStream(ctx context.Context, id string) (filament.ReplicationStream, error)
}

// refuseOutcome fails a run that committed a position on a retired
// replication stream. A stream is retired only once no run that may execute
// holds it, so this is a run the reaper failed while its worker was still
// executing, which then finished. Its rows may be in the sink, but no later
// run resumes from them, so the run cannot report completed or paused, and a
// paused run must not be resumed onto a stream that is gone. refused names the
// resources whose position the store turned down.
func refuseOutcome(r *filament.RunState, refused []string) {
	r.Status = filament.RunFailed
	r.Error = "replication stream retired before the run's position was saved; the next run starts a new stream"
	if len(refused) != 0 {
		r.Error = fmt.Sprintf("replication stream retired before the position for %s was saved; the next run starts a new stream",
			strings.Join(refused, ", "))
	}
	for _, name := range refused {
		rs := resourceRef(r, name)
		rs.Status = filament.RunFailed
		rs.Error = r.Error
	}
}

// evictRun drops the run's accumulator entries once it is terminal, so the
// maps don't grow with every run the process ever tracked.
func (m *Module) evictRun(run filament.RunID, keepHold bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !keepHold {
		delete(m.held, run)
		m.evictCheckpointsLocked(run)
	}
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

// evictCheckpointsLocked drops cursors and checkpoint bookkeeping under m.mu.
// The periodic sweep leaves any newer pending batch totals to the fact pump.
func (m *Module) evictCheckpointsLocked(run filament.RunID) {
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
	for key := range m.boundary {
		if key.run == run {
			delete(m.boundary, key)
		}
	}
	delete(m.every, run)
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
func (m *Module) foldCursor(ctx context.Context, env events.Envelope, cp *filament.CheckpointData) (filament.Checkpoint, bool) {
	if cp == nil {
		return nil, false
	}
	delta := checkpoint.DecodeDelta(cp)
	switch delta.Kind {
	case checkpoint.DeltaCoarse:
		return m.foldBitmap(ctx, env, delta.Part, delta.Ack, delta.Want, delta.HasWant)
	case checkpoint.DeltaStream:
		return m.foldStream(ctx, env, cp)
	case checkpoint.DeltaUnknown:
		return nil, false
	}
	key := ckKey{env.Run, env.Resource}

	m.mu.Lock()
	base, ok := m.cp[key]
	if !ok {
		base = m.loadCheckpoint(ctx, env.Tenant, env.Run, env.Resource) // recover layout after a restart
		m.cp[key] = base
	}
	merged := checkpoint.MergeShardDelta(base, cp)
	if merged == nil {
		m.mu.Unlock()
		return nil, false
	}
	m.cp[key] = merged
	m.since[key]++
	persist := checkpoint.RequiresReplay(merged) || m.since[key] >= m.cadence(ctx, env.Tenant, env.Run)
	if persist {
		m.since[key] = 0
	}
	m.mu.Unlock()
	return merged, persist
}

// foldStream folds a change-stream position delta: the newer position (guarded by the
// per-run seq, since concurrent writers can publish batch facts out of order) replaces
// the resource's cursor wholesale — a stream cursor has no shard layout to merge into.
func (m *Module) foldStream(ctx context.Context, env events.Envelope, cp *filament.CheckpointData) (filament.Checkpoint, bool) {
	key := ckKey{env.Run, env.Resource}

	m.mu.Lock()
	base, ok := m.cp[key]
	if !ok {
		base = m.loadCheckpoint(ctx, env.Tenant, env.Run, env.Resource) // recover position after a restart
		m.cp[key] = base
	}
	merged := checkpoint.MergeStream(base, cp)
	if merged == nil {
		m.mu.Unlock()
		return nil, false
	}
	m.cp[key] = merged
	m.since[key]++
	persist := m.since[key] >= m.cadence(ctx, env.Tenant, env.Run)
	if persist {
		m.since[key] = 0
	}
	m.mu.Unlock()
	return merged, persist
}

// foldBitmap accumulates a bitmap shard's write acks against its expected total and, when
// the part is fully written, flips its Done flag in the resource checkpoint and persists.
// Returns (nil, false) for a plain ack or before completion. Order-independent of whether
// the want marker or the acks land first, so it is correct under parallel writers.
func (m *Module) foldBitmap(ctx context.Context, env events.Envelope, part, ack, want int, hasWant bool) (filament.Checkpoint, bool) {
	key := ckKey{env.Run, env.Resource}

	m.mu.Lock()
	defer m.mu.Unlock()

	base, ok := m.cp[key]
	if !ok {
		base = m.loadCheckpoint(ctx, env.Tenant, env.Run, env.Resource) // recover layout after a restart
		m.cp[key] = base
	}
	acct, ok := m.bm[key]
	if !ok {
		acct = newBmAccount()
		m.bm[key] = acct
	}
	acct.acked[part] += ack
	if hasWant {
		acct.want[part] = want
		acct.wantSet[part] = true
	}
	if !acct.wantSet[part] || acct.acked[part] < acct.want[part] {
		return nil, false // shard not fully written yet
	}

	ks, ok := checkpoint.ParseKeyset(base)
	if !ok || part < 0 || part >= len(ks.Shards) || ks.Shards[part].Done {
		return nil, false // layout not seeded yet, or already complete
	}
	ks.Shards[part].Done = true
	merged := ks.ToCheckpoint(base.Resource())
	m.cp[key] = merged
	return merged, true // a completed shard is durable progress — persist immediately
}

// flushResource flushes apply-durable progress at resource completion. A
// commit-gated cursor remains tentative until the completed run fact proves
// that sink Commit succeeded.
func (m *Module) flushResource(ctx context.Context, tenant filament.TenantID, run filament.RunID, resource string) {
	key := ckKey{run, resource}
	m.mu.Lock()
	cp := m.cp[key]
	if cp == nil {
		cp = m.loadCheckpoint(ctx, tenant, run, resource)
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
		}
	}
}

// flushRunFor persists every accumulated cursor for the run. Incremental and CDC
// cursors become durable only after a terminal fact proves the worker reached a
// committed pause/completion boundary; other cursor modes retain their existing
// attempt-local resume behavior. It returns, sorted, the resources whose
// position the store refused because the run's replication stream was retired.
// Redelivering the fact cannot save those, so they are not errors.
func (m *Module) flushRunFor(ctx context.Context, tenant filament.TenantID, run filament.RunID, promoteCommitGated bool, reason checkpointReason) ([]string, error) {
	m.mu.Lock()
	pending := make(map[string]filament.Checkpoint)
	for key, cp := range m.cp {
		if key.run == run && cp != nil {
			pending[key.resource] = cp
		}
		if key.run == run {
			m.since[key] = 0
		}
	}
	m.mu.Unlock()
	persisted := 0
	failed := 0
	var failures []error
	var retired []string
	for resource, cp := range pending {
		wrote, err := m.persistCheckpoint(ctx, tenant, run, cp, promoteCommitGated, reason)
		if errors.Is(err, filament.ErrStreamRetired) {
			retired = append(retired, resource)
			if m.log != nil {
				m.log.Warn("position not saved; the run's replication stream was retired",
					filament.Field{Key: "event.name", Value: "tracker.checkpoint.stream_retired"},
					filament.Field{Key: "run_id", Value: string(run)},
					filament.Field{Key: "resource_name", Value: resource},
					filament.Field{Key: "error", Value: err.Error()})
			}
			continue
		}
		if err != nil {
			failed++
			failures = append(failures, fmt.Errorf("persist checkpoint for resource %q (%s): %w", resource, reason, err))
			m.observeCheckpointFailure(ctx)
		} else if wrote {
			persisted++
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
			filament.Field{Key: "deferred_checkpoints", Value: len(pending) - persisted - failed - len(retired)},
			filament.Field{Key: "failed_checkpoints", Value: failed},
			filament.Field{Key: "refused_checkpoints", Value: len(retired)},
		)
	}
	slices.Sort(retired)
	return retired, errors.Join(failures...)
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
	if boundary == filament.CheckpointAfterCommit && !promoteCommitGated {
		return false, nil
	}
	state, err := m.ds.LoadRun(ctx, tenant, run)
	if err != nil {
		return false, err
	}
	mode := filament.SourcePolicyForIngestion(filament.TypeFor(state.Request.IngestionTypes, cp.Resource())).Mode
	if mode == filament.ModeIncremental || mode == filament.ModeCDC {
		if !promoteCommitGated {
			return false, nil
		}
		if key, ok := state.Request.ResourceCheckpointKey(cp.Resource()); ok {
			if err := m.ds.SaveResourceCheckpoint(ctx, tenant, filament.ResourceCheckpointState{Key: key, Run: run, Checkpoint: cp}); err != nil {
				return false, err
			}
			m.logCheckpointPersisted(run, cp, mode, "pipeline", reason)
			return true, nil
		}
	}
	if err := m.ds.SaveCheckpoint(ctx, tenant, run, cp); err != nil {
		return false, err
	}
	m.logCheckpointPersisted(run, cp, mode, "run", reason)
	return true, nil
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

// loadCheckpoint returns the persisted cursor for (run, resource) or nil.
func (m *Module) loadCheckpoint(ctx context.Context, tenant filament.TenantID, run filament.RunID, resource string) filament.Checkpoint {
	if cp, err := m.ds.LoadCheckpoint(ctx, tenant, run, resource); err == nil && checkpoint.RequiresReplay(cp) {
		return cp
	}

	if state, err := m.ds.LoadRun(ctx, tenant, run); err == nil {
		mode := filament.SourcePolicyForIngestion(filament.TypeFor(state.Request.IngestionTypes, resource)).Mode
		if mode == filament.ModeIncremental || mode == filament.ModeCDC {
			if key, ok := state.Request.ResourceCheckpointKey(resource); ok {
				stored, err := m.ds.LoadResourceCheckpoint(ctx, tenant, key)
				if err == nil {
					return stored.Checkpoint
				}
				return nil
			}
		}
	}
	cp, err := m.ds.LoadCheckpoint(ctx, tenant, run, resource)
	if err != nil {
		return nil
	}
	return cp
}

// mutate loads the run, applies fn, and saves it back — the read-modify-write
// every fold shares. The run is created on first sight (a fact may arrive before
// any prior state exists). Loading the full state first preserves fields this
// fact doesn't touch (notably the original Request). The tracker's single pump
// goroutine serializes these, so no row is lost to a concurrent fold.
func (m *Module) mutate(ctx context.Context, env events.Envelope, fn func(*filament.RunState)) error {
	return m.mutateProgress(ctx, env, 0, fn)
}

func (m *Module) mutateProgress(ctx context.Context, env events.Envelope, seq uint64, fn func(*filament.RunState)) error {
	r, err := m.ds.LoadRun(ctx, env.Tenant, env.Run)
	if errors.Is(err, filament.ErrNotFound) {
		r = filament.RunState{Run: env.Run, Tenant: env.Tenant}
	} else if err != nil {
		return err
	}
	fn(&r)
	if store, ok := m.ds.(filament.RunProgressStore); ok && seq != 0 {
		return store.SaveRunProgress(ctx, r, seq)
	}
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
