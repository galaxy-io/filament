package delta

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/gcerrors"

	"github.com/galaxy-io/filament/connectors/delta/internal/deltalog"
)

// blockingBucket is a bucket whose uploads, once block is set, block until
// their context ends, like an upload stuck on the network.
type blockingBucket struct {
	driver.Bucket
	block   atomic.Bool
	once    sync.Once
	started chan struct{}
}

func (b *blockingBucket) NewTypedWriter(ctx context.Context, _, _ string, _ *driver.WriterOptions) (driver.Writer, error) {
	return &blockingWriter{ctx: ctx, bucket: b}, nil
}

func (b *blockingBucket) ErrorCode(error) gcerrors.ErrorCode { return gcerrors.Unknown }
func (b *blockingBucket) ErrorAs(error, any) bool            { return false }
func (b *blockingBucket) Close() error                       { return nil }

type blockingWriter struct {
	ctx    context.Context
	bucket *blockingBucket
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	if !w.bucket.block.Load() {
		return len(p), nil
	}
	w.bucket.once.Do(func() { close(w.bucket.started) })
	<-w.ctx.Done()
	return 0, w.ctx.Err()
}

func (w *blockingWriter) Close() error { return w.ctx.Err() }

func blockingFiles(t *testing.T) (*dataFiles, *blockingBucket, arrow.RecordBatch) {
	t.Helper()
	bucket := &blockingBucket{started: make(chan struct{})}
	st := &store{bucket: blob.NewBucket(bucket)}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}}, nil))
	defer b.Release()
	b.Field(0).(*array.Int64Builder).Append(1)
	rows := b.NewRecordBatch()
	t.Cleanup(rows.Release)
	return newDataFiles(st, deltalog.NewTable(st, "t"), 1<<20), bucket, rows
}

// stopsOnCancel cancels once the upload is blocked and wants run to return.
func stopsOnCancel(t *testing.T, bucket *blockingBucket, run func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	<-bucket.started
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("succeeded, want the cancelled upload to fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the upload is still blocked after its context was cancelled")
	}
}

func TestCancellingApplyStopsAFileStartStuckOnTheUpload(t *testing.T) {
	files, bucket, rows := blockingFiles(t)
	// The Parquet header is the file's first write.
	bucket.block.Store(true)
	stopsOnCancel(t, bucket, func(ctx context.Context) error { return files.write(ctx, rows) })
}

func TestCancellingCommitStopsAnUploadInFlight(t *testing.T) {
	files, bucket, rows := blockingFiles(t)
	if err := files.write(context.Background(), rows); err != nil {
		t.Fatal(err)
	}
	// Finishing the file uploads its row group and footer.
	bucket.block.Store(true)
	stopsOnCancel(t, bucket, files.finish)
}
