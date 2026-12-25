// Package runner executes one Filament ingestion run. It is the single
// implementation of the run sequence: resolve providers, open the sink, drive
// the pipeline, then commit or abort, publishing lifecycle facts throughout.
//
// Both dispatch backends call RunOne — the engine module runs it in-process,
// the worker binary runs it once per Job — so where a run executes is a
// deployment choice and never a behavioral one. State transitions are not
// written here; they are folded from the published facts by the tracker. The
// sole exception is the resumable cursor seed in resolveExtractor.
package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/events"
	oauthsecrets "github.com/galaxy-io/filament/oauth/secrets"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/telemetry"
	"github.com/galaxy-io/filament/transform"
)

// abortWait bounds sink cleanup after a failed run. Detached from run
// cancellation so shutdown still cleans staged data, bounded so a dead sink
// cannot stall it indefinitely.
const abortWait = 30 * time.Second

// Deps are the process-local dependencies needed to execute one run. Tracer is
// optional; a nil one skips span reporting.
type Deps struct {
	Bus         eventbus.Bus
	DataStore   filament.DataStore
	StreamStore filament.ContinuousRunStore
	Secrets     filament.Secrets
	Sources     filament.SourceRegistry
	Sinks       filament.SinkRegistry
	Log         filament.Logger
	Tracer      filament.Tracer
	// Metrics counts the records of a continuous run, which no control plane
	// counts; nil records nothing.
	Metrics *telemetry.Set
	// Functions backs alchemy steps; nil fails runs that use one.
	Functions     transform.FunctionService
	FunctionBatch pipeline.FunctionBatch
}

// SpecFromState builds the RunSpec to execute from a persisted run state.
func SpecFromState(s filament.RunState) filament.RunSpec {
	spec := s.ExecutionSpec()
	// Only a resume after a committed pause leaves records on a requested run.
	// The resume stamps RequestedAt, so a redelivered dispatch gets the same ID.
	if s.Status == filament.RunRequested && s.Records > 0 {
		name := string(s.Run) + "|" + s.RequestedAt.UTC().Format(time.RFC3339Nano)
		spec.ResumeWriteID = filament.RunID(uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String())
	}
	return spec
}

// ShouldRun reports whether a persisted run is this attempt's to execute. Only a
// freshly requested or resumable-partial run qualifies, so a redelivered trigger
// for a run already running or finished is a no-op rather than duplicated work.
// Each new CDC catch-up has its own run and resumes from the route checkpoint;
// a completed run must not be resurrected by a late trigger redelivery.
func ShouldRun(state filament.RunState) bool {
	switch state.Status {
	case filament.RunRequested, filament.RunPartial:
		return true
	default:
		return false
	}
}

// RunOne executes a single extraction end-to-end: resolve providers, open the
// sink, drive the pipeline with the source, then commit or abort. It publishes
// run.started first and exactly one terminal fact (run.completed | run.failed |
// run.partial | run.paused | run.canceled).
//
// A non-nil return means execution was not admitted (see admit). Once
// admitted, outcomes travel as terminal facts and RunOne returns nil.
//
//nolint:funlen,gocyclo // the run lifecycle reads best as one sequence
func RunOne(ctx context.Context, deps Deps, spec filament.RunSpec) error {
	if err := spec.Options.Execution.Validate(); err != nil {
		return err
	}
	// Reject conflicting supplied ownership before any execution side effects.
	if spec.StreamAttempt != nil {
		if err := spec.ValidateStreamAttempt(); err != nil {
			return err
		}
	}
	if spec.Options.Execution.Normalize() == filament.ExecutionContinuous {
		return filament.ErrContinuousDisabled
	}
	deps.Log = scopedRunLogger(deps.Log, spec)
	ctx, span, endSpan := startRunSpan(ctx, deps, spec)
	defer endSpan()

	em := newEmitter(ctx, deps.Bus, deps.Log, spec.Tenant, spec.Run)
	em.span = span
	extractCtx, control, err := prepareRunExecution(observeSchemaEvents(ctx, em), deps, spec, em)
	if err != nil {
		em.failed(telemetry.WithErrorType(telemetry.ErrorTypeInternal, err), nil, false)
		return nil
	}
	defer control.close()
	runStartedAt := startedAtFor(spec)
	if err := admit(em, runStartedAt); err != nil {
		return err
	}

	if err := ResolveConfigRefs(extractCtx, deps.Secrets, &spec); err != nil {
		if emitControlledIfStopped(extractCtx, err, control, em) {
			return nil
		}
		em.failed(err, nil, false)
		return nil
	}

	src, err := deps.Sources.Resolve(spec.Source.Connector)
	if err != nil {
		em.failed(telemetry.WithErrorType(telemetry.ErrorTypeSourceConfig, fmt.Errorf("resolve source %q: %w", spec.Source.Connector, err)), nil, false)
		return nil
	}
	if err := oauthsecrets.Bind(src, filament.NewConfig(spec.Source.Config), deps.Secrets, spec.Tenant, spec.Source.SecretRefs); err != nil {
		em.failed(telemetry.WithErrorType(telemetry.ErrorTypeSourceAuth, err), nil, false)
		return nil
	}
	if scoped, ok := src.(filament.TenantScoped); ok {
		scoped.UseTenant(spec.Tenant)
	}
	if user, ok := src.(transform.FunctionUser); ok {
		user.UseFunctions(deps.Functions)
	}
	if err := bindReplicationStream(extractCtx, deps.DataStore, src, &spec); err != nil {
		em.failed(telemetry.WithErrorType(telemetry.ErrorTypeSourceConfig, err), nil, false)
		return nil
	}
	if err := src.Configure(extractCtx, filament.NewConfig(spec.Source.Config)); err != nil {
		if emitControlledIfStopped(extractCtx, err, control, em) {
			return nil
		}
		em.failed(telemetry.WithErrorType(telemetry.ErrorTypeSourceConfig, fmt.Errorf("configure source %q: %w", spec.Source.Connector, err)), nil, false)
		return nil
	}
	defer teardownSource(ctx, deps.Log, src)
	if err := SelectColumns(src, spec.Columns); err != nil {
		em.failed(telemetry.WithErrorType(telemetry.ErrorTypeSourceConfig, err), nil, false)
		return nil
	}
	if err := SelectPartitions(src, spec.Partitions); err != nil {
		em.failed(telemetry.WithErrorType(telemetry.ErrorTypeSourceConfig, err), nil, false)
		return nil
	}
	plannedResources, err := PlanResources(extractCtx, src, spec.Resources, spec.Selectors)
	if err != nil {
		if emitControlledIfStopped(extractCtx, err, control, em) {
			return nil
		}
		em.failed(telemetry.WithErrorType(telemetry.ErrorTypeSourceRead, fmt.Errorf("plan resources: %w", err)), nil, false)
		return nil
	}
	spec.Resources = plannedResources

	snk, err := deps.Sinks.Resolve(spec.Sink.Connector)
	if err != nil {
		em.failed(fmt.Errorf("resolve sink %q: %w", spec.Sink.Connector, err), nil, false)
		return nil
	}
	emitPendingTables(em, spec)
	// Resource preparation is part of the run's visible work. Announce resources
	// before schema discovery and destination DDL so observers do not show an
	// active run with every resource still waiting during a slow sink startup.
	for _, res := range spec.Resources {
		emit(em, events.ResourceStarted, res, events.ResourceStartedEvent{})
	}

	unopened := planningFailures{}
	plan, schemas, err := unopened.ingestion(extractCtx, src, snk, spec)
	if err != nil {
		if emitControlledIfStopped(extractCtx, err, control, em) {
			return nil
		}
		failedWithCauses(em, err, plannedResources, unopened, false)
		return nil
	}
	quarantineLimit, err := rowQuarantineLimit(spec, snk, plan.RequiresCDC)
	if err != nil {
		failedWithCauses(em, telemetry.WithErrorType(telemetry.ErrorTypeSinkWrite, err), plannedResources, unopened, false)
		return nil
	}
	spec.WritePolicies = plan.WritePolicies
	spec.IngestionTypes = plan.IngestionTypes
	if plan.RequiresCDC && spec.ReplicationStream != nil && spec.ReplicationStream.ID != "" {
		replicationStreamStore, ok := deps.DataStore.(filament.ReplicationStreamStore)
		if !ok {
			em.failed(telemetry.WithErrorType(telemetry.ErrorTypeInternal, fmt.Errorf("datastore does not support replication stream %q", spec.ReplicationStream.ID)), nil, false)
			return nil
		}
		if _, err := replicationStreamStore.ReconcileReplicationStreamResources(
			extractCtx, spec.ReplicationStream.ID, spec.Tenant, spec.Resources, "snapshot",
		); err != nil {
			if emitControlledIfStopped(extractCtx, err, control, em) {
				return nil
			}
			em.failed(telemetry.WithErrorType(telemetry.ErrorTypeInternal, fmt.Errorf("reconcile replication stream resources: %w", err)), nil, false)
			return nil
		}
	}
	// Ordered reads (incremental cursors, CDC streams, checkpointed resume)
	// cannot shard: parallel writers apply batches out of order, so a keyset
	// cursor could persist behind rows already written.
	if incremental, checkpointed := partitionCheckpointing(spec); plan.RequiresCDC || len(incremental) > 0 || len(checkpointed) > 0 {
		spec.Options.SnapshotParallelism = 1
	}
	if len(unopened) > 0 {
		spec.Resources = healthyResources(plannedResources, unopened)
		if len(spec.Resources) == 0 {
			failedWithCauses(em, errEveryResourceFailed(unopened), plannedResources, unopened, false)
			return nil
		}
		spec.Resync = healthyResources(spec.Resync, unopened)
	}
	failPreparation := func(err error) { failedWithCauses(em, err, plannedResources, unopened, false) }
	sinkSpec, schemas, err := prepareSinkResources(extractCtx, src, snk, &spec, schemas)
	if err != nil {
		if emitControlledIfStopped(extractCtx, err, control, em) {
			return nil
		}
		failPreparation(fmt.Errorf("prepare sink resources: %w", err))
		return nil
	}
	defer func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), replicationCleanupWait)
		defer cancel()
		if err := snk.Close(c); err != nil && deps.Log != nil {
			deps.Log.Warn("close sink", filament.Field{Key: "error", Value: err.Error()})
		}
	}()
	if err := snk.Open(extractCtx, sinkSpec); err != nil {
		if emitControlledIfStopped(extractCtx, err, control, em) {
			return nil
		}
		failPreparation(telemetry.WithErrorType(telemetry.ErrorTypeSinkWrite, fmt.Errorf("open sink %q: %w", spec.Sink.Connector, err)))
		return nil
	}
	if quarantineLimit > 0 {
		em.quarantineSummary, _ = snk.(filament.RowQuarantineSummarySink)
		if em.quarantineSummary != nil {
			em.initialQuarantine, err = em.readQuarantine(extractCtx)
			if err != nil {
				if emitControlledIfStopped(extractCtx, err, control, em) {
					return nil
				}
				failPreparation(telemetry.WithErrorType(telemetry.ErrorTypeSinkWrite, fmt.Errorf("load row quarantine: %w", err)))
				return nil
			}
			// A run that ends before the final read reports the opening totals.
			em.durableQuarantine = slices.Clone(em.initialQuarantine)
		}
	}

	if err := snk.Begin(extractCtx); err != nil {
		if emitControlledIfStopped(extractCtx, err, control, em) {
			return nil
		}
		failPreparation(telemetry.WithErrorType(telemetry.ErrorTypeSinkWrite, fmt.Errorf("begin sink: %w", err)))
		return nil
	}

	// The transform definition is parsed once here and compiled per resource
	// twice: against the discovered schema for sink DDL, and again inside the
	// pipeline when each resource's first builder opens.
	var transformDef *transform.Definition
	var contracts transform.Contracts
	if spec.Transform != "" {
		if transformDef, err = transform.Parse([]byte(spec.Transform)); err != nil {
			abortSink(ctx, deps, snk)
			failPreparation(telemetry.WithErrorType(telemetry.ErrorTypeTransform, fmt.Errorf("transform: %w", err)))
			return nil
		}
		if contracts, err = resolveContracts(extractCtx, spec.Tenant, deps.Functions, transformDef, spec.Resources); err != nil {
			abortSink(ctx, deps, snk)
			failPreparation(telemetry.WithErrorType(telemetry.ErrorTypeTransform, fmt.Errorf("transform: %w", err)))
			return nil
		}
	}

	// A schema-aware sink needs typed DDL before any write. When the source can
	// supply per-resource schemas, ensure each one up front so a Schematized sink
	// (e.g. iceberg, postgres) creates/evolves its tables before extraction.
	conformance := conformanceFor(spec, src, snk)
	p := pipeline.New(pipeline.Config{
		Tenant:        spec.Tenant,
		Run:           spec.Run,
		Sink:          snk,
		Emit:          func(f events.Fact) { _ = em.publish(f) },
		NextSeq:       em.next,
		WritePolicies: spec.WritePolicies,
		Options:       spec.Options,
		Log:           deps.Log,
		Transform:     transformDef,
		Contracts:     contracts,
		Functions:     deps.Functions,
		FunctionBatch: deps.FunctionBatch,
		Audit: &pipeline.AuditConfig{
			RunStartedAt: runStartedAt,
			CDC:          plan.RequiresCDC,
			CDCAppend:    filament.IsCDCAppend(spec.IngestionTypes),
		},
		Failures:           failurePolicy(spec, plan, src, snk),
		Conformance:        conformance,
		RowQuarantineLimit: quarantineLimit,
	})

	// Keep the original selection for terminal facts and isolate failed
	// destinations from DDL, cursor resets and extraction.
	for _, name := range pipeline.QuarantinedResources(unopened) {
		if err := p.FailPreparation(name, unopened[name].Err); err != nil {
			abortSink(ctx, deps, snk)
			failPreparation(err)
			return nil
		}
	}
	readSpec := spec
	if err := ensureSchemas(extractCtx, em, snk, &readSpec, schemas, transformDef, contracts, conformance, p); err != nil {
		abortSink(ctx, deps, snk)
		if emitControlledIfStopped(extractCtx, err, control, em) {
			return nil
		}
		err = telemetry.WithErrorType(telemetry.ErrorTypeSchemaMismatch, fmt.Errorf("ensure schema: %w", err))
		if q := p.Quarantined(); len(q) > len(unopened) {
			if failed, pending := splitQuarantine(q); len(failed) == 0 && allQuarantined(plannedResources, q) {
				for _, res := range pending {
					em.reviewHold(res, q[res].Err)
				}
				em.completedExcept(nil, q)
				return nil
			}
			failedWithCauses(em, err, plannedResources, q, false)
			return nil
		}
		var re *resourceError
		if errors.As(err, &re) {
			em.failedAt(err, re.resource, plannedResources, unopened)
			return nil
		}
		failPreparation(err)
		return nil
	}

	// Wait until the sink is ready before resetting an existing cursor.
	if err := resetResyncCheckpoints(extractCtx, deps.DataStore, readSpec); err != nil {
		abortSink(ctx, deps, snk)
		if emitControlledIfStopped(extractCtx, err, control, em) {
			return nil
		}
		failedWithCauses(em, telemetry.WithErrorType(telemetry.ErrorTypeInternal, err), plannedResources, p.Quarantined(), false)
		return nil
	}

	extractor, err := resolveExtractor(extractCtx, deps.DataStore, src, readSpec, plan, deps.Log)
	if err != nil {
		abortSink(ctx, deps, snk)
		if emitControlledIfStopped(extractCtx, err, control, em) {
			return nil
		}
		failedWithCauses(em, telemetry.WithErrorType(telemetry.ErrorTypeSourceRead, err), plannedResources, p.Quarantined(), false)
		return nil
	}
	// Everything already in the checkpoint store is durable, so release stream
	// retention up to it now; this repeats any acknowledgement the previous
	// run could not complete.
	acknowledgeDurableChanges(ctx, deps, spec, src, nil)

	p.SetSourceCheckpoints(extractor.checkpoints)
	p.Start(ctx)

	// Extract on its own goroutine so the writer can apply backpressure through
	// the inlet. CloseIngest after Extract returns flushes the builders; Wait then
	// blocks until the writer finishes. A panicking source is contained here.
	extractErrCh := make(chan error, 1)
	go func() {
		err := safeCall(func() error {
			return extractor.extract(extractCtx, p.Records(), filament.ExtractOpts{
				Resources:   readSpec.Resources,
				Selectors:   spec.Selectors,
				Parallelism: spec.Options.SnapshotParallelism,
				Observe:     sourceObserver(em),
			})
		})
		p.CloseIngest(err)
		extractErrCh <- err
	}()

	waitErr := p.Wait()
	extractErr := <-extractErrCh
	em.rowQuarantine = p.RowQuarantine()

	// A write failure (waitErr) is the root cause and takes precedence: when the
	// pipeline fails, the inlet returns it to Extract too, so extractErr is just
	// the echo. A non-nil extractErr always fails the run, even when it names
	// one resource: the source stopped, so no other resource is known complete.
	runErr := waitErr
	if runErr == nil {
		runErr = telemetry.WithErrorType(telemetry.ErrorTypeSourceRead, extractErr)
	}

	resources := resolveResources(plannedResources, em.seenResources())
	requested := control.requested()
	controlled := waitErr == nil && stoppedByControl(extractCtx, extractErr, requested)
	pauseCommit := controlled && requested == controlPause && filament.CheckpointCoverageFor(spec.Resources, spec.IngestionTypes) == filament.CheckpointCoverageAll
	if (!controlled && runErr == nil) || pauseCommit {
		err := p.DrainResourceWrites(control.drainCtx, resolveResources(spec.Resources, resources))
		if control.requested() == controlCancel && (err == nil || errors.Is(err, context.Canceled)) {
			finishControlled(ctx, deps, spec, plan, snk, em, resources, control.seal())
			return nil
		}
		if err != nil {
			runErr = telemetry.WithErrorType(telemetry.ErrorTypeSinkWrite, err)
			controlled = false
		}
	}
	// Resources the pipeline quarantined under an isolating policy. The run
	// goes on without them unless nothing healthy is left.
	quarantined := p.Quarantined()
	if (runErr == nil || (controlled && pauseCommit)) && allQuarantined(resources, quarantined) {
		controlled = false
		runErr = errEveryResourceFailed(quarantined)
	}
	if controlled {
		signal := control.seal()
		if signal == controlPause && len(quarantined) > 0 {
			if err := settleQuarantine(ctx, deps, spec, snk, em, resources, quarantined, unopened); err != nil {
				failedWithCauses(em, telemetry.WithErrorType(telemetry.ErrorTypeSinkWrite, err), resources, quarantined, false)
				abortSink(ctx, deps, snk)
				return nil
			}
			resources = healthyResources(resources, quarantined)
		}
		finishControlled(ctx, deps, spec, plan, snk, em, resources, signal)
		return nil
	}

	if runErr != nil {
		resumable := isResumableRun(spec, plan)
		failedWithCauses(em, runErr, resources, quarantined, resumable)
		if resumable {
			return nil
		}
		// Abort after the obituary, on its own detached context: cleanup must
		// not eat the terminal publish window, and a slow sink must not strand
		// the row in RunRunning.
		abortSink(ctx, deps, snk)
		return nil
	}

	// Abort the quarantined resources' writes before anything commits, so the
	// commit below (or a pause commit) covers only the healthy resources.
	if len(quarantined) > 0 {
		if err := settleQuarantine(ctx, deps, spec, snk, em, resources, quarantined, unopened); err != nil {
			failedWithCauses(em, telemetry.WithErrorType(telemetry.ErrorTypeSinkWrite, err), resources, quarantined, false)
			abortSink(ctx, deps, snk)
			return nil
		}
		// Settlement already emitted the terminal facts for failed resources.
		// A later commit failure should only fail the remaining resources.
		resources = healthyResources(resources, quarantined)
	}
	if signal := control.seal(); signal != controlNone {
		finishControlled(ctx, deps, spec, plan, snk, em, resources, signal)
		return nil
	}
	if err := prepareResourceCommit(ctx, deps, spec, snk, em, p, resources, quarantined); err != nil {
		failedWithCauses(em, telemetry.WithErrorType(telemetry.ErrorTypeSinkWrite, err), resources, p.Quarantined(), false)
		abortSink(ctx, deps, snk)
		return nil
	}
	resources = healthyResources(resources, quarantined)
	em.reconcileQuarantine(ctx)
	if err := snk.Commit(ctx); err != nil {
		em.failed(telemetry.WithErrorType(telemetry.ErrorTypeSinkWrite, fmt.Errorf("commit sink %q: %w", spec.Sink.Connector, err)), resources, false)
		abortSink(ctx, deps, snk)
		return nil
	}
	publishCommitBytes(em, snk)
	if len(quarantined) > 0 {
		em.completedExcept(resources, quarantined)
	} else {
		em.completed(resources)
	}
	acknowledgeDurableChanges(ctx, deps, spec, src, em.streamCheckpoints())
	cleanupRetiredReplicationStreams(ctx, deps, spec, src)
	return nil
}

func scopedRunLogger(log filament.Logger, spec filament.RunSpec) filament.Logger {
	if log == nil {
		return nil
	}
	return log.With(
		filament.Field{Key: "component", Value: "runner"},
		filament.Field{Key: "tenant_id", Value: string(spec.Tenant)},
		filament.Field{Key: "run_id", Value: string(spec.Run)},
		filament.Field{Key: "pipeline_id", Value: spec.PipelineID},
		filament.Field{Key: "source_connector", Value: spec.Source.Connector},
		filament.Field{Key: "sink_connector", Value: spec.Sink.Connector})
}

func teardownSource(ctx context.Context, log filament.Logger, src filament.Source) {
	if err := src.Teardown(ctx); err != nil && log != nil {
		log.Warn("source teardown failed",
			filament.Field{Key: "event.name", Value: "runner.source.teardown_failed"},
			filament.Field{Key: "error", Value: err.Error()})
	}
}

// startRunSpan opens the run's trace span when a tracer is configured. Without
// one the span is nil, which the emitter tolerates, and endSpan is a no-op.
func startRunSpan(ctx context.Context, deps Deps, spec filament.RunSpec) (_ context.Context, span filament.Span, endSpan func()) {
	if deps.Tracer == nil {
		return ctx, nil, func() {}
	}
	ctx, span = deps.Tracer.Start(ctx, "filament.run")
	span.SetAttr("run", string(spec.Run))
	span.SetAttr("tenant", string(spec.Tenant))
	span.SetAttr("source", spec.Source.Connector)
	span.SetAttr("sink", spec.Sink.Connector)
	return ctx, span, span.End
}

// admit publishes run.started, the one fact that gates execution. On failure
// the run is left as it was, Requested, so the dispatcher's retry executes it.
// No obituary is published: it would turn a transient broker fault into a
// terminal run. A fact the broker stored despite a failed ack leaves a
// Running row with no worker, which the reaper resolves.
func admit(em *emitter, startedAt time.Time) error {
	if err := emitAt(em, events.RunStarted, "", startedAt, events.RunStartedEvent{}); err != nil {
		return fmt.Errorf("publish run.started: %w", err)
	}
	return nil
}

func startedAtFor(spec filament.RunSpec) time.Time {
	if !spec.StartedAt.IsZero() {
		return spec.StartedAt
	}
	return time.Now().UTC()
}

func prepareRunExecution(
	ctx context.Context,
	deps Deps,
	spec filament.RunSpec,
	em *emitter,
) (context.Context, *runControl, error) {
	if err := seedEmitterProgress(ctx, deps.DataStore, spec.Tenant, spec.Run, em); err != nil {
		return nil, nil, fmt.Errorf("restore run progress: %w", err)
	}
	return newRunControl(ctx, deps.Bus, deps.Log, spec.Tenant, spec.Run)
}

func seedEmitterProgress(ctx context.Context, ds filament.DataStore, tenant filament.TenantID, run filament.RunID, em *emitter) error {
	if ds == nil {
		return nil
	}
	state, err := ds.LoadRun(ctx, tenant, run)
	if errors.Is(err, filament.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if state.Status == filament.RunPartial {
		// A partial attempt's written counters are attempt-local. The
		// quarantine totals include durable rows from earlier attempts.
		em.committedQuarantine = slices.Clone(state.Quarantined)
		return nil
	}
	em.seedProgress(state)
	return nil
}

func emitControlledIfStopped(ctx context.Context, err error, control *runControl, em *emitter) bool {
	signal := control.requested()
	return stoppedByControl(ctx, err, signal) && em.controlled(signal)
}

func stoppedByControl(ctx context.Context, err error, signal controlSignal) bool {
	if signal == controlNone || ctx.Err() == nil {
		return false
	}
	return err == nil || errors.Is(err, context.Canceled)
}

func finishControlled(
	ctx context.Context,
	deps Deps,
	spec filament.RunSpec,
	plan filament.IngestionPlan,
	sink filament.Sink,
	em *emitter,
	resources []string,
	signal controlSignal,
) {
	if signal == controlCancel {
		abortSink(ctx, deps, sink)
		logControlBoundary(deps.Log, "cancel", "abort", em, 0)
		em.canceled()
		return
	}
	incremental, checkpointed := partitionCheckpointing(spec)
	checkpointResources := len(incremental) + len(checkpointed)
	checkpointCoverage := filament.CheckpointCoverageFor(spec.Resources, spec.IngestionTypes)
	action := "abort_and_restart"
	committed := plan.RequiresCDC || checkpointCoverage == filament.CheckpointCoverageAll
	if committed {
		em.reconcileQuarantine(ctx)
		if err := sink.Commit(ctx); err != nil {
			em.failed(telemetry.WithErrorType(telemetry.ErrorTypeSinkWrite, fmt.Errorf("commit paused sink %q: %w", spec.Sink.Connector, err)), resources, false)
			abortSink(ctx, deps, sink)
			return
		}
		publishCommitBytes(em, sink)
		action = "commit_for_resume"
	} else {
		// A checkpoint-free read cannot resume from a partial sink, so discard it;
		// resume will safely restart the resource from the beginning.
		abortSink(ctx, deps, sink)
	}
	logControlBoundary(deps.Log, "pause", action, em, checkpointResources)
	em.paused(committed)
}

func logControlBoundary(
	log filament.Logger,
	control, action string,
	em *emitter,
	checkpointResources int,
) {
	if log == nil {
		return
	}
	records, bytes := em.runTotals()
	log.Info("control boundary reached",
		filament.Field{Key: "event.name", Value: "runner.control.boundary_reached"},
		filament.Field{Key: "control", Value: control},
		filament.Field{Key: "sink_action", Value: action},
		filament.Field{Key: "checkpoint_resources", Value: checkpointResources},
		filament.Field{Key: "records", Value: records},
		filament.Field{Key: "bytes", Value: bytes},
	)
}

func abortSink(ctx context.Context, deps Deps, sink filament.Sink) {
	abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortWait)
	defer cancel()
	if err := sink.Abort(abortCtx); err != nil && deps.Log != nil {
		deps.Log.Error("sink abort failed", err,
			filament.Field{Key: "event.name", Value: "runner.sink.abort_failed"})
	}
}
