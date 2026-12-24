package gcs

import (
	"context"
	"encoding/json"
	"errors"
	"hash/crc32"
	"strings"
	"sync"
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

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// fakeStore keeps finalized objects in memory. failWrite makes writes to keys
// containing the substring fail.
type fakeStore struct {
	mu        sync.Mutex
	objects   map[string][]byte
	aborted   []string
	failWrite string
}

func newFakeStore() *fakeStore { return &fakeStore{objects: map[string][]byte{}} }

func (f *fakeStore) BucketAttrs(context.Context, string) error { return nil }
func (f *fakeStore) Close() error                              { return nil }

func (f *fakeStore) NewWriter(_ context.Context, _, key string, _ objectMetadata, _ int) resumableWriter {
	return &fakeWriter{store: f, key: key}
}

func (f *fakeStore) object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.objects[key]
	return data, ok
}

type fakeWriter struct {
	store *fakeStore
	key   string
	mu    sync.Mutex
	buf   []byte
	crc   uint32
	done  bool
}

func (w *fakeWriter) Write(data []byte) (int, error) {
	w.store.mu.Lock()
	fail := w.store.failWrite != "" && strings.Contains(w.key, w.store.failWrite)
	w.store.mu.Unlock()
	if fail {
		return 0, errors.New("googleapi: Error 403: forbidden")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return 0, errors.New("writer closed")
	}
	w.buf = append(w.buf, data...)
	return len(data), nil
}

func (w *fakeWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return errors.New("writer aborted")
	}
	w.done = true
	w.crc = crc32.Checksum(w.buf, castagnoli)
	w.store.mu.Lock()
	w.store.objects[w.key] = append([]byte(nil), w.buf...)
	w.store.mu.Unlock()
	return nil
}

func (w *fakeWriter) Abort(error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.done {
		w.done = true
		w.store.mu.Lock()
		w.store.aborted = append(w.store.aborted, w.key)
		w.store.mu.Unlock()
	}
}

func (w *fakeWriter) CRC32C() uint32 { w.mu.Lock(); defer w.mu.Unlock(); return w.crc }

func openSink(t *testing.T, store resumableStore, isolate bool) *Sink {
	t.Helper()
	partition, err := object.ParsePartition(object.DefaultPartition)
	if err != nil {
		t.Fatal(err)
	}
	cfg := sinkConfig{
		bucket: "bucket", prefix: "exports", partition: partition, chunkSize: 1 << 20, uploadWorkers: 2,
		fileFormat: encoder.FileFormatNDJSON, compression: encoder.CompressionNone,
	}
	run := filament.RunSpec{
		Run: "run-1", StartedAt: time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC), Resources: []string{"a", "b"},
		Options: filament.RunOptions{IsolateResourceFailures: isolate},
	}
	sink := New()
	if err := sink.open(context.Background(), run, cfg, store); err != nil {
		t.Fatal(err)
	}
	if err := sink.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close(context.Background()) })
	return sink
}

func testBatch(t *testing.T, resource string, n int, extra bool) *arrowbatch.Batch {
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
		builder.Field(1).(*array.StringBuilder).Append(resource)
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

const (
	keyA        = "exports/a/dt=2026-09-10/run-1.0000.ndjson"
	keyB        = "exports/b/dt=2026-09-10/run-1.0000.ndjson"
	manifestKey = "exports/_runs/run-1/_SUCCESS.json"
)

func TestIsolatedApplyFailureCommitsOtherResources(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	sink := openSink(t, store, true)
	if !sink.IsolatesResources() {
		t.Fatal("isolating session does not report IsolatesResources")
	}
	for _, batch := range []*arrowbatch.Batch{testBatch(t, "a", 3, false), testBatch(t, "b", 2, false)} {
		if _, err := sink.Apply(ctx, batch, applyOpts()); err != nil {
			t.Fatal(err)
		}
	}
	_, err := sink.Apply(ctx, testBatch(t, "b", 1, true), applyOpts())
	var scoped *filament.ResourceError
	if !errors.As(err, &scoped) || scoped.Resource != "b" {
		t.Fatalf("schema change on b = %v, want *ResourceError for b", err)
	}
	if _, err := sink.Apply(ctx, testBatch(t, "b", 1, false), applyOpts()); !errors.As(err, &scoped) {
		t.Fatalf("Apply after b failed = %v, want *ResourceError", err)
	}
	if _, err := sink.Apply(ctx, testBatch(t, "a", 2, false), applyOpts()); err != nil {
		t.Fatalf("a after b failed: %v", err)
	}
	if err := sink.AbortResource(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if err := sink.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if body, ok := store.object(keyA); !ok || strings.Count(string(body), "\n") != 5 {
		t.Fatalf("a object = %q, want 5 rows", body)
	}
	if _, ok := store.object(keyB); ok {
		t.Fatal("aborted resource b was finalized")
	}
	body, ok := store.object(manifestKey)
	if !ok {
		t.Fatal("success manifest not published")
	}
	var manifest struct {
		Resources []struct {
			Name string `json:"name"`
			Rows int64  `json:"rows"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Resources) != 1 || manifest.Resources[0].Name != "a" || manifest.Resources[0].Rows != 5 {
		t.Fatalf("manifest = %s, want only a with 5 rows", body)
	}
}

func TestIsolatedRemoteWriteErrorFailsSession(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	store.failWrite = "/b/"
	sink := openSink(t, store, true)
	_, err := sink.Apply(ctx, testBatch(t, "b", 1, false), applyOpts())
	if err == nil {
		select {
		case <-sink.session.snapshot()[0].done:
		case <-time.After(5 * time.Second):
			t.Fatal("failed write did not stop the uploader")
		}
		_, err = sink.Apply(ctx, testBatch(t, "b", 1, false), applyOpts())
	}
	var scoped *filament.ResourceError
	if err == nil || errors.As(err, &scoped) {
		t.Fatalf("remote write error on b = %v, want a session failure", err)
	}
	if _, err := sink.Apply(ctx, testBatch(t, "a", 1, false), applyOpts()); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("a after session failure = %v, want ErrState", err)
	}
	if err := sink.Commit(ctx); err == nil {
		t.Fatal("Commit succeeded after a session failure")
	}
	if _, ok := store.object(manifestKey); ok {
		t.Fatal("manifest published after a session failure")
	}
}

func TestStrictApplyFailureIsUnchanged(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	sink := openSink(t, store, false)
	if sink.IsolatesResources() {
		t.Fatal("strict session reports IsolatesResources")
	}
	if _, err := sink.Apply(ctx, testBatch(t, "b", 1, false), applyOpts()); err != nil {
		t.Fatal(err)
	}
	_, err := sink.Apply(ctx, testBatch(t, "b", 1, true), applyOpts())
	var scoped *filament.ResourceError
	if err == nil || errors.As(err, &scoped) || !strings.Contains(err.Error(), `schema changed for resource "b"`) {
		t.Fatalf("strict schema change = %v, want the plain schema error", err)
	}
	if err := sink.AbortResource(ctx, "b"); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("strict AbortResource = %v, want ErrState", err)
	}
}

func TestResourceAbortFencesLateWriter(t *testing.T) {
	s := openSink(t, newFakeStore(), true)
	if err := s.AbortResource(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	if err := s.session.Append(t.Context(), "b", keyB, []byte("late"), 1, 0); !errors.Is(err, object.ErrResourceAborted) {
		t.Fatalf("late append: %v", err)
	}
	if len(s.session.snapshot()) != 0 {
		t.Fatal("late writer created after abort")
	}
}

func TestAbortDoesNotWaitForAppendLock(t *testing.T) {
	s := openSink(t, newFakeStore(), true)
	w := s.session.resource("b", keyB)
	w.appendMu.Lock()
	defer w.appendMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.AbortResource(ctx, "b") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("abort waited for blocked append")
	}
}

func TestAbortWhileWaitingForSlot(t *testing.T) {
	s := openSink(t, newFakeStore(), true)
	slots := s.session.slots
	for range cap(slots) {
		slots <- struct{}{}
	}
	defer func() {
		for range cap(slots) {
			<-slots
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	// Append hands off to the worker on an unbuffered channel.
	if err := s.session.Append(ctx, "b", keyB, []byte("queued"), 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.AbortResource(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if err := s.session.snapshot()[0].err; !errors.Is(err, object.ErrResourceAborted) {
		t.Fatalf("writer error = %v", err)
	}
	if err := s.session.ctx.Err(); err != nil {
		t.Fatalf("session canceled: %v", err)
	}
}
