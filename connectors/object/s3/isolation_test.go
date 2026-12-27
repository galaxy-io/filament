package s3

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/internal/encoder"
	object "github.com/galaxy-io/filament/connectors/object/internal"
	"github.com/galaxy-io/filament/internal/sinkstate"
	"github.com/galaxy-io/filament/rowmodel"
)

// apiError mimics a smithy API error carrying an S3 error code.
type apiError struct{ code string }

func (e apiError) Error() string     { return "api error " + e.code }
func (e apiError) ErrorCode() string { return e.code }

// Reuse the checksum-validating store, with faults scoped to a single operation.
type isolationStore struct {
	*limitStore
	failPartErr, failAbort error
	releasePart            <-chan struct{}
}

func newIsolationStore() *isolationStore {
	store := newLimitStore()
	store.keep = true
	return &isolationStore{limitStore: store}
}

func (s *isolationStore) UploadPart(ctx context.Context, bucket, key, id string, n int32, body io.ReadSeeker, size int64, crc uint32) (string, error) {
	if s.failPartErr != nil && strings.Contains(key, "/b/") {
		if s.releasePart != nil {
			select {
			case <-s.releasePart:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		return "", s.failPartErr
	}
	return s.limitStore.UploadPart(ctx, bucket, key, id, n, body, size, crc)
}

func (s *isolationStore) AbortMultipart(ctx context.Context, bucket, key, id string) error {
	if s.failAbort != nil {
		return s.failAbort
	}
	return s.limitStore.AbortMultipart(ctx, bucket, key, id)
}

func testConfig(t *testing.T) sinkConfig {
	t.Helper()
	partition, err := object.ParsePartition(object.DefaultPartition)
	if err != nil {
		t.Fatal(err)
	}
	return sinkConfig{
		bucket: "bucket", prefix: "exports", partition: partition,
		partSize: 512, maxFileSize: defaultFileSizeMiB << 20, uploadWorkers: 2,
		fileFormat: encoder.FileFormatNDJSON, compression: encoder.CompressionNone,
	}
}

var startedAt = time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)

func openSink(t *testing.T, store multipartStore, isolate bool) *Sink {
	t.Helper()
	sink := New()
	run := filament.RunSpec{
		Run: "run-1", StartedAt: startedAt, Resources: []string{"a", "b"},
		Options: filament.RunOptions{IsolateResourceFailures: isolate},
	}
	if err := sink.open(context.Background(), run, testConfig(t), store); err != nil {
		t.Fatal(err)
	}
	if err := sink.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close(context.Background()) })
	return sink
}

// isolationBatch builds rows id 1..n with a string column. extra adds a column so
// a later batch changes the resource's schema.
func isolationBatch(t *testing.T, resource string, n int, extra bool) *arrowbatch.Batch {
	t.Helper()
	fields := []arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}, {Name: "v", Type: arrow.BinaryTypes.String}}
	if extra {
		fields = append(fields, arrow.Field{Name: "x", Type: arrow.BinaryTypes.String, Nullable: true})
	}
	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema(fields, nil))
	defer builder.Release()
	ops := make([]rowmodel.Operation, n)
	for i := range n {
		builder.Field(0).(*array.Int64Builder).Append(int64(i + 1))
		builder.Field(1).(*array.StringBuilder).Append(strings.Repeat(resource, 20))
		if extra {
			builder.Field(2).(*array.StringBuilder).AppendNull()
		}
		ops[i] = rowmodel.OpInsert
	}
	batch := arrowbatch.NewBatch(builder.NewRecordBatch(), arrowbatch.NewOperations(ops))
	batch.Resource = resource
	t.Cleanup(batch.Release)
	return batch
}

func applyOpts() filament.ApplyOptions {
	return filament.ApplyOptions{Policy: filament.WritePolicyForIngestion(filament.IngestionFullAppend)}
}

// Wait for the asynchronous part error before the next Apply observes it.
func failedPart(t *testing.T, sink *Sink) error {
	t.Helper()
	_, err := sink.Apply(t.Context(), isolationBatch(t, "b", 16, false), applyOpts())
	if err != nil {
		return err
	}
	for _, upload := range sink.session.snapshot() {
		upload.inflight.Wait()
	}
	_, err = sink.Apply(t.Context(), isolationBatch(t, "b", 1, false), applyOpts())
	return err
}

const (
	keyA = "exports/a/dt=2026-09-10/run-1.0000.ndjson"
	keyB = "exports/b/dt=2026-09-10/run-1.0000.ndjson"
)

func TestIsolatedApplyFailureCommitsOtherResources(t *testing.T) {
	ctx := context.Background()
	store := newIsolationStore()
	sink := openSink(t, store, true)
	if !sink.IsolatesResources() {
		t.Fatal("isolating session does not report IsolatesResources")
	}
	if _, err := sink.Apply(ctx, isolationBatch(t, "a", 3, false), applyOpts()); err != nil {
		t.Fatal(err)
	}
	// Force two files for b. Both uploads must be abandoned, even after rollover.
	sink.maxFileSize = 200
	for range 2 {
		if _, err := sink.Apply(ctx, isolationBatch(t, "b", 7, false), applyOpts()); err != nil {
			t.Fatal(err)
		}
	}
	if n := store.pending(); n != 2 {
		t.Fatalf("pending uploads = %d, want two for b", n)
	}
	_, err := sink.Apply(ctx, isolationBatch(t, "b", 1, true), applyOpts())
	var scoped *filament.ResourceError
	if !errors.As(err, &scoped) || scoped.Resource != "b" {
		t.Fatalf("schema change on b = %v, want *ResourceError for b", err)
	}
	if _, err := sink.Apply(ctx, isolationBatch(t, "b", 1, false), applyOpts()); !errors.As(err, &scoped) {
		t.Fatalf("Apply after b failed = %v, want *ResourceError", err)
	}
	if _, err := sink.Apply(ctx, isolationBatch(t, "a", 2, false), applyOpts()); err != nil {
		t.Fatalf("a after b failed: %v", err)
	}
	if err := sink.AbortResource(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if n := store.pending(); n != 0 {
		t.Fatalf("AbortResource left %d uploads open", n)
	}
	if err := sink.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	stored, ok := store.object(keyA)
	if !ok || strings.Count(string(stored.body), "\n") != 5 {
		t.Fatalf("a object = %q, want 5 rows", stored.body)
	}
	if keys := store.keys(); len(keys) != 2 {
		t.Fatalf("expected only a and the success manifest, got %v", keys)
	}

	manifest := readRollManifest(t, store.limitStore, "exports/_runs/run-1/_SUCCESS.json")
	if len(manifest.Resources) != 1 || manifest.Resources[0].Name != "a" || len(manifest.Resources[0].Files) != 1 || manifest.Resources[0].Files[0].Key != keyA || manifest.Resources[0].Rows != 5 {
		t.Fatalf("manifest = %+v, want only a with 5 rows", manifest)
	}
}

func TestIsolatedObjectScopedStoreErrorIsContained(t *testing.T) {
	ctx := context.Background()
	store := newIsolationStore()
	store.failPartErr = apiError{"KeyTooLongError"}
	sink := openSink(t, store, true)
	err := failedPart(t, sink)
	var scoped *filament.ResourceError
	if !errors.Is(err, store.failPartErr) || !errors.As(err, &scoped) || scoped.Resource != "b" {
		t.Fatalf("part failure on b = %v, want *ResourceError for b", err)
	}
	if _, err := sink.Apply(ctx, isolationBatch(t, "a", 2, false), applyOpts()); err != nil {
		t.Fatalf("a after b failed: %v", err)
	}
	if err := sink.AbortResource(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if err := sink.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.object(keyB); ok || store.pending() != 0 {
		t.Fatal("b was published or its upload leaked")
	}
	if manifest := readRollManifest(t, store.limitStore, "exports/_runs/run-1/_SUCCESS.json"); len(manifest.Resources) != 1 || manifest.Resources[0].Name != "a" {
		t.Fatalf("manifest = %+v, want only a", manifest)
	}
}

func TestIsolatedSessionErrorPoisonsSession(t *testing.T) {
	ctx := context.Background()
	store := newIsolationStore()
	store.failPartErr = apiError{"AccessDenied"}
	sink := openSink(t, store, true)
	err := failedPart(t, sink)
	var scoped *filament.ResourceError
	if !errors.Is(err, store.failPartErr) || errors.As(err, &scoped) {
		t.Fatalf("AccessDenied on b = %v, want a session failure", err)
	}
	if _, err := sink.Apply(ctx, isolationBatch(t, "a", 1, false), applyOpts()); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("a after session failure = %v, want ErrState", err)
	}
	if err := sink.Commit(ctx); err == nil {
		t.Fatal("Commit succeeded after a session failure")
	}
	if _, ok := store.object("exports/_runs/run-1/_SUCCESS.json"); ok {
		t.Fatal("manifest published after a session failure")
	}
}

func TestIsolatedAbortResourceReportsUncertainCleanup(t *testing.T) {
	ctx := context.Background()
	store := newIsolationStore()
	sink := openSink(t, store, true)
	if _, err := sink.Apply(ctx, isolationBatch(t, "b", 16, false), applyOpts()); err != nil {
		t.Fatal(err)
	}
	store.failAbort = apiError{"InternalError"}
	if err := sink.AbortResource(ctx, "b"); !errors.Is(err, store.failAbort) {
		t.Fatal("AbortResource hid a failed multipart abort")
	}
}

func TestStrictApplyFailureIsUnchanged(t *testing.T) {
	ctx := context.Background()
	store := newIsolationStore()
	sink := openSink(t, store, false)
	if sink.IsolatesResources() {
		t.Fatal("strict session reports IsolatesResources")
	}
	if _, err := sink.Apply(ctx, isolationBatch(t, "b", 1, false), applyOpts()); err != nil {
		t.Fatal(err)
	}
	_, err := sink.Apply(ctx, isolationBatch(t, "b", 1, true), applyOpts())
	var scoped *filament.ResourceError
	if err == nil || errors.As(err, &scoped) {
		t.Fatalf("strict schema change = %v, want a plain error", err)
	}
	if !strings.Contains(err.Error(), `schema changed for resource "b"`) {
		t.Fatalf("strict error message changed: %v", err)
	}
	if err := sink.AbortResource(ctx, "b"); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("strict AbortResource = %v, want ErrState", err)
	}
	if err := sink.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.object(keyB); ok {
		t.Fatal("aborted strict run published b")
	}
}

func TestDrainFinalPartBeforeCommit(t *testing.T) {
	for _, tail := range []bool{false, true} {
		name := "full part"
		if tail {
			name = "buffered tail"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store := newIsolationStore()
			release := make(chan struct{})
			if !tail {
				store.releasePart = release
				store.failPartErr = apiError{"KeyTooLongError"}
			}
			s := openSink(t, store, true)
			if _, err := s.Apply(ctx, isolationBatch(t, "a", 1, false), applyOpts()); err != nil {
				t.Fatal(err)
			}
			_, applyErr := s.Apply(ctx, isolationBatch(t, "b", 16, false), applyOpts())
			close(release)
			if applyErr != nil {
				t.Fatal(applyErr)
			}
			if tail {
				// Let the full part succeed before injecting a failure on the remaining bytes.
				u := s.session.object("b", keyB)
				u.inflight.Wait()
				if len(u.parts) != 1 || u.buffer == nil || u.buffer.Len() == 0 {
					t.Fatal("expected one successful part and a buffered tail")
				}
				store.failPartErr = apiError{"NoSuchUpload"}
			}
			failed, err := s.DrainResourceWrites(ctx)
			if store.pending() != 1 || len(store.keys()) != 0 {
				t.Fatalf("drain must leave only b pending and nothing published: pending=%d keys=%v", store.pending(), store.keys())
			}
			if err != nil || len(failed) != 1 || !errors.Is(failed["b"], store.failPartErr) {
				t.Fatalf("failures=%v error=%v", failed, err)
			}
			if err := s.AbortResource(ctx, "b"); err != nil {
				t.Fatal(err)
			}
			if err := s.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			manifest := readRollManifest(t, store.limitStore, "exports/_runs/run-1/_SUCCESS.json")
			if len(manifest.Resources) != 1 || manifest.Resources[0].Name != "a" || store.pending() != 0 {
				t.Fatalf("unexpected publication: %+v", manifest)
			}
		})
	}
}

func TestResourceAbortFencesLateFilesAndHonorsDeadline(t *testing.T) {
	store := newIsolationStore()
	s := openSink(t, store, true)
	ctx := t.Context()
	if err := s.AbortResource(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if err := s.session.Append(ctx, "b", keyB, []byte("late"), 1, 0); !errors.Is(err, object.ErrResourceAborted) {
		t.Fatalf("late append: %v", err)
	}
	if _, err := s.Apply(ctx, isolationBatch(t, "a", 1, false), applyOpts()); err != nil {
		t.Fatal(err)
	}
	u := s.session.object("a", keyA)
	if err := u.lockAppend(ctx); err != nil {
		t.Fatal(err)
	}
	expired, cancel := context.WithCancel(ctx)
	cancel()
	err := s.AbortResource(expired, "a")
	u.unlockAppend()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked abort: %v", err)
	}
	// Even a direct caller proceeding after cleanup failed must not publish a.
	if err := s.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, published := store.object(keyA); published {
		t.Fatal("published object after canceled abort")
	}
	manifest := readRollManifest(t, store.limitStore, "exports/_runs/run-1/_SUCCESS.json")
	if len(manifest.Resources) != 0 {
		t.Fatalf("aborted resources in manifest: %v", manifest.Resources)
	}
}

func TestAbortAlreadyMissingMultipart(t *testing.T) {
	store := newIsolationStore()
	s := openSink(t, store, true)
	if _, err := s.Apply(t.Context(), isolationBatch(t, "b", 16, false), applyOpts()); err != nil {
		t.Fatal(err)
	}
	store.failAbort = apiError{"NoSuchUpload"}
	if err := s.AbortResource(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	if !s.session.snapshot()[0].discarded {
		t.Fatal("missing upload still pending cleanup")
	}
}

func TestIsolatedOversizedKey(t *testing.T) {
	ctx := t.Context()
	store := newIsolationStore()
	sink := openSink(t, store, true)
	// Keep the payload small. The rendered key exceeds the byte limit
	// even though the resource name alone fits.
	batch := isolationBatch(t, "b", 1, false)
	batch.Resource = strings.Repeat("é", 500)
	_, err := sink.Apply(ctx, batch, applyOpts())
	var scoped *filament.ResourceError
	if !errors.As(err, &scoped) || scoped.Resource != batch.Resource || !strings.Contains(err.Error(), "object key") {
		t.Fatalf("oversized key = %v", err)
	}
	if err := sink.AbortResource(ctx, batch.Resource); err != nil {
		t.Fatal(err)
	}
	if _, err := sink.Apply(ctx, isolationBatch(t, "a", 1, false), applyOpts()); err != nil {
		t.Fatal(err)
	}
	if err := sink.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if keys := store.keys(); len(keys) != 2 || !slices.Contains(keys, keyA) {
		t.Fatalf("published keys = %v", store.keys())
	}
}
