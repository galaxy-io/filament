package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
	"github.com/galaxy-io/filament/streamkit"
	"github.com/galaxy-io/filament/telemetry"
	"github.com/galaxy-io/filament/transform"
)

// DefaultLeaseTTL bounds worker ownership between renewals.
const DefaultLeaseTTL = 2 * time.Minute

// DefaultDrainTimeout bounds graceful worker shutdown.
const DefaultDrainTimeout = 30 * time.Second

// ContinuousConfig configures an admitted serial attempt. RunOne handles only
// bounded runs. Write intent is resolved by the shared stream planner. Schemas default to the configured source.
type ContinuousConfig struct {
	conformance    *pipeline.Conformance
	messagePolicy  schema.Policy
	messageSchemas map[string]schema.MessageLayout
	transform      *transform.Definition
	contracts      transform.Contracts
	Bus            eventbus.Bus
	Log            filament.Logger
	Metrics        *telemetry.Set
	events         *emitter
	pipelineEvents *continuousPipelineEvents
	Enabled        bool
	Spec           filament.RunSpec
	Store          filament.StreamRuntimeStore
	Source         filament.Source
	Sink           filament.Sink
	// NewSink supplies fresh instances for sinks without reusable sessions.
	NewSink                func() (filament.Sink, error)
	Codecs                 filament.CodecResolver
	Schemas                map[string]rowmodel.Schema
	Boundary               filament.Boundary
	LeaseTTL, DrainTimeout time.Duration
	// truncates says the sink empties a table when a baseline starts over.
	truncates bool
	// DrainToHead finishes this attempt after its baseline and log catch-up.
	// The default follows the stream until stopped.
	DrainToHead bool
	onDrained   func(context.Context)
	// MaxEpochs bounds integration runs independently of source progress.
	MaxEpochs int
	// Functions backs alchemy steps in Spec.Transform; nil fails a stream
	// that calls one.
	Functions     transform.FunctionService
	FunctionBatch pipeline.FunctionBatch
}

// errShutdown ends an attempt whose worker was asked to stop during startup or
// a read.
var errShutdown = errors.New("worker shut down")

// continuousStop records why an attempt is ending. The heartbeat sets stopping
// and yielded, shutdown sets stopping and shutdown, and cleanup sets closing.
type continuousStop struct {
	stopping, yielded, shutdown, closing atomic.Bool
}

// watch returns the context for startup and source reads. Shutdown cancels it
// and leaves runCtx alone, so a commit in progress finishes.
func (s *continuousStop) watch(ctx, runCtx context.Context) (readCtx context.Context, release func()) {
	readCtx, stopReading := context.WithCancel(runCtx)
	unwatch := context.AfterFunc(ctx, func() {
		s.shutdown.Store(true)
		s.stopping.Store(true)
		stopReading()
	})
	return readCtx, func() {
		unwatch()
		stopReading()
	}
}

// interrupted maps an error from startup or a read. A cancellation that
// shutdown caused while the run was healthy ends the attempt cleanly. Any other
// error, such as a schema block, stands.
func (s *continuousStop) interrupted(runCtx context.Context, err error) error {
	if s.shutdown.Load() && runCtx.Err() == nil && errors.Is(err, context.Canceled) {
		return errShutdown
	}
	return err
}

// RunContinuous executes native epochs. The shared emitter publishes activity;
// runtime persistence, rather than event folding, owns continuous state.
// Providers must honor cancellation. Forced cancellation abandons tentative work.
// Cancelling ctx is a request to shut down: startup or the read in progress
// stops and its epoch is discarded, a commit in progress finishes, and the
// attempt ends clean.
func RunContinuous(ctx context.Context, cfg ContinuousConfig) error {
	if err := validateContinuous(cfg); err != nil {
		return err
	}
	return runStreamAttempt(ctx, cfg)
}

// runStreamAttempt owns one validated lease. Bounded dispatch supplies
// its existing emitter and retains responsibility for the terminal fact.
func runStreamAttempt(ctx context.Context, cfg ContinuousConfig) error {
	finishEvents := startContinuousEvents(ctx, &cfg)
	err := runStreamSession(ctx, cfg)
	finishEvents(err)
	return err
}

func runStreamSession(ctx context.Context, cfg ContinuousConfig) (result error) {
	spec := cfg.Spec
	lease := filament.LeaseToken{Tenant: spec.Tenant, Attempt: *spec.StreamAttempt}
	cleanupInstalled := false
	defer func() {
		if !cleanupInstalled {
			c, done := context.WithTimeout(context.WithoutCancel(ctx), cfg.DrainTimeout)
			defer done()
			result = errors.Join(result, cfg.Store.EndAttempt(c, filament.EndAttemptRequest{Lease: lease, Termination: filament.AttemptClean, Reason: continuousReason(result)}))
		}
	}()
	state, err := loadContinuousAttemptState(ctx, cfg, lease)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancelCause(observeSchemaEvents(context.WithoutCancel(ctx), cfg.events))
	defer cancel(nil)
	var stop continuousStop
	readCtx, release := stop.watch(ctx, runCtx)
	defer release()
	hb, err := startContinuousHeartbeat(ctx, cfg, lease, &stop, cancel)
	if err != nil {
		return err
	}
	var session filament.StreamSession
	var p *pipeline.Pipeline
	var activeEpoch bool
	defer func() {
		c, done := context.WithTimeout(context.WithoutCancel(ctx), cfg.DrainTimeout)
		defer done()
		stop.closing.Store(true)
		result = closeContinuousPipeline(p, result)
		// Only the sink says whether the destination is quiet. A source that
		// fails to close cannot leave a write in flight.
		var closeErr, sourceErr error
		if activeEpoch {
			closeErr = cfg.Sink.Abort(c)
		}
		if session != nil {
			sourceErr = session.Close(c)
		}
		// Close also cleans up a partially successful Open.
		closeErr = errors.Join(closeErr, cfg.Sink.Close(c))
		if sourceErr = errors.Join(sourceErr, cfg.Source.Teardown(c)); sourceErr != nil && cfg.Log != nil {
			cfg.Log.Warn("continuous source close failed",
				filament.Field{Key: "event.name", Value: "stream.source.close_failed"},
				filament.Field{Key: "run_id", Value: string(spec.Run)},
				filament.Field{Key: "error", Value: sourceErr.Error()})
		}
		result = finishContinuousAttempt(c, cfg, lease, result, closeErr, hb.Stop(c), &stop)
	}()
	cleanupInstalled = true
	emitContinuousStarted(cfg)
	plan, err := prepareContinuousConnectors(readCtx, &cfg)
	if err != nil {
		return stop.interrupted(runCtx, err)
	}
	spec = cfg.Spec
	if err := prepareContinuousSchemas(readCtx, &cfg, state); err != nil {
		return stop.interrupted(runCtx, err)
	}
	if state.LastEpoch != nil {
		spec.LegacyCDCPosition = ""
	}
	session, err = openContinuousStream(readCtx, cfg, filament.StreamOpenOpts{Tenant: spec.Tenant, MessageSchemaPolicy: cfg.messagePolicy, MessageSchemas: schema.CloneMessageLayouts(cfg.messageSchemas), ReportResourceError: continuousResourceErrorReporter(cfg, lease), SourceConnectionID: spec.SourceConnectionID, CheckAuthority: func(c context.Context) error { return cfg.Store.RenewLease(c, lease, cfg.LeaseTTL) }, Resources: spec.Resources, LegacyCDCPosition: spec.LegacyCDCPosition, CommittedPositions: state.CommittedPositions.Clone(), Membership: state.Membership, MembershipRevision: state.MembershipRevision, Attempt: lease.Attempt, Retains: retainedResources(cfg), Appends: appendedResources(cfg), PartialUpdates: partialUpdateResources(cfg)})
	if err != nil {
		return stop.interrupted(runCtx, err)
	}
	p, err = newContinuousPipeline(&cfg, plan.Ordering)
	if err != nil {
		return err
	}
	p.Start(runCtx)
	result = runEpochs(runCtx, readCtx, cfg, p, session, cfg.Sink, state, lease, &stop, &activeEpoch)
	if result == nil && cfg.DrainToHead && stop.stopping.Load() {
		return context.Canceled
	}
	if result == nil && cfg.onDrained != nil && ctx.Err() == nil {
		cfg.onDrained(runCtx)
	}
	return result
}

// closeContinuousPipeline joins the pipeline, which is nil when startup ended
// before it was built. Work cut short by shutdown discards its epoch as a
// failed read would, without failing the attempt. The pipeline then reports
// only that interruption: the error it was closed with, or the read's own
// cancellation when it was cut inside a barrier.
func closeContinuousPipeline(p *pipeline.Pipeline, result error) error {
	interrupted := errors.Is(result, errShutdown)
	if p == nil {
		if interrupted {
			return nil
		}
		return result
	}
	p.CloseIngest(result)
	err := p.Wait()
	if !interrupted {
		return errors.Join(result, err)
	}
	if errors.Is(err, errShutdown) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func loadContinuousAttemptState(ctx context.Context, cfg ContinuousConfig, lease filament.LeaseToken) (filament.StreamState, error) {
	spec := cfg.Spec
	request := filament.StreamStateRequest{Tenant: spec.Tenant, Stream: filament.StreamRef{ID: lease.Attempt.StreamID, Generation: lease.Attempt.Generation}}
	state, err := cfg.Store.LoadStreamState(ctx, request)
	if err != nil {
		return filament.StreamState{}, err
	}
	if state.Attempt == nil || state.Attempt.Lease != lease || state.Desired != filament.StreamEnabled || state.PipelineVersionID != spec.PipelineVersionID || state.Run != spec.Run {
		return filament.StreamState{}, filament.ErrFenced
	}
	if err := cfg.Store.RenewLease(ctx, lease, cfg.LeaseTTL); err != nil {
		return filament.StreamState{}, err
	}
	return state, nil
}

// startContinuousHeartbeat renews ownership and observes pause, stop and yield
// independently of source reads and sink writes. Only the heartbeat task owns
// drainStart. A yield drains like a stop but records that this attempt yielded for an upgrade.
// The drain deadline bounds the epoch loop. Cleanup runs under its own deadline.
func startContinuousHeartbeat(ctx context.Context, cfg ContinuousConfig, lease filament.LeaseToken, stop *continuousStop, cancel context.CancelCauseFunc) (*streamkit.Heartbeat, error) {
	request := filament.StreamStateRequest{Tenant: lease.Tenant, Stream: filament.StreamRef{ID: lease.Attempt.StreamID, Generation: lease.Attempt.Generation}}
	var drainStart time.Time
	return streamkit.StartHeartbeat(context.WithoutCancel(ctx), min(cfg.LeaseTTL/3, time.Second), func(parent context.Context) error {
		c, done := context.WithTimeout(parent, cfg.LeaseTTL/3)
		defer done()
		err := cfg.Store.RenewLease(c, lease, cfg.LeaseTTL)
		if err == nil {
			var current filament.StreamState
			current, err = cfg.Store.LoadStreamState(c, request)
			yield := err == nil && current.Attempt != nil && current.Attempt.Lease == lease && current.Attempt.YieldRequested
			if yield {
				stop.yielded.Store(true)
			}
			if err == nil && (yield || stop.shutdown.Load() || current.Desired != filament.StreamEnabled) {
				stop.stopping.Store(true)
				if drainStart.IsZero() {
					drainStart = time.Now()
				}
				if !stop.closing.Load() && time.Since(drainStart) >= cfg.DrainTimeout {
					err = context.DeadlineExceeded
				}
			}
		}
		if err != nil {
			cancel(err)
		}
		return err
	})
}

func validateContinuous(cfg ContinuousConfig) error {
	if cfg.Sink == nil || cfg.Source == nil {
		return errors.New("continuous runner requires source and sink")
	}
	if !cfg.Sink.Spec().Capabilities.ReusableSession && cfg.NewSink == nil {
		return errors.New("continuous runner requires a factory for single-write sinks")
	}
	if !cfg.Enabled {
		return filament.ErrContinuousDisabled
	}
	spec := cfg.Spec
	bounded := spec.Options.DrainToHead && cfg.DrainToHead && filament.IsCDC(spec.IngestionTypes)
	if spec.Options.Execution.Normalize() != filament.ExecutionContinuous && !bounded {
		return errors.New("continuous runner requires continuous execution")
	}
	if err := spec.ValidateStreamAttempt(); err != nil {
		return err
	}
	if _, _, err := filament.PlanContinuousRun(cfg.Source, cfg.Sink, spec); err != nil {
		return err
	}
	switch {
	case cfg.DrainToHead && cfg.MaxEpochs != 0:
		return errors.New("stream runner: cannot combine a log drain with an epoch limit")
	case len(spec.Resources) == 0,
		cfg.Store == nil,
		cfg.Codecs == nil,
		cfg.MaxEpochs < 0,
		cfg.LeaseTTL < 30*time.Millisecond || cfg.LeaseTTL > 24*time.Hour,
		cfg.DrainTimeout <= 0:
		return errors.New("continuous runner: store, codecs, lease and drain limits required")
	case cfg.Boundary.MaxWait <= 0,
		cfg.Boundary.MaxRecords <= 0,
		cfg.Boundary.MaxBytes < 0,
		cfg.Boundary.MaxAge < 0:
		return fmt.Errorf("continuous runner: epoch boundary needs positive MaxWait and MaxRecords and non-negative MaxBytes and MaxAge, got %+v", cfg.Boundary)
	}
	for _, r := range spec.Resources {
		if _, ok := cfg.Schemas[r]; cfg.Schemas != nil && !ok {
			return fmt.Errorf("continuous runner: missing schema for %s", r)
		}
	}
	return nil
}

// publishCertified releases a certified epoch's held write facts, the bytes
// its sink wrote at commit, and a checkpoint fact per resource.
func publishCertified(cfg ContinuousConfig, dst filament.Sink, receipts []filament.EpochReceipt) {
	if cfg.events == nil {
		return
	}
	cfg.pipelineEvents.certified()
	publishCommitBytes(cfg.events, dst)
	for _, receipt := range receipts {
		cfg.events.confirmPrepared(receipt.Resource)
		emit(cfg.events, events.CheckpointSaved, receipt.Resource, events.CheckpointSavedEvent{})
	}
}

// reloadMembership reads the membership revision a certified baseline moved
// the stream to, which the next epoch must carry, and tells the session.
func reloadMembership(ctx context.Context, cfg ContinuousConfig, lease filament.LeaseToken, session filament.StreamSession) (filament.StreamState, error) {
	state, err := cfg.Store.LoadStreamState(ctx, filament.StreamStateRequest{Tenant: cfg.Spec.Tenant, Stream: filament.StreamRef{ID: lease.Attempt.StreamID, Generation: lease.Attempt.Generation}})
	if err != nil {
		return state, err
	}
	if observer, ok := session.(filament.StreamMembershipObserver); ok {
		observer.MembershipChanged(state.MembershipRevision)
	}
	return state, nil
}

func runEpochs(runCtx, readCtx context.Context, cfg ContinuousConfig, p *pipeline.Pipeline, session filament.StreamSession, dst filament.Sink, state filament.StreamState, lease filament.LeaseToken, stop *continuousStop, activeEpoch *bool) error {
	spec := cfg.Spec
	drain, ok := session.(filament.DrainableSession)
	if cfg.DrainToHead && !ok {
		return errors.New("stream runner: source session cannot drain to a log position")
	}
	records := p.Records().(filament.StreamRecordSink)
	epoch := int64(1)
	if state.LastEpoch != nil {
		epoch = state.LastEpoch.Epoch + 1
	}
	// evidence follows the store's evidence snapshot, advanced by each
	// certified epoch, so every Begin resumes from what is durable.
	evidence := newAttemptEvidence(state.CommittedEvidence)
	// A replay only happens as an attempt starts, so whether it repeats is
	// decided once, from the state the session opened with.
	repeats := replayRepeats(cfg.Source.Spec(), state, spec.Resources)
	for count := 0; cfg.MaxEpochs == 0 || count < cfg.MaxEpochs; {
		if stop.stopping.Load() {
			return nil
		}
		if err := context.Cause(runCtx); err != nil {
			return err
		}
		if cfg.DrainToHead {
			done, err := drain.DrainComplete(readCtx)
			if err != nil || done {
				return stop.interrupted(runCtx, err)
			}
		}
		ref := filament.EpochRef{Attempt: lease.Attempt, Epoch: epoch, MembershipRevision: state.MembershipRevision}
		if !*activeEpoch {
			if err := p.BindEpoch(ref); err != nil {
				return err
			}
			if err := beginEpoch(runCtx, spec, dst, evidence, repeats); err != nil {
				return err
			}
			*activeEpoch = true
		}
		coverage, err := session.Read(readCtx, records, cfg.Boundary)
		if err != nil {
			return stop.interrupted(runCtx, err)
		}
		if len(coverage.Claims) > 0 {
			return filament.ErrIncompleteCoverage
		}
		if len(coverage.Positions) == 0 {
			// A keepalive can prove the target without a commit. Reuse
			// this epoch on the next read or abort it on exit.
			continue
		}
		proof, err := p.SealEpoch()
		if err != nil {
			return err
		}
		commit := messageEpochCommit(cfg, ref, coverage, proof)
		// Check source coverage before making destination effects durable.
		// SealEpoch has verified every Apply receipt. Commit confirms durability
		// for those exact writes; source epoch identity stays inside the runner.
		if commit.Certificate.Receipts, err = epochReceipts(spec, dst, proof.Resources()); err != nil {
			return err
		}
		if err := commit.ValidateCompletion(cfg.Codecs); err != nil {
			return err
		}
		if err := dst.Commit(runCtx); err != nil {
			return err
		}
		*activeEpoch = false
		if err := certifyEpoch(runCtx, cfg, commit); err != nil {
			return err
		}
		// Publish only certified progress, never tentative Apply results. A lost
		// commit response verified above has the same durable outcome.
		evidence.certify(commit.Certificate.Receipts)
		publishCertified(cfg, dst, commit.Certificate.Receipts)
		// Historical lookup alone does not authorize acknowledgement.
		if err := cfg.Store.RenewLease(runCtx, lease, cfg.LeaseTTL); err != nil {
			return err
		}
		// The epoch is certified, so a shutdown that cuts the acknowledgement
		// short loses nothing: the next attempt acknowledges durable progress.
		if err := session.Acknowledge(readCtx, coverage); err != nil {
			return stop.interrupted(runCtx, err)
		}
		measureBaselines(runCtx, cfg, coverage, time.Now())
		if len(coverage.Activated) > 0 {
			if state, err = reloadMembership(runCtx, cfg, lease, session); err != nil {
				return err
			}
		}
		epoch++
		count++
	}
	return nil
}

// certifyEpoch resolves a lost commit response only when the stored
// certificate matches the exact epoch the destination committed.
func certifyEpoch(ctx context.Context, cfg ContinuousConfig, commit filament.EpochCommit) error {
	_, err := cfg.Store.CommitEpoch(ctx, commit)
	if err == nil {
		return nil
	}
	historical, lookupErr := cfg.Store.GetEpoch(ctx, filament.EpochLookup{Tenant: cfg.Spec.Tenant, Key: commit.Certificate.Ref.Key()})
	if lookupErr != nil {
		return errors.Join(err, lookupErr)
	}
	expected, e1 := commit.Certificate.CanonicalBytes(cfg.Codecs)
	actual, e2 := historical.Certificate.CanonicalBytes(cfg.Codecs)
	if e1 != nil || e2 != nil || !bytes.Equal(expected, actual) {
		return errors.Join(filament.ErrEpochConflict, e1, e2)
	}
	return nil
}

// measureBaselines records the baseline windows a certified epoch landed. An
// epoch carries a table's cursor only when it lands a window of it, or plans
// a baseline it has not started, whose cursor has no sequence yet.
func measureBaselines(ctx context.Context, cfg ContinuousConfig, coverage filament.Coverage, at time.Time) {
	if cfg.Metrics == nil {
		return
	}
	for d, p := range coverage.Positions {
		_, table, ok := strings.Cut(d.Domain, "/baseline/")
		if !ok || table == "" {
			continue
		}
		c, err := streamkit.ParseBaselineCursor(p.Codec, p)
		if err != nil || c.Seq == 0 {
			continue
		}
		cfg.Metrics.BaselineWindow(ctx, cfg.Spec.PipelineID, table, at, c.Done)
	}
}

func ensureContinuousSchemas(runCtx context.Context, cfg *ContinuousConfig) error {
	if cfg.messagePolicy != "" {
		return nil
	} // Message schemas are complete only after the epoch probe.
	if schemaSink, ok := cfg.Sink.(filament.Schematized); ok {
		for _, resource := range cfg.Spec.Resources {
			shaped, err := continuousSinkSchema(cfg, resource, cfg.Schemas[resource])
			if errors.Is(err, errPlannedTransform) {
				// A discovery schema may lack columns the first batch infers. The
				// pipeline compiles the transform against the actual layout and
				// prepares the destination before that resource's first write.
				continue
			}
			if err != nil {
				return err
			}
			destination, model := destinationSchema(resource, shaped, cfg.Spec.WritePolicies)
			if err := prepareDestination(runCtx, cfg.events, schemaSink, cfg.conformance, resource, destination, cfg.Schemas[resource], model); err != nil {
				return err
			}
		}
	}
	return nil
}

// errPlannedTransform reports a transform that does not compile against a
// resource's planned schema.
var errPlannedTransform = errors.New("transform does not compile against the planned schema")

// continuousSinkSchema is the layout a resource lands in: the source schema,
// through the stream's transform when it names the resource, then shaped with
// CDC history and lineage the way the pipeline builds every batch.
func continuousSinkSchema(cfg *ContinuousConfig, resource string, source rowmodel.Schema) (rowmodel.Schema, error) {
	audit := continuousAudit(cfg.Spec)
	if cfg.transform != nil {
		if _, ok := cfg.transform.Resources[resource]; ok {
			if source.Resource == "" {
				source.Resource = resource
			}
			// The source has already narrowed the schema to the selection.
			plan, err := transform.Compile(cfg.transform, rowmodel.InputFor(source, nil, audit.CDC), transform.WithContracts(cfg.contracts))
			if err != nil {
				return rowmodel.Schema{}, fmt.Errorf("%w: %q: %w", errPlannedTransform, resource, err)
			}
			source = plan.Schema()
		}
	}
	shaped, err := auditSchema(source, audit.CDC, audit.CDCAppend)
	if err != nil {
		return rowmodel.Schema{}, err
	}
	return landedSchema(cfg.conformance, resource, shaped)
}

// prepareContinuousTransform parses the stream's transform and resolves the
// alchemy contracts it calls, once per attempt, before any destination effect.
func prepareContinuousTransform(ctx context.Context, cfg *ContinuousConfig) error {
	if cfg.Spec.Transform == "" {
		return nil
	}
	def, err := transform.Parse([]byte(cfg.Spec.Transform))
	if err != nil {
		return telemetry.WithErrorType(telemetry.ErrorTypeTransform, fmt.Errorf("transform: %w", err))
	}
	contracts, err := resolveContracts(ctx, cfg.Spec.Tenant, cfg.Functions, def, cfg.Spec.Resources)
	if err != nil {
		return telemetry.WithErrorType(telemetry.ErrorTypeTransform, fmt.Errorf("transform: %w", err))
	}
	cfg.transform, cfg.contracts = def, contracts
	return nil
}

// retainedResources names the merged resources whose destination keeps its
// rows when a baseline starts over.
func retainedResources(cfg ContinuousConfig) map[string]bool {
	if cfg.truncates {
		return nil
	}
	retained := map[string]bool{}
	for _, resource := range cfg.Spec.Resources {
		policy, ok := cfg.Spec.WritePolicies[resource]
		if !ok {
			policy = cfg.Spec.WritePolicies[""]
		}
		if policy.Capability.Mode != filament.WriteMerge {
			continue
		}
		retained[resource] = true
	}
	return retained
}

// partialUpdateResources negotiates locally with the executing sink. A
// transform must never evaluate a null placeholder as a column value.
func partialUpdateResources(cfg ContinuousConfig) map[string]bool {
	caps := cfg.Sink.Spec().Capabilities
	var allowed map[string]bool
	for _, name := range cfg.Spec.Resources {
		policy, ok := cfg.Spec.WritePolicies[name]
		if !ok {
			policy = cfg.Spec.WritePolicies[""]
		}
		if !caps.SupportsPartialUpdates(policy.Capability.Mode) {
			continue
		}
		if cfg.transform != nil {
			if _, ok := cfg.transform.Resources[name]; ok {
				continue
			}
		}
		if allowed == nil {
			allowed = make(map[string]bool)
		}
		allowed[name] = true
	}
	return allowed
}

// appendedResources names the resources written to an append destination.
func appendedResources(cfg ContinuousConfig) map[string]bool {
	appended := map[string]bool{}
	for _, resource := range cfg.Spec.Resources {
		policy, ok := cfg.Spec.WritePolicies[resource]
		if !ok {
			policy = cfg.Spec.WritePolicies[""]
		}
		if policy.Capability.Mode == filament.WriteAppend {
			appended[resource] = true
		}
	}
	return appended
}

func continuousReason(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, schema.ErrBlocked) {
		return schema.ErrBlocked.Error() + ": " + err.Error()
	}
	return err.Error()
}

// prepareContinuousConnectors prepares the transform, then configures the
// source and sink and plans the ingestion.
func prepareContinuousConnectors(ctx context.Context, cfg *ContinuousConfig) (filament.IngestionPlan, error) {
	if err := prepareContinuousTransform(ctx, cfg); err != nil {
		return filament.IngestionPlan{}, err
	}
	if err := cfg.Source.Configure(ctx, filament.NewConfig(cfg.Spec.Source.Config)); err != nil {
		return filament.IngestionPlan{}, err
	}
	if err := SelectColumns(cfg.Source, cfg.Spec.Columns); err != nil {
		return filament.IngestionPlan{}, err
	}
	if err := SelectPartitions(cfg.Source, cfg.Spec.Partitions); err != nil {
		return filament.IngestionPlan{}, err
	}
	plan, err := filament.ResolveIngestionPlan(ctx, cfg.Source, cfg.Sink, cfg.Spec)
	if err != nil {
		return filament.IngestionPlan{}, err
	}
	cfg.Spec.WritePolicies = plan.WritePolicies
	sinkSpec, schemas, err := prepareSinkResources(ctx, cfg.Source, cfg.Sink, &cfg.Spec, cfg.Schemas)
	if err != nil {
		return filament.IngestionPlan{}, err
	}
	cfg.Schemas = schemas
	_, cfg.truncates = cfg.Sink.(filament.BaselineSink)
	opened := cfg.Sink
	cfg.Sink = newBoundarySink(cfg.Sink, cfg.NewSink)
	if err := cfg.Sink.Open(ctx, sinkSpec); err != nil {
		return filament.IngestionPlan{}, err
	}
	cfg.conformance = conformanceFor(cfg.Spec, cfg.Source, opened)
	if err := loadDestinations(ctx, cfg.conformance, opened, cfg.Spec, nil); err != nil {
		return filament.IngestionPlan{}, err
	}
	return plan, nil
}

func continuousResourceErrorReporter(cfg ContinuousConfig, lease filament.LeaseToken) func(context.Context, string, error) error {
	var reportResourceError func(context.Context, string, error) error
	if reporter, ok := cfg.Store.(filament.StreamResourceErrorStore); ok {
		reportResourceError = func(ctx context.Context, resource string, issue error) error {
			message := ""
			if issue != nil {
				message = issue.Error()
			}
			if err := reporter.SetStreamResourceError(ctx, lease, resource, message); err != nil {
				return err
			}
			if issue != nil && cfg.events != nil {
				emit(cfg.events, events.ResourceFailed, resource, events.ResourceFailedEvent{Error: message})
			}
			return nil
		}
	}
	return reportResourceError
}

// continuousAudit gives a stream the same lineage as a bounded run, so its
// rows carry the run, and for CDC the operation, position and sequence.
func continuousAudit(spec filament.RunSpec) pipeline.AuditConfig {
	return pipeline.AuditConfig{RunStartedAt: startedAtFor(spec), CDC: filament.IsCDC(spec.IngestionTypes), CDCAppend: filament.IsCDCAppend(spec.IngestionTypes)}
}

func newContinuousPipeline(cfg *ContinuousConfig, ordering filament.Ordering) (*pipeline.Pipeline, error) {
	spec := cfg.Spec
	audit := continuousAudit(spec)
	pipelineConfig := pipeline.Config{MessageSchemaPolicy: cfg.messagePolicy, MessageSchemas: cfg.messageSchemas, Tenant: spec.Tenant, Run: spec.Run, Sink: cfg.Sink, WritePolicies: spec.WritePolicies, Options: spec.Options, Log: cfg.Log, Audit: &audit, Conformance: cfg.conformance, Transform: cfg.transform, Contracts: cfg.contracts, Functions: cfg.Functions, FunctionBatch: cfg.FunctionBatch}
	if schemaSink, ok := cfg.Sink.(filament.Schematized); ok {
		// The pipeline hands over the layout the sink receives, so compare
		// against the planned schema transformed and shaped the same way.
		pipelineConfig.PrepareSchema = func(ctx context.Context, resource string, schema rowmodel.Schema) error {
			if planned, ok := cfg.Schemas[resource]; cfg.messagePolicy == "" && ok {
				shaped, err := continuousSinkSchema(cfg, resource, planned)
				if err != nil && !errors.Is(err, errPlannedTransform) {
					return err
				}
				if err == nil && shaped.Equal(schema) {
					return nil
				}
			}
			destination, actual := destinationSchema(resource, schema, spec.WritePolicies)
			return prepareDestination(ctx, cfg.events, schemaSink, cfg.conformance, resource, destination, cfg.Schemas[resource], actual)
		}
	}
	if cfg.events != nil {
		cfg.pipelineEvents = &continuousPipelineEvents{emitter: cfg.events}
		pipelineConfig.Emit = cfg.pipelineEvents.observe
	}
	return pipeline.NewStream(pipelineConfig, ordering)
}

func emitContinuousStarted(cfg ContinuousConfig) {
	spec := cfg.Spec
	if cfg.events != nil {
		if !spec.Options.DrainToHead {
			emit(cfg.events, events.RunStarted, "", events.RunStartedEvent{})
		}
		emitPendingTables(cfg.events, spec)
		for _, resource := range spec.Resources {
			emit(cfg.events, events.ResourceStarted, resource, events.ResourceStartedEvent{})
		}
	}
}

func startContinuousEvents(ctx context.Context, cfg *ContinuousConfig) func(error) {
	if cfg.events != nil || cfg.Bus == nil {
		return func(error) {}
	}
	cfg.events = newEmitter(ctx, cfg.Bus, cfg.Log, cfg.Spec.Tenant, cfg.Spec.Run)
	cfg.events.measure(cfg.Metrics, cfg.Spec.PipelineID)
	return func(result error) {
		defer cfg.events.finish()()
		cfg.events.schemaBlocked(result)
		emit(cfg.events, events.StreamAttemptEnded, "", events.StreamAttemptEndedEvent{Error: continuousReason(result)})
	}
}

// finishContinuousAttempt records how the attempt ended. A heartbeat that
// failed already stopped the run and says nothing about closure. One that is
// still running leaves closure unproven.
func finishContinuousAttempt(ctx context.Context, cfg ContinuousConfig, lease filament.LeaseToken, result, cleanupErr, heartbeatErr error, stop *continuousStop) error {
	if errors.Is(heartbeatErr, streamkit.ErrHeartbeatRunning) {
		cleanupErr = errors.Join(cleanupErr, heartbeatErr)
		heartbeatErr = nil
	}
	termination := filament.AttemptClean
	if cleanupErr != nil {
		termination = filament.AttemptUnproven
	}
	reason := continuousReason(result)
	switch {
	case reason != "":
	case cleanupErr != nil:
		reason = cleanupErr.Error()
	case stop.yielded.Load():
		reason = filament.AttemptReasonUpgrade
	case stop.shutdown.Load():
		reason = filament.AttemptReasonShutdown
	}
	endErr := cfg.Store.EndAttempt(ctx, filament.EndAttemptRequest{Lease: lease, Termination: termination, Reason: reason})
	if cleanupErr != nil {
		cleanupErr = fmt.Errorf("%w: %w", ErrCleanupUnproven, cleanupErr)
	}
	err := errors.Join(result, cleanupErr, endErr)
	if err == nil {
		return nil
	}
	return errors.Join(err, heartbeatErr)
}
