package bigquery

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

func newIsolatedFixture(t *testing.T, mode filament.IngestionType, resources ...string) (*Sink, *fakeBigQuery) {
	t.Helper()
	sink, fake := newFixture(t, mode, resources...)
	sink.isolate = true
	return sink, fake
}

// mismatchedBatch carries a column the ensured schema does not have, which
// the sink rejects for that table only.
func mismatchedBatch(resource string) *arrowbatch.Batch {
	id := array.NewInt64Builder(memory.DefaultAllocator)
	other := array.NewStringBuilder(memory.DefaultAllocator)
	defer id.Release()
	defer other.Release()
	id.Append(1)
	other.Append("x")
	ids, others := id.NewArray(), other.NewArray()
	defer ids.Release()
	defer others.Release()
	record := array.NewRecordBatch(arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}, {Name: "unexpected", Type: arrow.BinaryTypes.String, Nullable: true}}, nil), []arrow.Array{ids, others}, 1)
	batch := arrowbatch.NewBatch(record, arrowbatch.Operations{})
	batch.Resource = resource
	return batch
}

func applyErr(sink *Sink, batch *arrowbatch.Batch) error {
	defer batch.Release()
	_, err := sink.Apply(context.Background(), batch, filament.ApplyOptions{Policy: sink.policies[batch.Resource]})
	return err
}

func assertPublishedOnly(t *testing.T, sink *Sink, fake *fakeBigQuery, published, absent string) {
	t.Helper()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.statements) != 1 || !strings.Contains(fake.statements[0], sink.tables[published].definition.qualified) {
		t.Fatalf("statements = %v, want one publication of %s", fake.statements, published)
	}
	for _, statement := range fake.statements {
		if strings.Contains(statement, sink.tables[absent].definition.qualified) || strings.Contains(statement, sink.tables[absent].stage) {
			t.Fatalf("aborted table %s reached publication: %s", absent, statement)
		}
	}
	if fake.commits != 1 {
		t.Fatalf("stream commits = %d, want only %s's", fake.commits, published)
	}
	if _, ok := fake.tables[sink.tables[absent].stage]; ok {
		t.Fatalf("aborted stage %s was not cleaned up", absent)
	}
}

// waitUploaded blocks until the fake has persisted rows on resource's stream.
func waitUploaded(t *testing.T, sink *Sink, fake *fakeBigQuery, resource string, rows int64) {
	t.Helper()
	stream := sink.tablePath(sink.tables[resource].stage) + "/streams/pending"
	deadline := time.Now().Add(5 * time.Second)
	for {
		fake.mu.Lock()
		got := fake.streams[stream]
		fake.mu.Unlock()
		if got >= rows {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s uploaded %d rows, want %d", resource, got, rows)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOpenIsolatesOnlyWhenTheRunAsks(t *testing.T) {
	for _, isolate := range []bool{false, true} {
		sink := &Sink{}
		sink.initialize(context.Background(), filament.RunSpec{Run: "r", Options: filament.RunOptions{IsolateResourceFailures: isolate}})
		if sink.IsolatesResources() != isolate {
			t.Fatalf("IsolatesResources = %v, want %v", sink.IsolatesResources(), isolate)
		}
		sink.cancel()
	}
}

func TestIsolatedApplyFailurePublishesOnlyHealthyTables(t *testing.T) {
	sink, fake := newIsolatedFixture(t, filament.IngestionFullAppend, "a", "b")
	applyBatch(t, sink, "a", 4) // a has uploaded rows to its pending stream before failing
	waitUploaded(t, sink, fake, "a", 4)
	err := applyErr(sink, mismatchedBatch("a"))
	var scoped *filament.ResourceError
	if !errors.As(err, &scoped) || scoped.Resource != "a" {
		t.Fatalf("Apply error = %v, want a *filament.ResourceError for a", err)
	}
	if err := applyErr(sink, testBatch("a", 1)); !errors.As(err, &scoped) {
		t.Fatalf("failed table accepted another Apply: %v", err)
	}
	applyBatch(t, sink, "b", 3)
	if err := sink.AbortResource(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if err := sink.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertPublishedOnly(t, sink, fake, "b", "a")
	if err := sink.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func waitTableFailure(t *testing.T, sink *Sink, resource string) {
	t.Helper()
	select {
	case <-sink.tables[resource].ctx.Done():
		if sink.lifecycle.ResourceFailure(resource) == nil {
			t.Fatalf("uploader stopped without isolating %s", resource)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("uploader for %s did not stop", resource)
	}
}

func TestIsolatedUploadFailureDoesNotStopOtherTables(t *testing.T) {
	sink, fake := newIsolatedFixture(t, filament.IngestionFullAppend, "a", "b")
	fake.rejectStage = sink.tables["a"].stage
	applyBatch(t, sink, "a", 4)
	applyBatch(t, sink, "b", 2)
	waitTableFailure(t, sink, "a")
	if err := sink.failure(); err != nil {
		t.Fatalf("table rejection poisoned the session: %v", err)
	}
	var scoped *filament.ResourceError
	if err := applyErr(sink, testBatch("a", 1)); !errors.As(err, &scoped) || scoped.Resource != "a" {
		t.Fatalf("Apply after upload failure = %v, want a *filament.ResourceError", err)
	}
	applyBatch(t, sink, "b", 2) // b keeps uploading on its own context
	if err := sink.AbortResource(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if err := sink.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertPublishedOnly(t, sink, fake, "b", "a")
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if rows := fake.streams[sink.tablePath(sink.tables["b"].stage)+"/streams/pending"]; rows != 4 {
		t.Fatalf("b uploaded %d rows, want 4", rows)
	}
	if !sink.memory.TryAcquire(queuedBytes) {
		t.Fatal("failed table leaked queued memory")
	}
	sink.memory.Release(queuedBytes)
}

func TestFailedTableThatWasNotAbortedFailsCommit(t *testing.T) {
	sink, fake := newIsolatedFixture(t, filament.IngestionFullAppend, "a", "b")
	applyBatch(t, sink, "b", 2)
	if err := applyErr(sink, mismatchedBatch("a")); err == nil {
		t.Fatal("expected a resource failure")
	}
	if err := sink.Commit(context.Background()); err == nil {
		t.Fatal("Commit published while a failed table was never aborted")
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.statements) != 0 {
		t.Fatalf("published before refusing the commit: %v", fake.statements)
	}
}

func TestStrictApplyFailureStillPoisonsSession(t *testing.T) {
	sink, fake := newFixture(t, filament.IngestionFullAppend, "a", "b")
	applyBatch(t, sink, "a", 2)
	err := applyErr(sink, mismatchedBatch("a"))
	var scoped *filament.ResourceError
	if err == nil || errors.As(err, &scoped) {
		t.Fatalf("strict Apply error = %v, want a plain session failure", err)
	}
	if err := applyErr(sink, testBatch("b", 1)); err == nil {
		t.Fatal("poisoned session accepted another table")
	}
	if err := sink.Commit(context.Background()); err == nil {
		t.Fatal("poisoned session committed")
	}
	if err := sink.AbortResource(context.Background(), "a"); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("strict AbortResource = %v, want a state error", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.statements) != 0 {
		t.Fatal("poisoned session published")
	}
}

func TestAbortResourceSurfacesUncertainCleanup(t *testing.T) {
	t.Run("worker does not stop", func(t *testing.T) {
		sink, _ := newIsolatedFixture(t, filament.IngestionFullAppend, "a")
		// A worker that never exits stands in for one stuck in cleanup.
		state := sink.tables["a"]
		state.queue = newUploadQueue()
		state.ctx, state.cancel = context.WithCancel(sink.ctx)
		state.done = make(chan struct{})
		t.Cleanup(func() { close(state.done) })
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := sink.AbortResource(ctx, "a"); err == nil {
			t.Fatal("AbortResource reported a clean abort while the upload was still running")
		}
	})
	t.Run("publication started", func(t *testing.T) {
		sink, _ := newIsolatedFixture(t, filament.IngestionFullAppend, "a")
		sink.tables["a"].publishing = true
		if err := sink.AbortResource(context.Background(), "a"); err == nil {
			t.Fatal("AbortResource discarded a table whose publication had started")
		}
	})
}

func TestTableScopedClassification(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{tableFault{errors.New("schema")}, true},
		{&googleapi.Error{Code: 400, Errors: []googleapi.ErrorItem{{Reason: "invalid"}}}, true},
		{&googleapi.Error{Code: 404}, true},
		{&googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "accessDenied"}}}, true},
		{&googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "rateLimitExceeded"}}}, false},
		{&googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "quotaExceeded"}}}, false},
		{&googleapi.Error{Code: 500, Errors: []googleapi.ErrorItem{{Reason: "backendError"}}}, false},
		{&googleapi.Error{Code: 403}, false},
		{&googleapi.Error{Code: 401}, false},
		{status.Error(codes.InvalidArgument, "bad rows"), true},
		{status.Error(codes.Unavailable, "down"), false},
		{status.Error(codes.PermissionDenied, "auth"), false},
		{status.Error(codes.OutOfRange, "offset"), false},
		{context.Canceled, false},
		{errors.New("unknown"), false},
	}
	for _, c := range cases {
		if got := tableScoped(c.err); got != c.want {
			t.Errorf("tableScoped(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestIsolatedIncompatibleDestinationStaysWithItsTable(t *testing.T) {
	sink, fake := newIsolatedFixture(t, filament.IngestionFullAppend, "a", "b")
	fake.tables["a"] = json.RawMessage(`{"tableReference":{"projectId":"project","datasetId":"dataset","tableId":"a"},"schema":{"fields":[{"name":"id","type":"STRING"}]}}`)
	applyBatch(t, sink, "a", 2)
	applyBatch(t, sink, "b", 2)
	waitTableFailure(t, sink, "a")
	if err := sink.AbortResource(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if err := sink.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertPublishedOnly(t, sink, fake, "b", "a")
}

func TestDrainReportsRejectedFinalUpload(t *testing.T) {
	s, fake := newIsolatedFixture(t, filament.IngestionFullAppend, "a", "b")
	fake.rejectStage = s.tables["a"].stage
	applyBatch(t, s, "a", 4)
	applyBatch(t, s, "b", 2)
	failed, err := s.DrainResourceWrites(t.Context())
	if err != nil || len(failed) != 1 || failed["a"] == nil {
		t.Fatalf("failures=%v error=%v", failed, err)
	}
	if err := s.AbortResource(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertPublishedOnly(t, s, fake, "b", "a")
}
