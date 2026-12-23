package runner

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/streamkit"
)

type continuousTestStore struct {
	leaseLost bool
	filament.ContinuousRunStore
	mu         sync.Mutex
	state      filament.StreamState
	cert       *filament.CommittedEpoch
	fail, lost bool
	renewals   int
	// revisions records each certified epoch's membership revision. An epoch
	// that activates members moves the stream's revision, as the store does.
	revisions []int64
}

func (s *continuousTestStore) LoadStreamState(context.Context, filament.StreamStateRequest) (filament.StreamState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, nil
}

func (s *continuousTestStore) RenewLease(context.Context, filament.LeaseToken, time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renewals++
	if s.leaseLost {
		return filament.ErrLeaseExpired
	}
	return nil
}

func (s *continuousTestStore) EndAttempt(_ context.Context, r filament.EndAttemptRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Attempt.Termination = r.Termination
	s.state.Attempt.Reason = r.Reason
	return nil
}

func (s *continuousTestStore) CommitEpoch(_ context.Context, r filament.EpochCommit) (filament.CommittedEpoch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return filament.CommittedEpoch{}, errors.New("store unavailable")
	}
	c := filament.CommittedEpoch{Certificate: r.Certificate.Clone(), CommittedAt: time.Now()}
	s.cert = &c
	s.state.CommittedEvidence = filament.MergeEvidence(s.state.CommittedEvidence, r.Certificate.Receipts)
	s.revisions = append(s.revisions, r.Certificate.Ref.MembershipRevision)
	if len(r.Certificate.Coverage.Activated) > 0 {
		s.state.MembershipRevision++
	}
	if s.lost {
		return filament.CommittedEpoch{}, context.DeadlineExceeded
	}
	return c, nil
}

func (s *continuousTestStore) GetEpoch(context.Context, filament.EpochLookup) (filament.CommittedEpoch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cert == nil {
		return filament.CommittedEpoch{}, filament.ErrNotFound
	}
	return *s.cert, nil
}

type continuousTestSource struct {
	sourceConnectionID string
	op                 rowmodel.Operation
	keys               []string
	idle               bool
	idleWait           time.Duration
	started            sync.Once
	// records, when set, is how many reads return a record before reads block.
	records, produced int
	// openBlocks holds OpenStream until its context ends.
	openBlocks bool
	// readErr replaces the context error a blocked read returns.
	readErr error
	// closeErr fails the session close and the teardown.
	closeErr error
	// activate reports the resource activated by every read's coverage.
	activate bool
	// observed records the revisions MembershipChanged reported.
	observed []int64
	filament.Source
	store      *continuousTestStore
	writer     arrowbatch.RowWriter
	ack        int
	ackStarted chan struct{}
	block      bool
	opened     chan struct{}
	// replay is the replay guarantee the source's stream capabilities promise.
	replay filament.ReplayGuarantee
}

func (*continuousTestSource) Lookup(string, int) (rowmodel.PositionCodec, error) {
	return streamkit.OpaqueCodec{}, nil
}

func (s *continuousTestSource) Spec() filament.ConnectorSpec {
	return filament.ConnectorSpec{Stream: &filament.StreamCapabilities{Input: filament.InputMessages, Delivery: filament.DeliveryReplayableAtLeastOnce, Replay: s.replay}}
}

func (*continuousTestSource) Configure(context.Context, filament.Config) error { return nil }
func (s *continuousTestSource) Teardown(context.Context) error                 { return s.closeErr }
func (s *continuousTestSource) OpenStream(ctx context.Context, opts filament.StreamOpenOpts) (filament.StreamSession, error) {
	s.sourceConnectionID = opts.SourceConnectionID
	if s.openBlocks {
		close(s.opened)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s, nil
}
func (s *continuousTestSource) Close(context.Context) error { return s.closeErr }
func (s *continuousTestSource) Read(ctx context.Context, out filament.StreamRecordSink, _ filament.Boundary) (filament.Coverage, error) {
	if s.idle {
		s.started.Do(func() { close(s.opened) })
		select {
		case <-ctx.Done():
			return filament.Coverage{}, ctx.Err()
		case <-time.After(cmp.Or(s.idleWait, 10*time.Millisecond)):
			return filament.Coverage{}, nil
		}
	}
	if s.block || (s.records > 0 && s.produced >= s.records) {
		s.started.Do(func() {
			if s.opened != nil {
				close(s.opened)
			}
		})
		<-ctx.Done()
		if s.readErr != nil {
			return filament.Coverage{}, s.readErr
		}
		return filament.Coverage{}, ctx.Err()
	}
	s.produced++
	if s.writer == nil {
		var err error
		s.writer, err = out.Builder("events", 0, rowmodel.Schema{Resource: "events", Fields: []rowmodel.Field{{Name: "value", Logical: rowmodel.LogicalString}}})
		if err != nil {
			return filament.Coverage{}, err
		}
	}
	s.writer.String("value")
	if err := s.writer.EndRow(rowmodel.Meta{Op: s.op}); err != nil {
		return filament.Coverage{}, err
	}
	d := filament.DomainKey{Domain: "log", Incarnation: "source"}
	p := filament.Position{Codec: "opaque", Value: []byte("position")}
	if err := out.Control(ctx, filament.Control{Kind: filament.ProgressBoundary, Domain: d, Position: p}); err != nil {
		return filament.Coverage{}, err
	}
	c := filament.Coverage{Positions: filament.DomainPositions{d: p}}
	if s.activate {
		c.Activated = []string{"events"}
	}
	return c, nil
}

func (s *continuousTestSource) MembershipChanged(revision int64) {
	s.observed = append(s.observed, revision)
}

func (s *continuousTestSource) Acknowledge(ctx context.Context, _ filament.Coverage) error {
	if s.ackStarted != nil {
		close(s.ackStarted)
		<-ctx.Done()
		return ctx.Err()
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if s.store.cert == nil {
		return errors.New("ack before certificate")
	}
	s.ack++
	return nil
}

type continuousTestSink struct {
	filament.Sink
	ref        filament.EpochRef
	rows       int64
	commits    int
	fail       bool
	closeDelay time.Duration
}

func (*continuousTestSink) Spec() filament.SinkSpec {
	return filament.SinkSpec{Capabilities: filament.SinkCapabilities{ReusableSession: true, WritePolicies: filament.WriteCapabilities(filament.IngestionFullAppend)}}
}
func (*continuousTestSink) Open(context.Context, filament.RunSpec) error { return nil }
func (s *continuousTestSink) Begin(_ context.Context) error {
	s.ref.Epoch++
	s.rows = 0
	return nil
}

func (s *continuousTestSink) Apply(_ context.Context, b *arrowbatch.Batch, o filament.ApplyOptions) (filament.WriteReceipt, error) {
	s.rows += int64(b.NumRows())
	return filament.WriteReceipt{Rows: b.NumRows(), WriteCRC: b.IntegrityCRC()}, nil
}

func (s *continuousTestSink) Commit(context.Context) error {
	if s.fail {
		return errors.New("sink failed")
	}
	s.commits++
	return nil
}
func (*continuousTestSink) Abort(context.Context) error { return nil }
func (s *continuousTestSink) Close(context.Context) error {
	time.Sleep(s.closeDelay)
	return nil
}

func continuousFixture(t *testing.T) (ContinuousConfig, *continuousTestStore, *continuousTestSource, *continuousTestSink) {
	t.Helper()
	a := filament.AttemptRef{RunID: "run", ExecutionID: "worker", StreamID: "stream", Generation: 1, Token: 1}
	store := &continuousTestStore{state: filament.StreamState{Desired: filament.StreamEnabled, PipelineVersionID: "version", Run: "run", MembershipRevision: 1, Attempt: &filament.Attempt{Lease: filament.LeaseToken{Tenant: "tenant", Attempt: a}}}}
	src := &continuousTestSource{store: store}
	sink := &continuousTestSink{}
	codecs := &streamkit.Registry{}
	if err := codecs.Register("opaque", 0, streamkit.OpaqueCodec{}); err != nil {
		t.Fatal(err)
	}
	policy := filament.WritePolicy{Capability: filament.WriteCapabilities(filament.IngestionFullAppend)[0]}
	spec := filament.RunSpec{Tenant: "tenant", Run: "run", PipelineVersionID: "version", StreamAttempt: &a, Resources: []string{"events"}, WritePolicies: map[string]filament.WritePolicy{"events": policy}, Options: filament.RunOptions{Execution: filament.ExecutionContinuous}}
	cfg := ContinuousConfig{Enabled: true, Spec: spec, Store: store, Source: src, Sink: sink, Codecs: codecs, Schemas: map[string]rowmodel.Schema{"events": {}}, Boundary: filament.Boundary{MaxRecords: 1, MaxWait: time.Second}, LeaseTTL: 300 * time.Millisecond, DrainTimeout: time.Second, MaxEpochs: 2}
	return cfg, store, src, sink
}

func TestContinuousCommitWindows(t *testing.T) {
	for _, mode := range []string{"normal", "sink failure", "store failure", "lost store response"} {
		t.Run(mode, func(t *testing.T) {
			cfg, store, src, sink := continuousFixture(t)
			store.fail = mode == "store failure"
			store.lost = mode == "lost store response"
			sink.fail = mode == "sink failure"
			err := RunContinuous(context.Background(), cfg)
			success := mode == "normal" || mode == "lost store response"
			if success {
				if err != nil || src.ack != 2 || sink.commits != 2 {
					t.Fatalf("err=%v acks=%d commits=%d", err, src.ack, sink.commits)
				}
			} else if err == nil || src.ack != 0 {
				t.Fatalf("failure acked: %v %d", err, src.ack)
			}
		})
	}
}

// A session that activates members one baseline at a time learns each moved
// revision before its next read, and the next epoch binds it.
func TestContinuousReportsMovedMembershipRevision(t *testing.T) {
	cfg, store, src, _ := continuousFixture(t)
	cfg.MaxEpochs = 3
	src.activate = true
	if err := RunContinuous(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if want := []int64{2, 3, 4}; !slices.Equal(src.observed, want) {
		t.Fatalf("observed revisions = %v, want %v", src.observed, want)
	}
	if want := []int64{1, 2, 3}; !slices.Equal(store.revisions, want) {
		t.Fatalf("epoch revisions = %v, want %v", store.revisions, want)
	}
}

func TestContinuousLeaseRenewalDuringBlockedRead(t *testing.T) {
	cfg, store, src, _ := continuousFixture(t)
	src.block = true
	src.opened = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunContinuous(ctx, cfg) }()
	<-src.opened
	deadline := time.After(2 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline:
			cancel()
			t.Fatal("lease not renewed")
		case <-ticker.C:
			store.mu.Lock()
			n := store.renewals
			store.mu.Unlock()
			if n >= 3 {
				cancel()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				return
			}
		}
	}
}

func TestContinuousGateRejectsBeforeSideEffects(t *testing.T) {
	cfg, _, _, _ := continuousFixture(t)
	cfg.Enabled = false
	if err := RunContinuous(context.Background(), cfg); !errors.Is(err, filament.ErrContinuousDisabled) {
		t.Fatal(err)
	}
}

func TestContinuousIdleStopAndLeaseLoss(t *testing.T) {
	for _, mode := range []string{"pause", "lease loss", "drain timeout"} {
		t.Run(mode, func(t *testing.T) {
			cfg, store, src, _ := continuousFixture(t)
			cfg.MaxEpochs = 0
			cfg.DrainTimeout = 200 * time.Millisecond
			src.opened = make(chan struct{})
			src.idle = mode != "drain timeout"
			src.block = !src.idle
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- RunContinuous(ctx, cfg) }()
			<-src.opened
			store.mu.Lock()
			if mode == "lease loss" {
				store.leaseLost = true
			} else {
				store.state.Desired = filament.StreamPaused
			}
			store.mu.Unlock()
			err := <-done
			if mode == "pause" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("expected interrupted execution")
			}
			if src.ack != 0 {
				t.Fatal("idle shutdown acknowledged input")
			}
			store.mu.Lock()
			termination := store.state.Attempt.Termination
			store.mu.Unlock()
			// Cleanup joined everything in every mode, so closure is proven.
			if termination != filament.AttemptClean {
				t.Fatalf("%s ended %s, want clean", mode, termination)
			}
		})
	}
}

func TestContinuousShutdownStopsReadAndEndsClean(t *testing.T) {
	cfg, store, src, _ := continuousFixture(t)
	cfg.MaxEpochs = 0
	src.block = true
	src.opened = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunContinuous(ctx, cfg) }()
	<-src.opened
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if src.ack != 0 {
		t.Fatal("interrupted read acknowledged input")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.state.Attempt.Termination != filament.AttemptClean || store.state.Attempt.Reason != filament.AttemptReasonShutdown {
		t.Fatalf("shutdown ended %s %q, want clean worker shut down", store.state.Attempt.Termination, store.state.Attempt.Reason)
	}
}

func TestContinuousShutdownDuringStartupEndsClean(t *testing.T) {
	cfg, store, src, sink := continuousFixture(t)
	cfg.MaxEpochs = 0
	src.openBlocks = true
	src.opened = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunContinuous(ctx, cfg) }()
	<-src.opened
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if sink.commits != 0 {
		t.Fatal("interrupted startup wrote to the sink")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.state.Attempt.Termination != filament.AttemptClean || store.state.Attempt.Reason != filament.AttemptReasonShutdown {
		t.Fatalf("shutdown ended %s %q, want clean worker shut down", store.state.Attempt.Termination, store.state.Attempt.Reason)
	}
}

// A source that fails to close says nothing about the destination.
func TestContinuousSourceCloseFailureEndsClean(t *testing.T) {
	cfg, store, src, _ := continuousFixture(t)
	src.closeErr = errors.New("connection already closed")
	if err := RunContinuous(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.state.Attempt.Termination != filament.AttemptClean || store.state.Attempt.Reason != "" {
		t.Fatalf("ended %s %q, want clean", store.state.Attempt.Termination, store.state.Attempt.Reason)
	}
}

// A read that fails on its own while the worker shuts down keeps its error.
func TestContinuousShutdownKeepsUnrelatedReadError(t *testing.T) {
	cfg, store, src, _ := continuousFixture(t)
	cfg.MaxEpochs = 0
	src.block = true
	src.opened = make(chan struct{})
	src.readErr = errors.New("source failed")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunContinuous(ctx, cfg) }()
	<-src.opened
	cancel()
	if err := <-done; !errors.Is(err, src.readErr) {
		t.Fatalf("RunContinuous = %v, want the source failure", err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.state.Attempt.Termination != filament.AttemptClean || !strings.Contains(store.state.Attempt.Reason, "source failed") {
		t.Fatalf("ended %s %q, want clean with the source failure", store.state.Attempt.Termination, store.state.Attempt.Reason)
	}
}

// blockingCommitSink holds Commit open so a test can act while it is in progress.
type blockingCommitSink struct {
	continuousTestSink
	started, release chan struct{}
}

func (s *blockingCommitSink) Commit(ctx context.Context) error {
	close(s.started)
	<-s.release
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.continuousTestSink.Commit(ctx)
}

func TestContinuousShutdownInterruptsAcknowledgement(t *testing.T) {
	cfg, store, src, _ := continuousFixture(t)
	src.ackStarted = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunContinuous(ctx, cfg) }()
	select {
	case <-src.ackStarted:
		cancel()
	case err := <-done:
		t.Fatalf("ended before acknowledgement: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("acknowledgement never started")
	}
	select {
	case err := <-done:
		if err != nil || store.cert == nil || store.state.Attempt.Termination != filament.AttemptClean {
			t.Fatalf("shutdown after certification: %v, attempt=%+v", err, store.state.Attempt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not interrupt acknowledgement")
	}
}

func TestContinuousShutdownFinishesCommitInProgress(t *testing.T) {
	cfg, store, src, _ := continuousFixture(t)
	cfg.MaxEpochs = 0
	// Shutdown is recorded asynchronously, so the loop may start another epoch
	// after the commit is released. Its read blocks, and shutdown interrupts it.
	src.records = 1
	sink := &blockingCommitSink{started: make(chan struct{}), release: make(chan struct{})}
	cfg.Sink = sink
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunContinuous(ctx, cfg) }()
	<-sink.started
	cancel()
	close(sink.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if sink.commits != 1 || src.ack != 1 {
		t.Fatalf("commits=%d acks=%d, want the commit in progress certified and acknowledged", sink.commits, src.ack)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.state.Attempt.Termination != filament.AttemptClean || store.state.Attempt.Reason != filament.AttemptReasonShutdown {
		t.Fatalf("shutdown ended %s %q, want clean worker shut down", store.state.Attempt.Termination, store.state.Attempt.Reason)
	}
}

// A drain that reaches cleanup in time stays clean when cleanup itself
// outlasts the drain deadline.
func TestContinuousDrainDeadlineStopsAtCleanup(t *testing.T) {
	cfg, store, src, sink := continuousFixture(t)
	cfg.MaxEpochs = 0
	// The read ends a second before the deadline, cleanup spans the deadline,
	// and cleanup finishes well inside its own budget.
	cfg.DrainTimeout = 2 * time.Second
	src.opened = make(chan struct{})
	src.idle = true
	src.idleWait = time.Second
	sink.closeDelay = 1300 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunContinuous(ctx, cfg) }()
	<-src.opened
	store.mu.Lock()
	store.state.Desired = filament.StreamPaused
	store.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.state.Attempt.Termination != filament.AttemptClean || store.state.Attempt.Reason != "" {
		t.Fatalf("pause ended %s %q, want clean", store.state.Attempt.Termination, store.state.Attempt.Reason)
	}
}

func TestContinuousYieldDrainsAndRecordsUpgrade(t *testing.T) {
	cfg, store, src, _ := continuousFixture(t)
	cfg.MaxEpochs = 0
	src.opened = make(chan struct{})
	src.idle = true
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunContinuous(ctx, cfg) }()
	<-src.opened
	store.mu.Lock()
	store.state.Attempt.YieldRequested = true
	store.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.state.Desired != filament.StreamEnabled {
		t.Fatal("yield changed the stream's desired state")
	}
	if store.state.Attempt.Termination != filament.AttemptClean || store.state.Attempt.Reason != filament.AttemptReasonUpgrade {
		t.Fatalf("yield ended %s %q, want clean yielded for upgrade", store.state.Attempt.Termination, store.state.Attempt.Reason)
	}
}

func TestContinuousPauseBeforeStartupEndsAttempt(t *testing.T) {
	cfg, store, _, sink := continuousFixture(t)
	store.state.Desired = filament.StreamPaused
	if err := RunContinuous(context.Background(), cfg); !errors.Is(err, filament.ErrFenced) {
		t.Fatalf("startup race: %v", err)
	}
	if store.state.Attempt.Termination != filament.AttemptClean {
		t.Fatal("startup pause stranded the admitted attempt")
	}
	if sink.commits != 0 {
		t.Fatal("paused startup wrote to the sink")
	}
}

// A new sink can opt into key writes without changing the runner.
type keyedContinuousSink struct {
	continuousTestSink
	opened bool
	seen   filament.WritePolicy
}

func (*keyedContinuousSink) Spec() filament.SinkSpec {
	return filament.SinkSpec{Capabilities: filament.SinkCapabilities{ReusableSession: true, WritePolicies: filament.WriteCapabilities(filament.IngestionFullUpsert)}}
}

func (s *keyedContinuousSink) Open(_ context.Context, spec filament.RunSpec) error {
	s.opened = true
	s.seen = spec.WritePolicies["events"]
	return nil
}

func (s *keyedContinuousSink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	if len(opts.Policy.Keys) != 1 || opts.Policy.Keys[0] != "value" || opts.Policy.Checkpoint != filament.CheckpointAfterCommit {
		return filament.WriteReceipt{}, errors.New("unbound key policy")
	}
	return s.continuousTestSink.Apply(ctx, b, opts)
}

func TestContinuousNegotiatedUpsert(t *testing.T) {
	for _, missing := range []bool{false, true} {
		cfg, _, src, _ := continuousFixture(t)
		sink := &keyedContinuousSink{}
		cfg.Sink = sink
		plan, err := filament.PlanContinuousWrite(src.Spec(), sink.Spec(), filament.WriteUpsert)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Spec.WritePolicies = map[string]filament.WritePolicy{"events": plan.Policy}
		if !missing {
			src.keys = []string{"value"}
		}
		err = RunContinuous(context.Background(), cfg)
		if missing {
			if err == nil || sink.opened || src.ack != 0 {
				t.Fatalf("missing keys: err=%v opened=%v ack=%d", err, sink.opened, src.ack)
			}
		} else if err != nil || src.ack != 2 || sink.seen.Capability.Mode != filament.WriteUpsert {
			t.Fatalf("upsert: err=%v policy=%+v ack=%d", err, sink.seen, src.ack)
		}
	}
}

func TestContinuousRejectsWeakenedAndUnknownPolicies(t *testing.T) {
	cfg, _, _, _ := continuousFixture(t)
	cfg.Sink = &keyedContinuousSink{}
	policy := filament.IngestionFullUpsert.WritePolicy()
	policy.Capability.RequiresPK = false
	cfg.Spec.WritePolicies["events"] = policy
	if err := validateContinuous(cfg); err == nil {
		t.Fatal("weakened capability accepted")
	}
	cfg.Spec.WritePolicies = nil
	cfg.Spec.IngestionTypes = map[string]filament.IngestionType{"events": "unknown"}
	if err := validateContinuous(cfg); err == nil {
		t.Fatal("unknown intent defaulted")
	}
}

func TestContinuousRequiresExplicitWritePolicies(t *testing.T) {
	for _, intent := range []filament.IngestionType{
		"", filament.IngestionFullAppend, filament.IngestionFullUpsert,
		filament.IngestionCDCAppend, filament.IngestionCDCMerge,
	} {
		for _, key := range []string{"events", ""} {
			t.Run(string(intent)+"/"+key, func(t *testing.T) {
				cfg, _, src, sink := continuousFixture(t)
				cfg.Spec.WritePolicies = nil
				cfg.Spec.IngestionTypes = map[string]filament.IngestionType{key: intent}
				err := RunContinuous(context.Background(), cfg)
				if err == nil || !strings.Contains(err.Error(), `explicit write policy required for "events"`) {
					t.Fatalf("missing policy: %v", err)
				}
				if src.ack != 0 || sink.rows != 0 || sink.commits != 0 {
					t.Fatal("missing policy reached stream execution")
				}
			})
		}
	}
}

func (s *continuousTestSource) Schema(_ context.Context, resource string) (filament.RecordSchema, error) {
	return filament.RecordSchema{Resource: resource, PrimaryKey: s.keys, Fields: []rowmodel.Field{{Name: "value", Logical: rowmodel.LogicalString}}}, nil
}

func TestContinuousRejectsUnexpectedOperationBeforeSink(t *testing.T) {
	cfg, _, src, sink := continuousFixture(t)
	src.op = rowmodel.OpDelete
	err := RunContinuous(context.Background(), cfg)
	if err == nil || sink.rows != 0 || sink.commits != 0 || src.ack != 0 {
		t.Fatalf("err=%v rows=%d commits=%d ack=%d", err, sink.rows, sink.commits, src.ack)
	}
}

type orderedContinuousSource struct{ *continuousTestSource }

func (*orderedContinuousSource) Spec() filament.ConnectorSpec {
	return filament.ConnectorSpec{Stream: &filament.StreamCapabilities{Input: filament.InputChanges, EmitsOps: []filament.Operation{filament.OpInsert, filament.OpUpdate, filament.OpDelete}, Ordering: []filament.Ordering{filament.OrderingGlobalStrict}, Delivery: filament.DeliveryReplayableAtLeastOnce}}
}

func (s *orderedContinuousSource) OpenStream(context.Context, filament.StreamOpenOpts) (filament.StreamSession, error) {
	return s, nil
}

func (s *orderedContinuousSource) Read(ctx context.Context, out filament.StreamRecordSink, _ filament.Boundary) (filament.Coverage, error) {
	writers := map[string]arrowbatch.RowWriter{}
	for i, resource := range []string{"events", "other", "events"} {
		w := writers[resource]
		if w == nil {
			schema, _ := s.Schema(ctx, resource)
			var err error
			w, err = out.Builder(resource, 0, schema)
			if err != nil {
				return filament.Coverage{}, err
			}
			writers[resource] = w
		}
		w.String("value")
		op := []rowmodel.Operation{rowmodel.OpInsert, rowmodel.OpUpdate, rowmodel.OpDelete}[i]
		if err := w.EndRow(rowmodel.Meta{Op: op}); err != nil {
			return filament.Coverage{}, err
		}
	}
	domain := filament.DomainKey{Domain: "log", Incarnation: "source"}
	position := filament.Position{Codec: "opaque", Value: []byte("position")}
	if err := out.Control(ctx, filament.Control{Kind: filament.ProgressBoundary, Domain: domain, Position: position}); err != nil {
		return filament.Coverage{}, err
	}
	return filament.Coverage{Positions: filament.DomainPositions{domain: position}}, nil
}

type orderedContinuousSink struct {
	continuousTestSink
	resources []string
	ops       []filament.Operation
}

func (*orderedContinuousSink) Spec() filament.SinkSpec {
	return filament.SinkSpec{Capabilities: filament.SinkCapabilities{ReusableSession: true, WritePolicies: filament.WriteCapabilities(filament.IngestionCDCMerge)}}
}

func (s *orderedContinuousSink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	if len(opts.Policy.Keys) != 1 || opts.Policy.Keys[0] != "value" {
		return filament.WriteReceipt{}, errors.New("missing key binding")
	}
	for i := range b.NumRows() {
		s.resources = append(s.resources, b.Resource)
		s.ops = append(s.ops, b.Op(i))
	}
	return s.continuousTestSink.Apply(ctx, b, opts)
}

func (*orderedContinuousSink) Commit(context.Context) error {
	return nil
}

func TestContinuousNegotiatedMergePreservesCrossResourceOrder(t *testing.T) {
	cfg, _, src, _ := continuousFixture(t)
	src.keys = []string{"value"}
	cfg.Source = &orderedContinuousSource{src}
	sink := &orderedContinuousSink{}
	cfg.Sink = sink
	cfg.MaxEpochs = 1
	cfg.Spec.Resources = []string{"events", "other"}
	plan, err := filament.PlanContinuousWrite(cfg.Source.Spec(), sink.Spec(), filament.WriteMerge)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Spec.WritePolicies = map[string]filament.WritePolicy{"": plan.Policy}
	cfg.Schemas["other"] = rowmodel.Schema{}
	if err := RunContinuous(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sink.resources, []string{"events", "other", "events"}) || !slices.Equal(sink.ops, []filament.Operation{filament.OpInsert, filament.OpUpdate, filament.OpDelete}) || src.ack != 1 {
		t.Fatalf("resources=%v ops=%v ack=%d", sink.resources, sink.ops, src.ack)
	}
}

func TestContinuousPassesSourceConnectionIdentity(t *testing.T) {
	cfg, _, src, _ := continuousFixture(t)
	cfg.Spec.SourceConnectionID = "source-connection"
	if err := RunContinuous(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if src.sourceConnectionID != cfg.Spec.SourceConnectionID {
		t.Fatalf("stream connection ID = %q", src.sourceConnectionID)
	}
}

// A discovery schema can contain only transport fields; the first source batch
// supplies the inferred payload columns. Ensure those reach the sink before Apply.
type inferredSchemaSink struct {
	*continuousTestSink
	ensured rowmodel.Schema
	calls   int
	reject  bool
}

func (s *inferredSchemaSink) EnsureSchema(_ context.Context, _ string, schema rowmodel.Schema) error {
	s.calls++
	if s.reject && len(schema.Fields) > 0 {
		return errors.New("inferred schema rejected")
	}
	s.ensured = schema.Clone()
	return nil
}

func (s *inferredSchemaSink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	if !arrowbatch.Schema(s.ensured).Equal(b.Rows().Schema()) {
		return filament.WriteReceipt{}, errors.New("Apply called before actual schema was ensured")
	}
	return s.continuousTestSink.Apply(ctx, b, opts)
}

// A stream materializes the same lineage columns as a bounded run.
func TestContinuousMaterializesAuditColumns(t *testing.T) {
	lineage := []string{rowmodel.AuditRunIDField, rowmodel.AuditRunStartedAtField}
	change := append(slices.Clone(lineage), rowmodel.AuditOperationField, rowmodel.AuditSourcePositionField, rowmodel.AuditSequenceField)
	for _, tc := range []struct {
		ingestion filament.IngestionType
		want      []string
	}{
		{filament.IngestionFullAppend, lineage},
		{filament.IngestionCDCMerge, change},
		{filament.IngestionCDCAppend, change},
	} {
		cfg, _, _, sink := continuousFixture(t)
		cfg.Spec.IngestionTypes = map[string]filament.IngestionType{"events": tc.ingestion}
		typed := &inferredSchemaSink{continuousTestSink: sink}
		cfg.Sink = typed
		if err := RunContinuous(t.Context(), cfg); err != nil {
			t.Fatalf("%s: %v", tc.ingestion, err)
		}
		got := []string{}
		for _, f := range typed.ensured.Fields {
			got = append(got, f.Name)
		}
		if want := append([]string{"value"}, tc.want...); !slices.Equal(got, want) {
			t.Fatalf("%s: ensured columns %v, want %v", tc.ingestion, got, want)
		}
	}
}

func TestContinuousEnsuresInferredSchemaBeforeApply(t *testing.T) {
	for _, reject := range []bool{false, true} {
		cfg, store, src, sink := continuousFixture(t)
		typed := &inferredSchemaSink{continuousTestSink: sink, reject: reject}
		cfg.Sink = typed
		err := RunContinuous(t.Context(), cfg)
		if reject {
			if err == nil || sink.commits != 0 || src.ack != 0 || store.cert != nil {
				t.Fatalf("schema failure advanced progress: %v", err)
			}
		} else if err != nil || typed.calls != 2 || sink.commits != 2 {
			t.Fatalf("schema preparation calls=%d commits=%d: %v", typed.calls, sink.commits, err)
		}
	}
}

type finiteContinuousSink struct {
	continuousTestSink
	closed   int
	closeErr error
	run      filament.RunSpec
}

func (s *finiteContinuousSink) Spec() filament.SinkSpec {
	spec := s.continuousTestSink.Spec()
	spec.Capabilities.ReusableSession = false
	return spec
}

func (s *finiteContinuousSink) Open(_ context.Context, r filament.RunSpec) error {
	s.run = r
	return nil
}
func (s *finiteContinuousSink) Close(context.Context) error { s.closed++; return s.closeErr }

func TestContinuousUsesFreshFiniteSinks(t *testing.T) {
	for _, phase := range []string{"success", "commit failure", "close failure"} {
		t.Run(phase, func(t *testing.T) {
			cfg, store, src, _ := continuousFixture(t)
			first := &finiteContinuousSink{}
			second := &finiteContinuousSink{}
			if phase == "commit failure" {
				first.fail = true
			}
			if phase == "close failure" {
				first.closeErr = errors.New("close uncertain")
			}
			created := 0
			cfg.Sink = first
			cfg.NewSink = func() (filament.Sink, error) { created++; return second, nil }
			err := RunContinuous(context.Background(), cfg)
			if phase != "success" {
				if err == nil || src.ack != 0 || store.cert != nil || created != 0 {
					t.Fatalf("failed boundary advanced: err=%v ack=%d cert=%v created=%d", err, src.ack, store.cert, created)
				}

				want := filament.AttemptClean
				if phase == "close failure" {
					want = filament.AttemptUnproven
				}
				if got := errors.Is(err, ErrCleanupUnproven); got != (phase == "close failure") {
					t.Fatalf("unproven cleanup reported %v: %v", got, err)
				}
				if store.state.Attempt.Termination != want || store.state.Attempt.Reason == "" {
					t.Fatalf("termination=%v reason=%q want=%v with a reason", store.state.Attempt.Termination, store.state.Attempt.Reason, want)
				}
				if first.closed != 1 {
					t.Fatalf("close calls=%d", first.closed)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if src.ack != 2 || created != 1 || first.commits != 1 || second.commits != 1 || first.closed != 1 || second.closed != 1 {
				t.Fatalf("acks=%d created=%d commits=%d/%d closes=%d/%d", src.ack, created, first.commits, second.commits, first.closed, second.closed)
			}
			if first.run.Run != cfg.Spec.Run || second.run.Run != cfg.Spec.Run || first.run.SinkWriteID == second.run.SinkWriteID || first.run.StreamAttempt != nil || second.run.StreamAttempt != nil {
				t.Fatal("write identities leaked or reused")
			}
		})
	}
}

type specSink struct {
	filament.Sink
	spec filament.SinkSpec
}

func (s specSink) Spec() filament.SinkSpec { return s.spec }

type boundedSink struct{ specSink }

func (boundedSink) EpochBoundary(cfg filament.Config) (filament.Boundary, error) {
	if cfg.Duration("interval") <= 0 {
		return filament.Boundary{}, errors.New("interval required")
	}
	return filament.Boundary{MaxWait: cfg.Duration("interval"), MaxAge: cfg.Duration("interval")}, nil
}

func TestContinuousBoundaryAmortizesFreshSessions(t *testing.T) {
	boundary := func(options filament.RunOptions, sink filament.Sink, cfg map[string]any) filament.Boundary {
		t.Helper()
		b, err := continuousBoundary(options, sink, filament.NewConfig(cfg))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	single := specSink{}
	reusable := specSink{spec: filament.SinkSpec{Capabilities: filament.SinkCapabilities{ReusableSession: true}}}
	if got := boundary(filament.RunOptions{}, single, nil); got.MaxWait != 30*time.Second || got.MaxAge != 30*time.Second || got.MaxRecords != 100_000 {
		t.Fatal(got)
	}
	if got := boundary(filament.RunOptions{}, reusable, nil); got.MaxWait != time.Second || got.MaxAge != time.Second || got.MaxRecords != 1000 {
		t.Fatal(got)
	}
	custom := filament.Boundary{MaxRecords: 10, MaxWait: 2 * time.Second}
	if got := boundary(filament.RunOptions{EpochBoundary: &custom}, single, nil); got != custom {
		t.Fatal(got)
	}
	preferred := filament.Boundary{MaxRecords: 1_000_000, MaxWait: time.Minute, MaxAge: time.Minute}
	tuned := specSink{spec: filament.SinkSpec{Capabilities: filament.SinkCapabilities{PreferredEpochBoundary: &preferred}}}
	if got := boundary(filament.RunOptions{}, tuned, nil); got != preferred {
		t.Fatal(got)
	}
	if got := boundary(filament.RunOptions{EpochBoundary: &custom}, tuned, nil); got != custom {
		t.Fatal(got)
	}
	configured := boundedSink{tuned}
	if got := boundary(filament.RunOptions{}, configured, map[string]any{"interval": "5m"}); got.MaxWait != 5*time.Minute || got.MaxAge != 5*time.Minute {
		t.Fatal(got)
	}
	if got := boundary(filament.RunOptions{EpochBoundary: &custom}, configured, map[string]any{"interval": "5m"}); got != custom {
		t.Fatal(got)
	}
	if _, err := continuousBoundary(filament.RunOptions{}, configured, filament.NewConfig(nil)); err == nil {
		t.Fatal("expected configured boundary error")
	}
}

// A stream applies its route's transform, and its destination takes the
// transformed layout whether the planned schema is complete or the first batch
// supplies the columns the transform reads.
func TestContinuousAppliesTransform(t *testing.T) {
	planned := rowmodel.Schema{Resource: "events", Fields: []rowmodel.Field{{Name: "value", Logical: rowmodel.LogicalString}}}
	for _, tc := range []struct {
		name   string
		schema rowmodel.Schema
		calls  int
	}{
		// The transform cannot compile before the first batch, so only the
		// pipeline prepares the destination.
		{"inferred", rowmodel.Schema{}, 1},
		{"planned", planned, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, _, sink := continuousFixture(t)
			cfg.Spec.Transform = `{"version":1,"resources":{"events":{"steps":[{"rename":{"value":"label"}}]}}}`
			cfg.Schemas["events"] = tc.schema
			typed := &inferredSchemaSink{continuousTestSink: sink}
			cfg.Sink = typed
			if err := RunContinuous(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			if len(typed.ensured.Fields) == 0 || typed.ensured.Fields[0].Name != "label" || typed.calls != tc.calls || sink.commits != 2 {
				t.Fatalf("ensured %v in %d calls, commits=%d", typed.ensured.Fields, typed.calls, sink.commits)
			}
		})
	}
}

// A transform that calls alchemy fails the attempt before any destination
// write on a worker without alchemy.
func TestContinuousTransformWithoutAlchemyFails(t *testing.T) {
	cfg, store, src, sink := continuousFixture(t)
	cfg.Spec.Transform = `{"version":1,"resources":{"events":{"steps":[{"alchemy":{"function":"fn","version":1}}]}}}`
	err := RunContinuous(t.Context(), cfg)
	if err == nil || !strings.Contains(err.Error(), "alchemy is not configured") || sink.rows != 0 || src.ack != 0 || store.cert != nil {
		t.Fatalf("err=%v rows=%d ack=%d", err, sink.rows, src.ack)
	}
}

type truncatingSink struct {
	continuousTestSink
	truncated []string
}

func (s *truncatingSink) Truncate(_ context.Context, resource string) error {
	s.truncated = append(s.truncated, resource)
	return nil
}

// The runner's boundary wrapper must keep a sink's baseline contract visible
// to the pipeline, and pass truncates through.
func TestBoundarySinkForwardsBaselineTruncate(t *testing.T) {
	inner := &truncatingSink{}
	wrapped, ok := newBoundarySink(inner, nil).(filament.BaselineSink)
	if !ok {
		t.Fatal("boundary sink hides the baseline contract")
	}
	if err := wrapped.Truncate(context.Background(), "events"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(inner.truncated, []string{"events"}) {
		t.Fatalf("truncated = %v", inner.truncated)
	}
	// A sink without the contract keeps its rows.
	plain := newBoundarySink(&continuousTestSink{}, nil).(filament.BaselineSink)
	if err := plain.Truncate(context.Background(), "events"); err != nil {
		t.Fatal(err)
	}
}

type optionsSink struct {
	continuousTestSink
	opts filament.ApplyOptions
}

func (s *optionsSink) Apply(_ context.Context, _ *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	s.opts = opts
	return filament.WriteReceipt{}, nil
}

type optionsBaselineSink struct{ optionsSink }

func (*optionsBaselineSink) Truncate(context.Context, string) error { return nil }

// Every boundary sink shows the pipeline the baseline contract, so it keeps
// known new keys from a sink that never signed up for them.
func TestBoundarySinkPassesKnownNewKeysToBaselineSinksOnly(t *testing.T) {
	plain, baseline := &optionsSink{}, &optionsBaselineSink{}
	marked := filament.ApplyOptions{Policy: filament.WritePolicy{Resource: "events"}, KnownNewKeys: true, Landing: "events/1"}
	for _, sink := range []filament.Sink{plain, baseline} {
		if _, err := newBoundarySink(sink, nil).Apply(t.Context(), nil, marked); err != nil {
			t.Fatal(err)
		}
	}
	if plain.opts.KnownNewKeys || plain.opts.Landing != "" || plain.opts.Policy.Resource != "events" {
		t.Fatalf("plain sink got %+v", plain.opts)
	}
	if !baseline.opts.KnownNewKeys || baseline.opts.Landing != "events/1" {
		t.Fatalf("baseline sink got %+v", baseline.opts)
	}
}

// A source is told which destinations keep their rows: the merged ones behind
// a sink that cannot empty a table.
func TestRetainedResources(t *testing.T) {
	merge := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
	history := filament.WritePolicyForIngestion(filament.IngestionCDCAppend)
	cfg := ContinuousConfig{Spec: filament.RunSpec{Resources: []string{"a", "b", "c"}, WritePolicies: map[string]filament.WritePolicy{"": merge, "b": history}}}
	if got := retainedResources(cfg); len(got) != 2 || !got["a"] || !got["c"] {
		t.Fatalf("retained = %v", got)
	}
	cfg.truncates = true
	if got := retainedResources(cfg); len(got) != 0 {
		t.Fatalf("retained behind a sink that truncates = %v", got)
	}
	if got := appendedResources(cfg); len(got) != 1 || !got["b"] {
		t.Fatalf("appended = %v", got)
	}
}

// failedOpenSource returns its session's nil pointer beside the error, as a
// source that returns a constructor's results does.
type failedOpenSource struct {
	*continuousTestSource
	err error
}

func (s *failedOpenSource) OpenStream(context.Context, filament.StreamOpenOpts) (filament.StreamSession, error) {
	var none *continuousTestSource
	return none, s.err
}

func TestContinuousFailedOpenKeepsItsError(t *testing.T) {
	cfg, _, src, _ := continuousFixture(t)
	refused := errors.New("position is incomparable")
	cfg.Source = &failedOpenSource{continuousTestSource: src, err: refused}
	if err := RunContinuous(t.Context(), cfg); !errors.Is(err, refused) {
		t.Fatalf("run = %v, want %v", err, refused)
	}
}

func TestPartialUpdatesRequireSupportedModeAndNoTransform(t *testing.T) {
	merge := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
	caps := filament.SinkCapabilities{PartialUpdateModes: []filament.WriteMode{filament.WriteMerge, filament.WriteUpsert}}
	cfg := ContinuousConfig{
		Sink: specSink{spec: filament.SinkSpec{Capabilities: caps}},
		Spec: filament.RunSpec{
			Resources: []string{"jobs", "events", "history", "upserts"},
			WritePolicies: map[string]filament.WritePolicy{
				"":        merge,
				"events":  merge,
				"history": filament.WritePolicyForIngestion(filament.IngestionCDCAppend),
				"upserts": filament.WritePolicyForIngestion(filament.IngestionIncrementalUpsert),
			},
			Transform: `{"version":1,"resources":{"events":{"steps":[{"compute":{"note":{"upper":[{"col":"note"}]}}}]}}}`,
		},
	}
	if err := prepareContinuousTransform(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := partialUpdateResources(cfg); len(got) != 1 || !got["jobs"] {
		t.Fatalf("partial resources = %v", got)
	}
	cfg.Sink = specSink{}
	if got := partialUpdateResources(cfg); len(got) != 0 {
		t.Fatalf("unsupported sink admitted %v", got)
	}
}

type drainingTestSource struct {
	*continuousTestSource
	target int
	reads  int
}

func (s *drainingTestSource) OpenStream(context.Context, filament.StreamOpenOpts) (filament.StreamSession, error) {
	return s, nil
}

func (s *drainingTestSource) DrainComplete(context.Context) (bool, error) {
	if s.produced != s.ack {
		return false, errors.New("checked completion before acknowledgement")
	}
	return s.reads >= s.target, nil
}

func (s *drainingTestSource) Read(ctx context.Context, out filament.StreamRecordSink, b filament.Boundary) (filament.Coverage, error) {
	s.reads++
	if s.reads > s.target {
		return filament.Coverage{}, errors.New("read past drain target")
	}
	if s.reads%2 == 1 {
		return filament.Coverage{}, nil
	}
	return s.continuousTestSource.Read(ctx, out, b)
}

func TestDrainEpochs(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		target, begins, commits int
	}{
		{"already caught up", 0, 0, 0},
		{"keepalive only", 1, 1, 0},
		{"transaction at target", 4, 2, 2},
		{"keepalive after transaction", 3, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, store, src, sink := continuousFixture(t)
			source := &drainingTestSource{continuousTestSource: src, target: tc.target}
			cfg.Source = source
			cfg.DrainToHead = true
			cfg.MaxEpochs = 0
			if err := RunContinuous(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			if source.reads != tc.target || int(sink.ref.Epoch) != tc.begins || sink.commits != tc.commits || len(store.revisions) != tc.commits || src.ack != tc.commits {
				t.Fatalf("reads=%d begins=%d commits=%d certificates=%d acks=%d", source.reads, sink.ref.Epoch, sink.commits, len(store.revisions), src.ack)
			}
		})
	}
}

func TestDrainRequiresSessionSupport(t *testing.T) {
	cfg, _, _, sink := continuousFixture(t)
	cfg.DrainToHead = true
	cfg.MaxEpochs = 0
	if err := RunContinuous(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "cannot drain") || sink.ref.Epoch != 0 {
		t.Fatalf("err=%v begins=%d", err, sink.ref.Epoch)
	}
}
