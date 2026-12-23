package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/streamkit"
)

func TestStreamWorkerClaimIsExclusive(t *testing.T) {
	f := newRuntimeFixture(t)
	a := f.start(t)
	ctx := context.Background()
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() { <-start; results <- f.store.ClaimStreamAttempt(ctx, a.Lease) }()
	}
	close(start)
	successes := 0
	for range 2 {
		err := <-results
		if err == nil {
			successes++
		} else if !errors.Is(err, filament.ErrFenced) {
			t.Fatal(err)
		}
	}
	if successes != 1 {
		t.Fatalf("claims=%d", successes)
	}
	if err := f.store.EndAttempt(ctx, filament.EndAttemptRequest{Lease: a.Lease, Termination: filament.AttemptClean}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ClaimStreamAttempt(ctx, a.Lease); !errors.Is(err, filament.ErrFenced) {
		t.Fatalf("ended claim: %v", err)
	}
}

func TestStreamStopRetiresOnlyUnclaimedDispatch(t *testing.T) {
	for _, claimed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unclaimed", true: "claimed"}[claimed], func(t *testing.T) {
			f := newRuntimeFixture(t)
			a := f.start(t)
			ctx := context.Background()
			if claimed {
				if err := f.store.ClaimStreamAttempt(ctx, a.Lease); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.store.SetDesiredState(ctx, filament.DesiredStateChange{StreamStateRequest: f.activation.StreamStateRequest, ExpectedRevision: f.state.Revision, Desired: filament.StreamStopped}); err != nil {
				t.Fatal(err)
			}
			if err := f.store.RetireUnclaimedAttempt(ctx, a.Lease); err != nil {
				t.Fatal(err)
			}
			state, err := f.store.LoadStreamState(ctx, f.activation.StreamStateRequest)
			if err != nil {
				t.Fatal(err)
			}
			if claimed {
				if state.Attempt.EndedAt != nil {
					t.Fatal("retired a worker that could still be writing")
				}
				return
			}
			if state.Attempt.EndedAt == nil || state.Attempt.Termination != filament.AttemptClean {
				t.Fatal("unclaimed dispatch not retired")
			}
			r, err := f.store.LoadRun(ctx, f.request.Tenant, f.request.Run)
			if err != nil || r.Status != filament.RunCompleted || r.EndedAt == nil {
				t.Fatalf("stopped run: %+v %v", r, err)
			}
			if err := f.store.ClaimStreamAttempt(ctx, a.Lease); !errors.Is(err, filament.ErrFenced) {
				t.Fatalf("late delivery: %v", err)
			}
		})
	}
}

func TestPendingStreamRunsExcludesDeletedPipeline(t *testing.T) {
	f := newRuntimeFixture(t)
	ctx := context.Background()
	runs, err := f.store.PendingStreamRuns(ctx, "", 100)
	if err != nil || len(runs) != 1 || runs[0].Run != f.request.Run {
		t.Fatalf("pending before delete = %v, %v", runs, err)
	}
	if err := f.store.DeletePipeline(ctx, f.request.Tenant, f.activation.Spec.PipelineID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		runs, err = f.store.PendingStreamRuns(ctx, "", 100)
		if err != nil || len(runs) != 0 {
			t.Fatalf("pending after delete = %v, %v", runs, err)
		}
	}
	if _, err := f.store.LoadRun(ctx, f.request.Tenant, f.request.Run); err != nil {
		t.Fatalf("pipeline deletion should retain run history: %v", err)
	}
}

// A run submitted against a live stream waits as its successor, the live run
// drains, and the successor takes over the generation with the revised
// membership: a new table pending, a resynced one back to pending, and the
// epoch that certifies their baselines admits them.
func TestStreamSuccessorHandover(t *testing.T) {
	ctx := context.Background()
	store, desired, versions := admissionFixture(t)
	codecs := &streamkit.Registry{}
	if err := codecs.Register("counter", 0, streamkit.Uint64Codec{}); err != nil {
		t.Fatal(err)
	}
	store.ConfigureStreamCodecs(codecs)
	continuousRun := func(version string, resources, resync []string) filament.RunState {
		run := admissionRun(version, desired.Route, filament.RunRequested)
		run.Request.Options.Execution = filament.ExecutionContinuous
		run.Request.SourceConnectionID, run.Request.SinkConnectionID = connectionOne, connectionTwo
		run.Request.Resources, run.Request.Resync = resources, resync
		return run
	}
	first := continuousRun(versions[0], []string{"events"}, nil)
	if err := store.CreateRunWithReplicationStream(ctx, first, desired); err != nil {
		t.Fatal(err)
	}
	stream, err := store.ResolveReplicationStream(ctx, desired)
	if err != nil {
		t.Fatal(err)
	}
	key := filament.StreamStateRequest{Tenant: tenantA, Stream: filament.StreamRef{ID: stream.ID, Generation: stream.Generation}}
	state, err := store.LoadStreamState(ctx, key)
	if err != nil || state.Run != first.Run {
		t.Fatalf("activation: %+v %v", state, err)
	}
	attempt, err := store.StartAttempt(ctx, filament.StartAttemptRequest{Tenant: tenantA, Stream: key.Stream, Run: first.Run, ExecutionID: uuid.NewString(), PipelineVersionID: versions[0], Route: desired.Route, ExpectedRevision: state.Revision, TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ClaimStreamAttempt(ctx, attempt.Lease); err != nil {
		t.Fatal(err)
	}

	second := continuousRun(versions[1], []string{"events", "orders"}, []string{"events"})
	successor := desired
	successor.ID, successor.CreatedFromPipelineVersionID = uuid.NewString(), versions[1]
	if err := store.CreateRunWithReplicationStream(ctx, second, successor); err != nil {
		t.Fatal(err)
	}
	if r, err := store.LoadRun(ctx, tenantA, second.Run); err != nil || r.Status != filament.RunScheduled {
		t.Fatalf("successor must wait as scheduled: %+v %v", r, err)
	}
	if state, err = store.LoadStreamState(ctx, key); err != nil || state.Run != first.Run || state.Desired != filament.StreamStopped {
		t.Fatalf("live run must be asked to stop: %+v %v", state, err)
	}
	if err := store.EndAttempt(ctx, filament.EndAttemptRequest{Lease: attempt.Lease, Termination: filament.AttemptClean}); err != nil {
		t.Fatal(err)
	}

	if r, err := store.LoadRun(ctx, tenantA, first.Run); err != nil || r.Status != filament.RunCompleted || r.EndedAt == nil {
		t.Fatalf("drained run: %+v %v", r, err)
	}
	if r, err := store.LoadRun(ctx, tenantA, second.Run); err != nil || r.Status != filament.RunRequested {
		t.Fatalf("promoted successor: %+v %v", r, err)
	}
	state, err = store.LoadStreamState(ctx, key)
	if err != nil || state.Run != second.Run || state.Desired != filament.StreamEnabled || state.PipelineVersionID != versions[1] {
		t.Fatalf("handover: %+v %v", state, err)
	}
	if state.Membership["events"] != filament.ReplicationStreamResourcePending || state.Membership["orders"] != filament.ReplicationStreamResourcePending {
		t.Fatalf("membership after handover: %v", state.Membership)
	}
	pending, err := store.PendingStreamRuns(ctx, "", 10)
	if err != nil || len(pending) != 1 || pending[0].Run != second.Run {
		t.Fatalf("pending runs: %+v %v", pending, err)
	}

	attempt, err = store.StartAttempt(ctx, filament.StartAttemptRequest{Tenant: tenantA, Stream: key.Stream, Run: second.Run, ExecutionID: uuid.NewString(), PipelineVersionID: versions[1], Route: desired.Route, ExpectedRevision: state.Revision, TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	ref := filament.EpochRef{Attempt: attempt.Lease.Attempt, Epoch: 1, MembershipRevision: state.MembershipRevision}
	commit := handoverEpoch(t, ref, versions[1], []string{"events", "orders"})
	if _, err := store.CommitEpoch(ctx, commit); err != nil {
		t.Fatalf("baseline epoch: %v", err)
	}
	after, err := store.LoadStreamState(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if after.Membership["events"] != filament.ReplicationStreamResourceActive || after.Membership["orders"] != filament.ReplicationStreamResourceActive || after.MembershipRevision != state.MembershipRevision+1 {
		t.Fatalf("activation by epoch: %v revision %d -> %d", after.Membership, state.MembershipRevision, after.MembershipRevision)
	}
	// The next epoch carries the stale revision and is refused.
	stale := handoverEpoch(t, filament.EpochRef{Attempt: attempt.Lease.Attempt, Epoch: 2, MembershipRevision: state.MembershipRevision}, versions[1], nil)
	if _, err := store.CommitEpoch(ctx, stale); !errors.Is(err, filament.ErrMembershipChanged) {
		t.Fatalf("stale revision: %v", err)
	}
}

// Stopping a stream on purpose withdraws a waiting successor.
// A table that is read again in full, or comes back after it was removed, must
// not resume the baseline it had, nor hand its sink the evidence certified with
// it. Every other table keeps its progress and evidence.
func TestStreamResetDropsBaselineProgress(t *testing.T) {
	ctx := context.Background()
	store, desired, versions := admissionFixture(t)
	codecs := &streamkit.Registry{}
	if err := codecs.Register("counter", 0, streamkit.Uint64Codec{}); err != nil {
		t.Fatal(err)
	}
	store.ConfigureStreamCodecs(codecs)
	log := filament.DomainKey{Incarnation: "source", Domain: "log"}
	var key filament.StreamStateRequest
	// admit hands the stream to a new run and returns its state.
	admit := func(version string, resources, resync []string) filament.StreamState {
		t.Helper()
		run := admissionRun(version, desired.Route, filament.RunRequested)
		run.Request.Options.Execution = filament.ExecutionContinuous
		run.Request.SourceConnectionID, run.Request.SinkConnectionID = connectionOne, connectionTwo
		run.Request.Resources, run.Request.Resync = resources, resync
		next := desired
		next.ID, next.CreatedFromPipelineVersionID = uuid.NewString(), version
		if err := store.CreateRunWithReplicationStream(ctx, run, next); err != nil {
			t.Fatal(err)
		}
		stream, err := store.ResolveReplicationStream(ctx, desired)
		if err != nil {
			t.Fatal(err)
		}
		key = filament.StreamStateRequest{Tenant: tenantA, Stream: filament.StreamRef{ID: stream.ID, Generation: stream.Generation}}
		state, err := store.LoadStreamState(ctx, key)
		if err != nil || state.Run != run.Run {
			t.Fatalf("admitted: %+v %v", state, err)
		}
		return state
	}
	// progress stores an unfinished cursor and sink evidence for each table.
	progress := func(tables ...string) {
		t.Helper()
		positions := filament.DomainPositions{log: {Codec: "counter", Value: []byte("1")}}
		evidence := map[string]filament.ReceiptEvidence{}
		for _, table := range tables {
			positions[streamkit.BaselineDomain(log, table)] = filament.Position{Codec: "baseline", Value: []byte(table)}
			evidence[table] = filament.ReceiptEvidence{Format: "test", Version: 1, Payload: []byte(table)}
		}
		data, err := json.Marshal(positions)
		if err != nil {
			t.Fatal(err)
		}
		proof, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Pool().Exec(ctx, "UPDATE stream_epochs SET positions=$2, evidence=$3 WHERE stream_id=$1", key.Stream.ID, data, proof); err != nil {
			t.Fatal(err)
		}
	}
	held := func(state filament.StreamState, want ...string) {
		t.Helper()
		if len(state.CommittedPositions) != len(want)+1 {
			t.Fatalf("positions = %v, want the log and %v", state.CommittedPositions, want)
		}
		if len(state.CommittedEvidence) != len(want) {
			t.Fatalf("evidence = %v, want %v", state.CommittedEvidence, want)
		}
		for _, table := range want {
			if _, ok := state.CommittedPositions[streamkit.BaselineDomain(log, table)]; !ok {
				t.Fatalf("%s lost its progress: %v", table, state.CommittedPositions)
			}
			if _, ok := state.CommittedEvidence[table]; !ok {
				t.Fatalf("%s lost its evidence: %v", table, state.CommittedEvidence)
			}
		}
	}

	state := admit(versions[0], []string{"events", "orders", "users"}, nil)
	attempt, err := store.StartAttempt(ctx, filament.StartAttemptRequest{Tenant: tenantA, Stream: key.Stream, Run: state.Run, ExecutionID: uuid.NewString(), PipelineVersionID: versions[0], Route: desired.Route, ExpectedRevision: state.Revision, TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	ref := filament.EpochRef{Attempt: attempt.Lease.Attempt, Epoch: 1, MembershipRevision: state.MembershipRevision}
	if _, err := store.CommitEpoch(ctx, handoverEpoch(t, ref, versions[0], nil)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndAttempt(ctx, filament.EndAttemptRequest{Lease: attempt.Lease, Termination: filament.AttemptClean}); err != nil {
		t.Fatal(err)
	}

	progress("events", "orders", "users")
	held(admit(versions[1], []string{"events", "users"}, []string{"events"}), "orders", "users")
	// events is already pending here, so its status does not change again.
	progress("events", "orders", "users")
	held(admit(versions[1], []string{"events", "users"}, []string{"events"}), "orders", "users")
	held(admit(versions[1], []string{"events", "orders", "users"}, nil), "users")
}

func TestStreamStopCancelsSuccessor(t *testing.T) {
	ctx := context.Background()
	store, desired, versions := admissionFixture(t)
	run := func(version string) filament.RunState {
		r := admissionRun(version, desired.Route, filament.RunRequested)
		r.Request.Options.Execution = filament.ExecutionContinuous
		r.Request.SourceConnectionID, r.Request.SinkConnectionID = connectionOne, connectionTwo
		r.Request.Resources = []string{"events"}
		return r
	}
	first := run(versions[0])
	if err := store.CreateRunWithReplicationStream(ctx, first, desired); err != nil {
		t.Fatal(err)
	}
	stream, err := store.ResolveReplicationStream(ctx, desired)
	if err != nil {
		t.Fatal(err)
	}
	key := filament.StreamStateRequest{Tenant: tenantA, Stream: filament.StreamRef{ID: stream.ID, Generation: stream.Generation}}
	state, err := store.LoadStreamState(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := store.StartAttempt(ctx, filament.StartAttemptRequest{Tenant: tenantA, Stream: key.Stream, Run: first.Run, ExecutionID: uuid.NewString(), PipelineVersionID: versions[0], Route: desired.Route, ExpectedRevision: state.Revision, TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ClaimStreamAttempt(ctx, attempt.Lease); err != nil {
		t.Fatal(err)
	}
	second := run(versions[1])
	successor := desired
	successor.ID, successor.CreatedFromPipelineVersionID = uuid.NewString(), versions[1]
	if err := store.CreateRunWithReplicationStream(ctx, second, successor); err != nil {
		t.Fatal(err)
	}
	if state, err = store.LoadStreamState(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := store.SetDesiredState(ctx, filament.DesiredStateChange{StreamStateRequest: key, ExpectedRevision: state.Revision, Desired: filament.StreamStopped}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndAttempt(ctx, filament.EndAttemptRequest{Lease: attempt.Lease, Termination: filament.AttemptClean}); err != nil {
		t.Fatal(err)
	}
	if r, err := store.LoadRun(ctx, tenantA, second.Run); err != nil || r.Status != filament.RunCanceled {
		t.Fatalf("successor after stop: %+v %v", r, err)
	}
	if state, err = store.LoadStreamState(ctx, key); err != nil || state.Run != first.Run || state.Desired != filament.StreamStopped {
		t.Fatalf("stopped stream: %+v %v", state, err)
	}
}

func handoverEpoch(t *testing.T, ref filament.EpochRef, version string, activated []string) filament.EpochCommit {
	t.Helper()
	p, err := pipeline.NewStream(pipeline.Config{Sink: &epochTestSink{bound: ref}, WritePolicies: map[string]filament.WritePolicy{"": filament.WritePolicyForIngestion(filament.IngestionFullReplace)}}, filament.OrderingNone)
	if err != nil {
		t.Fatal(err)
	}
	p.Start(context.Background())
	if err := p.BindEpoch(ref); err != nil {
		t.Fatal(err)
	}
	c := rowmodel.Control{Kind: rowmodel.ProgressBoundary, Domain: rowmodel.DomainKey{Incarnation: "source", Domain: "log"}, Position: rowmodel.Position{Codec: "counter", Value: []byte(strconv.FormatInt(ref.Epoch*10, 10))}}
	if _, err := p.Barrier(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	completion, err := p.SealEpoch()
	if err != nil {
		t.Fatal(err)
	}
	p.CloseIngest(nil)
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	return filament.EpochCommit{Certificate: filament.EpochCertificate{FormatVersion: filament.EpochCertificateFormatVersion, Tenant: tenantA, Ref: ref, PipelineVersionID: version, Coverage: filament.Coverage{Positions: filament.DomainPositions{c.Domain: c.Position}, Activated: activated}}, Completion: completion}
}

func TestBoundedCDCActivation(t *testing.T) {
	ctx := t.Context()
	store, desired, versions := admissionFixture(t)
	codecs := &streamkit.Registry{}
	if err := codecs.Register("counter", 0, streamkit.Uint64Codec{}); err != nil {
		t.Fatal(err)
	}
	store.ConfigureStreamCodecs(codecs)
	for i, version := range versions {
		run := admissionRun(version, desired.Route, filament.RunRequested)
		run.Request.Options = filament.RunOptions{Execution: filament.ExecutionBounded, DrainToHead: true}
		run.Request.IngestionTypes = map[string]filament.IngestionType{"events": filament.IngestionCDCAppend}
		run.Request.Resources = []string{"events"}
		run.Request.SourceConnectionID, run.Request.SinkConnectionID = connectionOne, connectionTwo
		desired.CreatedFromPipelineVersionID = version
		if err := store.CreateRunWithReplicationStream(ctx, run, desired); err != nil {
			t.Fatal(err)
		}
		if legacy, err := store.LegacyCDC(ctx, run.Request); err != nil || legacy != nil {
			t.Fatalf("legacy=%v err=%v", legacy, err)
		}
		if pending, err := store.PendingStreamRuns(ctx, "", 10); err != nil || len(pending) != 0 {
			t.Fatalf("supervisor saw %d runs err=%v", len(pending), err)
		}
		state, err := store.LoadRun(ctx, tenantA, run.Run)
		if err != nil {
			t.Fatal(err)
		}
		req, err := state.StreamStateRequest()
		if err != nil {
			t.Fatal(err)
		}
		a, err := store.ClaimBoundedAttempt(ctx, req, run.Run, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ClaimBoundedAttempt(ctx, req, run.Run, time.Minute); !errors.Is(err, filament.ErrTakeoverBlocked) {
			t.Fatalf("duplicate claim: %v", err)
		}
		stream, err := store.LoadStreamState(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 && (stream.LastEpoch == nil || stream.LastEpoch.Epoch != 1 || len(stream.CommittedPositions) != 1) {
			t.Fatalf("lost progress: %+v", stream)
		}
		f := runtimeFixture{store: store, state: stream, request: filament.StartAttemptRequest{PipelineVersionID: version}}
		if _, err := store.CommitEpoch(ctx, f.epoch(t, a, int64(i+1), strconv.Itoa(i+1))); err != nil {
			t.Fatal(err)
		}
		if err := store.EndAttempt(ctx, filament.EndAttemptRequest{Lease: a.Lease, Termination: filament.AttemptClean}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ClaimBoundedAttempt(ctx, req, run.Run, time.Minute); !errors.Is(err, filament.ErrFenced) {
			t.Fatalf("claim before terminal fold: %v", err)
		}
		if _, err := store.TransitionRun(ctx, tenantA, run.Run, []filament.RunStatus{filament.RunRequested}, filament.RunCompleted, filament.RunTransitionOptions{Ended: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ClaimBoundedAttempt(ctx, req, run.Run, time.Minute); !errors.Is(err, filament.ErrFenced) {
			t.Fatalf("terminal claim: %v", err)
		}
	}
}

func TestBoundedCDCClaimRecovery(t *testing.T) {
	ctx := t.Context()
	s, desired, versions := admissionFixture(t)
	r := admissionRun(versions[0], desired.Route, filament.RunRequested)
	r.Request.Resources = []string{"events"}
	r.Request.Options = filament.RunOptions{Execution: filament.ExecutionBounded, DrainToHead: true}
	r.Request.IngestionTypes = map[string]filament.IngestionType{"events": filament.IngestionCDCAppend}
	if err := s.CreateRunWithReplicationStream(ctx, r, desired); err != nil {
		t.Fatal(err)
	}
	state, err := s.LoadRun(ctx, tenantA, r.Run)
	if err != nil {
		t.Fatal(err)
	}
	req, err := state.StreamStateRequest()
	if err != nil {
		t.Fatal(err)
	}
	claim := func() filament.Attempt {
		t.Helper()
		a, err := s.ClaimBoundedAttempt(ctx, req, r.Run, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := claim()
	if err := s.EndAttempt(ctx, filament.EndAttemptRequest{Lease: a.Lease, Termination: filament.AttemptClean, Reason: filament.AttemptReasonStartFailed}); err != nil {
		t.Fatal(err)
	}
	a = claim()
	if err := s.EndAttempt(ctx, filament.EndAttemptRequest{Lease: a.Lease, Termination: filament.AttemptClean}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionRun(ctx, tenantA, r.Run, []filament.RunStatus{filament.RunRequested}, filament.RunPaused, filament.RunTransitionOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionRun(ctx, tenantA, r.Run, []filament.RunStatus{filament.RunPaused}, filament.RunRequested, filament.RunTransitionOptions{ResetExecution: true, PreserveProgress: true, CommandSeq: 22}); err != nil {
		t.Fatal(err)
	}
	resumed := claim()
	if resumed.Lease.Attempt.Token <= a.Lease.Attempt.Token {
		t.Fatal("resume reused lease")
	}
	if err := s.ReapAttempt(ctx, resumed.Lease); !errors.Is(err, filament.ErrTakeoverBlocked) {
		t.Fatalf("reaped live lease: %v", err)
	}
	if _, err := s.Pool().Exec(ctx, "UPDATE stream_attempts SET expires_at=clock_timestamp() WHERE token=$1", resumed.Lease.Attempt.Token); err != nil {
		t.Fatal(err)
	}
	if err := s.ReapAttempt(ctx, resumed.Lease); err != nil {
		t.Fatal(err)
	}
	if err := s.RenewLease(ctx, resumed.Lease, time.Minute); !errors.Is(err, filament.ErrFenced) {
		t.Fatalf("expired worker renewed: %v", err)
	}
}

func TestBoundedCDCRecognizesLegacyGeneration(t *testing.T) {
	s, desired, versions := admissionFixture(t)
	ctx := t.Context()
	if err := s.CreateRunWithReplicationStream(ctx, admissionRun(versions[0], desired.Route, filament.RunRequested), desired); err != nil {
		t.Fatal(err)
	}
	if legacy, err := s.LegacyCDC(ctx, admissionRun(versions[0], desired.Route, filament.RunRequested).Request); err != nil || legacy == nil {
		t.Fatalf("legacy=%v err=%v", legacy, err)
	}
}

func TestBoundedWorkerRecovery(t *testing.T) {
	for _, termination := range []filament.AttemptTermination{"", filament.AttemptClean, filament.AttemptUnproven} {
		t.Run("end-"+string(termination), func(t *testing.T) {
			ctx := t.Context()
			s, desired, versions := admissionFixture(t)
			worker, stop := context.WithCancel(ctx)
			defer stop()
			if err := s.WatchDrainWorker(worker, make(chan error, 1)); err != nil {
				t.Fatal(err)
			}
			r := admissionRun(versions[0], desired.Route, filament.RunRequested)
			r.Request.Resources = []string{"events"}
			r.Request.Options = filament.RunOptions{Execution: filament.ExecutionBounded, DrainToHead: true}
			r.Request.IngestionTypes = map[string]filament.IngestionType{"events": filament.IngestionCDCAppend}
			if err := s.CreateRunWithReplicationStream(ctx, r, desired); err != nil {
				t.Fatal(err)
			}
			current, err := s.LoadRun(ctx, tenantA, r.Run)
			if err != nil {
				t.Fatal(err)
			}
			req, err := current.StreamStateRequest()
			if err != nil {
				t.Fatal(err)
			}
			a, err := s.ClaimBoundedAttempt(ctx, req, r.Run, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if gone, err := s.DrainWorkerGone(ctx, a.Lease); err != nil || gone {
				t.Fatalf("live worker gone=%v err=%v", gone, err)
			}
			if termination == filament.AttemptUnproven {
				if err := s.EndAttempt(ctx, filament.EndAttemptRequest{Lease: a.Lease, Termination: termination}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.Pool().Exec(ctx, "UPDATE stream_attempts SET expires_at=clock_timestamp() WHERE token=$1", a.Lease.Attempt.Token); err != nil {
				t.Fatal(err)
			}
			if termination == filament.AttemptClean {
				// A clean sink can release its lock even if EndAttempt fails.
				if err := s.EndAttempt(ctx, filament.EndAttemptRequest{Lease: a.Lease, Termination: termination}); err == nil {
					t.Fatal("ended expired lease")
				}
			}
			if _, err := s.TransitionRun(ctx, tenantA, r.Run, []filament.RunStatus{filament.RunRequested}, filament.RunFailed, filament.RunTransitionOptions{Ended: true}); err != nil {
				t.Fatal(err)
			}
			if runs, err := s.ExpiredDrainRuns(ctx); err != nil || len(runs) != 1 || runs[0].Run != r.Run {
				t.Fatalf("expired=%d err=%v", len(runs), err)
			}
			if termination != filament.AttemptClean {
				if gone, err := s.DrainWorkerGone(ctx, a.Lease); err != nil || gone {
					t.Fatalf("expired live worker gone=%v err=%v", gone, err)
				}
				stop()
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				gone, err := s.DrainWorkerGone(ctx, a.Lease)
				if err != nil || time.Now().After(deadline) {
					t.Fatalf("worker lock not released: %v", err)
				}
				if gone {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if err := s.ReapAttempt(ctx, a.Lease); err != nil {
				t.Fatal(err)
			}
			if runs, err := s.ExpiredDrainRuns(ctx); err != nil || len(runs) != 0 {
				t.Fatalf("expired=%d err=%v", len(runs), err)
			}
			r.Run = filament.RunID(uuid.NewString())
			if err := s.CreateRunWithReplicationStream(ctx, r, desired); err != nil {
				t.Fatalf("successor: %v", err)
			}
		})
	}
}
