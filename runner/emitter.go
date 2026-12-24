package runner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/oauth"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/schema"
	"github.com/galaxy-io/filament/telemetry"
	"github.com/galaxy-io/filament/transform"
)

// emitter is the per-run fact publisher. It owns the run's monotonic sequence
// (shared with the pipeline via next) and tallies run- and per-resource totals
// from the batch.written facts it sees, so it can stamp resource.completed and
// run.completed facts with authoritative counts.
type emitter struct {
	ctx    context.Context
	bus    eventbus.Bus
	log    filament.Logger
	span   filament.Span
	tenant filament.TenantID
	run    filament.RunID

	mx       *telemetry.Set
	pipeline string

	prepareMu sync.Mutex
	prepared  map[string]bool
	seq       atomic.Uint64

	mu         sync.Mutex
	runRecords int64
	runBytes   int64
	res        map[string]*tally
	// latestStream is the newest stream checkpoint seen per resource, merged
	// from batch.written; it is what the run asks the source to acknowledge.
	latestStream        map[string]filament.Checkpoint
	rowQuarantine       []events.RowQuarantineSummary
	committedQuarantine []events.RowQuarantineSummary
	quarantineSummary   filament.RowQuarantineSummarySink
	initialQuarantine   []events.RowQuarantineSummary
	durableQuarantine   []events.RowQuarantineSummary
}

type tally struct {
	changes filament.ResourceState
	records int64
	bytes   int64
}

func newEmitter(ctx context.Context, bus eventbus.Bus, log filament.Logger, tenant filament.TenantID, run filament.RunID) *emitter {
	return &emitter{
		ctx: ctx, bus: bus, log: log, tenant: tenant, run: run,
		res: map[string]*tally{}, latestStream: map[string]filament.Checkpoint{},
	}
}

// seedProgress carries durable progress from a prior paused attempt into this
// attempt's terminal totals. Checkpoint-free resumes reset these counters in the
// datastore, so they naturally start from zero.
func (e *emitter) seedProgress(state filament.RunState) {
	e.mu.Lock()
	e.runRecords = state.Records
	e.runBytes = state.Bytes
	e.committedQuarantine = slices.Clone(state.Quarantined)
	progressedResources := 0
	for _, resource := range state.Resources {
		if resource.Records == 0 && resource.Bytes == 0 && len(resource.Conformed) == 0 {
			continue
		}
		e.res[resource.Resource] = &tally{records: resource.Records, bytes: resource.Bytes, changes: filament.ResourceState{Conformed: slices.Clone(resource.Conformed)}}
		progressedResources++
	}
	e.mu.Unlock()
	if e.log != nil && (state.Records > 0 || state.Bytes > 0) {
		e.log.Debug("run progress restored",
			filament.Field{Key: "event.name", Value: "runner.progress.restored"},
			filament.Field{Key: "records", Value: state.Records},
			filament.Field{Key: "bytes", Value: state.Bytes},
			filament.Field{Key: "progressed_resources", Value: progressedResources},
		)
	}
}

// measure counts the run's records on mx, under pipeline. It is for a
// continuous run alone: the control plane counts a bounded run's records from
// the facts it publishes, and would count them twice.
func (e *emitter) measure(mx *telemetry.Set, pipelineID string) {
	e.mx, e.pipeline = mx, pipelineID
}

// next returns the run's next fact sequence. Shared with the pipeline so run
// lifecycle facts and pipeline facts never collide on (tenant, run, seq).
func (e *emitter) next() uint64 { return e.seq.Add(1) }

// terminalPublishWait bounds how long ending facts may publish after the run
// context is cancelled, so shutdown cannot hang on a dead bus. It is longer
// than a transport's publish retry window (a minute on NATS) so the run's
// obituary outlasts a broker restart instead of stranding the row until the
// reaper fails it.
const terminalPublishWait = 90 * time.Second

// finish detaches the emitter from run cancellation so ending facts — resource
// terminals and the run obituary — publish even while the host is shutting
// down. Call once extraction has stopped (no concurrent pipeline publishes);
// the returned cancel releases the grace timer.
func (e *emitter) finish() context.CancelFunc {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(e.ctx), terminalPublishWait)
	e.ctx = ctx
	return cancel
}

// publish ships an already-stamped fact (the pipeline stamps its own) and tallies
// run- and resource-level totals from batch writes. Publishing uses the run
// context, so mid-run facts stop when the run is cancelled; ending facts survive
// cancellation because RunOne detaches the emitter first (see finish). Safe to
// call concurrently — the pipeline's writer goroutine publishes batch facts
// while the run goroutine publishes lifecycle facts.
//
// The transport error is returned for the one fact that gates execution,
// run.started; every other caller treats publishing as best-effort.
func (e *emitter) publish(f events.Fact) error {
	// Tally before publication. The next snapshot and the terminal fact
	// repair a missing batch event without adding a replayed delta twice.
	if d, ok := f.Data.(events.BatchConformedEvent); ok {
		e.mu.Lock()
		t := e.res[f.Resource]
		if t == nil {
			t = &tally{}
			e.res[f.Resource] = t
		}
		for _, a := range d.Alterations {
			t.changes.AddConformed(a.Column, a.Rule, a.Action, a.Values, a.Repeated)
		}
		d.Totals = slices.Clone(t.changes.Conformed)
		f.Data = d
		e.mu.Unlock()
	}
	if d, ok := f.Data.(events.BatchWrittenEvent); ok {
		e.mu.Lock()
		e.runRecords += d.Records
		e.runBytes += d.Bytes
		t := e.res[f.Resource]
		if t == nil {
			t = &tally{}
			e.res[f.Resource] = t
		}
		t.records += d.Records
		t.bytes += d.Bytes
		if d.Checkpoint != nil {
			if _, _, ok := checkpoint.ParseStream(d.Checkpoint); ok {
				e.latestStream[f.Resource] = checkpoint.MergeStream(e.latestStream[f.Resource], d.Checkpoint)
			}
		}
		e.mu.Unlock()
	}
	if err := events.Publish(e.ctx, e.bus, f); err != nil {
		if e.log != nil {
			e.log.Error("run fact publish failed", err,
				filament.Field{Key: "event.name", Value: "runner.fact.publish_failed"},
				filament.Field{Key: "fact_name", Value: f.Name},
				filament.Field{Key: "resource", Value: f.Resource})
		}
		return err
	}
	if e.log != nil {
		records, bytes, errMsg, hasProgress := factProgress(f)
		fields := []filament.Field{{Key: "event.name", Value: f.Name}}
		if f.Resource != "" {
			fields = append(fields, filament.Field{Key: "resource", Value: f.Resource})
		}
		if hasProgress {
			fields = append(fields,
				filament.Field{Key: "records", Value: records},
				filament.Field{Key: "bytes", Value: bytes})
		}
		if errMsg != "" {
			fields = append(fields, filament.Field{Key: "error", Value: errMsg})
		}
		e.logPublishedFact(f, fields)
	}
	e.observe(f)
	return nil
}

// observe counts what a published fact says about a measured run's records:
// those read, those written and those rejected.
func (e *emitter) observe(f events.Fact) {
	switch d := f.Data.(type) {
	case events.BatchBufferedEvent:
		e.mx.RecordsRead(e.ctx, e.pipeline, f.Resource, d.Records)
	case events.BatchWrittenEvent:
		e.mx.BatchWritten(e.ctx, e.pipeline, f.Resource, d.Records, d.Bytes)
	case events.BatchRejectedEvent:
		e.mx.RecordsRejected(e.ctx, e.pipeline, f.Resource, d.ErrorType, d.Records)
	case events.BatchConformedEvent:
		for _, a := range d.Alterations {
			e.mx.ValuesConformed(e.ctx, e.pipeline, f.Resource, a.Rule, a.Action, a.Values)
		}
	}
}

func (e *emitter) logPublishedFact(f events.Fact, fields []filament.Field) {
	switch f.Data.(type) {
	case events.RunStartedEvent:
		e.log.Info("run started", fields...)
	case events.RunCompletedEvent:
		e.log.Info("run completed", fields...)
	case events.RunPausedEvent:
		e.log.Info("run paused", fields...)
	case events.RunCanceledEvent:
		e.log.Info("run canceled", fields...)
	case events.RunFailedEvent, events.RunPartialEvent:
		// fail and partial log the original error once before publishing.
	case events.RetryExhaustedEvent:
		e.log.Warn("source retries exhausted", fields...)
	case events.BatchBufferedEvent, events.BatchWrittenEvent, events.IntegrityVerifiedEvent,
		events.EncodedIntegrityVerifiedEvent, events.PageFetchedEvent:
		e.log.Trace("run progress fact published", fields...)
	default:
		e.log.Debug("run fact published", fields...)
	}
}

// streamCheckpoints returns a copy of the newest stream checkpoint per resource.
func (e *emitter) streamCheckpoints() map[string]filament.Checkpoint {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]filament.Checkpoint, len(e.latestStream))
	for resource, cp := range e.latestStream {
		out[resource] = cp
	}
	return out
}

// factProgress flattens a typed payload's progress counters and error for logging.
func factProgress(f events.Fact) (records, bytes int64, errMsg string, hasProgress bool) {
	switch d := f.Data.(type) {
	case events.BatchBufferedEvent:
		return d.Records, d.Bytes, "", true
	case events.BatchWrittenEvent:
		return d.Records, d.Bytes, "", true
	case events.PageFetchedEvent:
		return d.Records, d.Bytes, "", true
	case events.ResourceCompletedEvent:
		return d.Records, d.Bytes, "", true
	case events.RunCompletedEvent:
		return d.Records, d.Bytes, "", true
	case events.ResourceFailedEvent:
		return 0, 0, d.Error, false
	case events.RunFailedEvent:
		return 0, 0, d.Error, false
	case events.StreamAttemptEndedEvent:
		return 0, 0, d.Error, false
	case events.RunPartialEvent:
		return 0, 0, d.Error, false
	case events.RetryExhaustedEvent:
		return 0, 0, d.Error, false
	default:
		return 0, 0, "", false
	}
}

// emit stamps and publishes a run-originated fact for a run or resource.
// (A free function: Go methods cannot take type parameters.)
// publishCommitBytes reports the bytes a sink wrote during Commit that no
// receipt carried, as one zero-row batch.written fact per resource, so run and
// resource totals, tracked progress, and byte metrics include them.
func publishCommitBytes(e *emitter, sink filament.Sink) {
	reporter, ok := sink.(filament.CommitBytesReporter)
	if e == nil || !ok {
		return
	}
	committed := reporter.CommitBytes()
	for _, resource := range slices.Sorted(maps.Keys(committed)) {
		if n := committed[resource]; n > 0 {
			emit(e, events.BatchWritten, resource, events.BatchWrittenEvent{Bytes: n})
		}
	}
}

func emit[T any](e *emitter, t events.EventType[T], resource string, data T) {
	_ = emitAt(e, t, resource, time.Now(), data)
}

func emitAt[T any](e *emitter, t events.EventType[T], resource string, at time.Time, data T) error {
	return e.publish(events.NewFact(t, events.Envelope{
		Tenant:   e.tenant,
		Run:      e.run,
		Resource: resource,
		Seq:      e.next(),
		At:       at,
	}, data))
}

// sourceObserver translates bus-neutral source progress into run-stamped typed
// facts. Sources never receive the bus, tenant, run, or sequence allocator.
func sourceObserver(e *emitter) filament.SourceObserver {
	return func(progress filament.SourceProgress) {
		switch progress.Kind {
		case filament.SourceProgressExportJobCreated:
			emit(e, events.ExportJobCreated, progress.Resource, events.ExportJobCreatedEvent(progress.ExportJob))
		case filament.SourceProgressExportJobPolled:
			emit(e, events.ExportJobPolled, progress.Resource, events.ExportJobPolledEvent(progress.ExportJob))
		case filament.SourceProgressExportJobReady:
			emit(e, events.ExportJobReady, progress.Resource, events.ExportJobReadyEvent(progress.ExportJob))
		case filament.SourceProgressPageFetched:
			emit(e, events.PageFetched, progress.Resource, events.PageFetchedEvent{
				Records: progress.Records,
				Bytes:   progress.Bytes,
				URI:     progress.URI,
			})
		case filament.SourceProgressFanOutStarted:
			emit(e, events.FanOutStarted, progress.Resource, events.FanOutStartedEvent{
				ParentsTotal: progress.ParentsTotal,
			})
		case filament.SourceProgressWatermarkAdvanced:
			emit(e, events.WatermarkAdvanced, progress.Resource, events.WatermarkAdvancedEvent{
				Checkpoint: progress.Checkpoint,
			})
		case filament.SourceProgressRateLimited:
			emit(e, events.RateLimited, progress.Resource, events.RateLimitedEvent{
				RetryAfter: progress.RetryAfter,
			})
		case filament.SourceProgressRetryExhausted:
			emit(e, events.RetryExhausted, progress.Resource, events.RetryExhaustedEvent{
				Error: progress.Error,
			})
		default:
			if e.log != nil {
				e.log.Warn("unmapped source progress",
					filament.Field{Key: "event.name", Value: "runner.source_progress.unmapped"},
					filament.Field{Key: "kind", Value: progress.Kind},
					filament.Field{Key: "resource", Value: progress.Resource},
				)
			}
		}
	}
}

// failed publishes the run's failure terminals — per-resource obituaries, then
// run.partial (resumable) or run.failed — on a context detached from run
// cancellation, so the obituary outlives the death and the row never strands
// in RunRunning. The emitter owns the detach: callers never sequence it.
func (e *emitter) failed(err error, resources []string, resumable bool) {
	defer e.finish()()
	e.schemaBlocked(err)
	for _, res := range resources {
		emit(e, events.ResourceFailed, res, events.ResourceFailedEvent{Error: err.Error()})
	}
	if resumable {
		e.partial(err)
		return
	}
	e.fail(err)
}

// failedAt is failed for a run that died on one resource before extraction:
// that resource carries the cause, the rest are marked aborted on its account,
// and the run fails. Every announced resource still gets its terminal.
func (e *emitter) failedAt(err error, resource string, resources []string, unopened planningFailures) {
	defer e.finish()()
	aborted := fmt.Sprintf("aborted: resource %q failed", resource)
	for _, res := range resources {
		message := aborted
		if q, ok := unopened[res]; ok {
			message = q.Err.Error()
		} else if res == resource {
			if schema.Held(err) {
				e.reviewHold(res, err)
				continue
			}
			message = err.Error()
		}
		emit(e, events.ResourceFailed, res, events.ResourceFailedEvent{Error: message})
	}
	e.fail(err)
}

// dropResource removes an aborted resource's tallies from the run totals. Its
// batch facts stay published for diagnostics; its rows never committed.
func (e *emitter) dropResource(resource string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if t := e.res[resource]; t != nil {
		e.runRecords -= t.records
		e.runBytes -= t.bytes
		if len(t.changes.Conformed) == 0 {
			delete(e.res, resource)
		} else {
			t.records, t.bytes = 0, 0
		}
	}
	delete(e.latestStream, resource)
}

func (e *emitter) readQuarantine(ctx context.Context) ([]events.RowQuarantineSummary, error) {
	var err error
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
			}
		}
		readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var totals []events.RowQuarantineSummary
		totals, err = e.quarantineSummary.SummarizeQuarantine(readCtx, e.run)
		cancel()
		if err == nil {
			return append([]events.RowQuarantineSummary{}, totals...), nil
		}
	}
	return nil, err
}

// reconcileQuarantine refreshes apply-durable counts for a terminal or pause
// event. A failed read uses the opening snapshot and committed insert receipts.
func (e *emitter) reconcileQuarantine(ctx context.Context) {
	if e.quarantineSummary == nil {
		return
	}
	totals, err := e.readQuarantine(ctx)
	if err == nil {
		e.durableQuarantine = totals
		return
	}
	if e.log != nil {
		e.log.Warn("using confirmed quarantine writes for run totals",
			filament.Field{Key: "event.name", Value: "runner.quarantine_summary_failed"},
			filament.Field{Key: "error", Value: err.Error()})
	}
	if e.initialQuarantine != nil {
		e.durableQuarantine = append([]events.RowQuarantineSummary{}, events.MergeRowQuarantine(e.initialQuarantine, e.rowQuarantine)...)
	}
}

func (e *emitter) quarantineReport() (total, delta []events.RowQuarantineSummary) {
	if e.quarantineSummary == nil {
		return events.MergeRowQuarantine(e.committedQuarantine, e.rowQuarantine), e.rowQuarantine
	}
	if e.initialQuarantine == nil {
		return e.durableQuarantine, events.RowQuarantineDelta(e.committedQuarantine, e.durableQuarantine)
	}
	// Previously unreported inserts are recovered from the opening snapshot.
	// This attempt's receipts count new inserts even when older rows were deleted.
	unreported := events.RowQuarantineDelta(e.committedQuarantine, e.initialQuarantine)
	return e.durableQuarantine, events.MergeRowQuarantine(unreported, e.rowQuarantine)
}

func (e *emitter) reviewHold(resource string, err error) {
	if schema.Rejected(err) {
		emit(e, events.ResourceSchemaRejected, resource, events.ResourceSchemaRejectedEvent{})
		return
	}
	emit(e, events.ResourceAwaitingReview, resource, events.ResourceAwaitingReviewEvent{})
}

// completedExcept is completed for a run that isolated resource failures: the
// healthy resources complete and run.completed names the failed ones. Their
// resource.failed facts were published before the sink committed. Call after
// Commit so the quarantine summary covers durable rows.
func (e *emitter) completedExcept(healthy []string, q map[string]pipeline.Quarantine) {
	failed, held := splitQuarantine(q)
	var pending, rejected []string
	for _, name := range held {
		if schema.Rejected(q[name].Err) {
			rejected = append(rejected, name)
		} else {
			pending = append(pending, name)
		}
	}
	defer e.finish()()
	for _, res := range healthy {
		e.confirmPrepared(res)
		records, bytes := e.resourceTally(res)
		emit(e, events.ResourceCompleted, res, events.ResourceCompletedEvent{Records: records, Bytes: bytes})
	}
	records, bytes := e.runTotals()
	total, delta := e.quarantineReport()
	emit(e, events.RunCompleted, "", events.RunCompletedEvent{
		Resources: e.changeTotals(), Records: records, Bytes: bytes,
		FailedResources: failed, PendingResources: pending, RejectedResources: rejected,
		Quarantined: total, QuarantineDelta: delta,
	})
}

// completed publishes the run's success terminals — per-resource completions
// with their tallies, then run.completed with the run totals — detached from
// run cancellation. Call only after the sink commit has returned, so commit
// time is charged to the run rather than the terminal-publish window.
func (e *emitter) completed(resources []string) {
	e.completedExcept(resources, nil)
}

func (e *emitter) controlled(signal controlSignal) bool {
	switch signal {
	case controlPause:
		e.paused(false)
		return true
	case controlCancel:
		e.canceled()
		return true
	default:
		return false
	}
}

func (e *emitter) paused(committed bool) {
	defer e.finish()()
	data := events.RunPausedEvent{Committed: committed, Resources: e.changeTotals(), Quarantined: e.committedQuarantine}
	if committed {
		data.Quarantined, data.QuarantineDelta = e.quarantineReport()
	}
	emit(e, events.RunPaused, "", data)
}

func (e *emitter) canceled() {
	defer e.finish()()
	records, bytes := e.runTotals()
	emit(e, events.RunCanceled, "", events.RunCanceledEvent{Records: records, Bytes: bytes, Resources: e.resourceTotals()})
}

func (e *emitter) fail(err error) {
	if e.span != nil {
		e.span.SetError(err)
	}
	if e.log != nil {
		e.log.Error("run failed", err,
			filament.Field{Key: "event.name", Value: "run.failed"})
	}
	records, bytes := e.runTotals()
	emit(e, events.RunFailed, "", events.RunFailedEvent{Error: err.Error(), ErrorType: errorType(err), Records: records, Bytes: bytes, Resources: e.resourceTotals()})
}

// errorType classifies a run's failure for the error.type attribute: by the
// sentinel it wraps, otherwise by the stage that marked it.
func errorType(err error) string {
	switch {
	case errors.Is(err, oauth.ErrReauthorizationRequired):
		return telemetry.ErrorTypeSourceAuth
	case errors.Is(err, schema.ErrBlocked):
		return telemetry.ErrorTypeSchemaMismatch
	case errors.Is(err, transform.ErrInvalid):
		return telemetry.ErrorTypeTransform
	default:
		return telemetry.ErrorType(err)
	}
}

func (e *emitter) partial(err error) {
	if e.span != nil {
		e.span.SetError(err)
	}
	if e.log != nil {
		e.log.Warn("run partial",
			filament.Field{Key: "event.name", Value: "run.partial"},
			filament.Field{Key: "error", Value: err.Error()})
	}
	e.reconcileQuarantine(e.ctx)
	records, bytes := e.runTotals()
	var total, delta []events.RowQuarantineSummary
	if e.quarantineSummary != nil {
		total, delta = e.quarantineReport()
	}
	emit(e, events.RunPartial, "", events.RunPartialEvent{
		Error: err.Error(), Records: records, Bytes: bytes, Resources: e.resourceTotals(),
		Quarantined: total, QuarantineDelta: delta,
	})
}

// resourceTally returns the accumulated counts for one resource.
func (e *emitter) resourceTally(name string) (records, bytes int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if t := e.res[name]; t != nil {
		return t.records, t.bytes
	}
	return 0, 0
}

// resourceTotals returns every tallied resource's counts, sorted by name, for
// a terminal fact to restore totals a restarted tracker lost.
func (e *emitter) resourceTotals() []events.ResourceTotal {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]events.ResourceTotal, 0, len(e.res))
	for name, t := range e.res {
		out = append(out, events.ResourceTotal{Resource: name, Records: t.records, Bytes: t.bytes, Conformed: slices.Clone(t.changes.Conformed)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Resource < out[j].Resource })
	return out
}

// runTotals returns the run's accumulated counts.
func (e *emitter) runTotals() (records, bytes int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runRecords, e.runBytes
}

// seenResources returns, sorted, the resources that produced at least one batch.
func (e *emitter) seenResources() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, 0, len(e.res))
	for name := range e.res {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// resolveResources picks the resource set to report lifecycle facts for: the
// explicitly requested set when known, else the set that actually produced data.
func resolveResources(requested, seen []string) []string {
	if len(requested) > 0 {
		return requested
	}
	return seen
}

// changeTotals limits successful and paused terminal reports to altered resources.
func (e *emitter) changeTotals() []events.ResourceTotal {
	return slices.DeleteFunc(e.resourceTotals(), func(t events.ResourceTotal) bool { return len(t.Conformed) == 0 })
}
