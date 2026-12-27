package iceberg

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/file"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

// rotateEveryBatch makes each append batch its own data file.
func rotateEveryBatch(t *testing.T) {
	previous := streamRotateAfter
	streamRotateAfter = 0
	t.Cleanup(func() { streamRotateAfter = previous })
}

// parquetFiles lists data files under the test warehouse.
func parquetFiles(t *testing.T, env *testEnv) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(filepath.Join(env.dir, "warehouse"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(path, ".parquet") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

type openRun struct {
	sink   *Sink
	policy filament.WritePolicy
}

func openAppendRun(t *testing.T, env *testEnv) openRun {
	t.Helper()
	ctx := context.Background()
	policy := eventsPolicy(filament.IngestionFullAppend)
	sink := New()
	if err := sink.Open(ctx, filament.RunSpec{
		Run: "run", StartedAt: time.Now(), Resources: []string{"events"},
		Sink:          filament.Ref{Connector: "iceberg", Config: env.cfg},
		WritePolicies: map[string]filament.WritePolicy{"events": policy},
	}); err != nil {
		t.Fatal(err)
	}
	if err := sink.EnsureSchema(ctx, "events", env.schema); err != nil {
		t.Fatal(err)
	}
	if err := sink.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	return openRun{sink: sink, policy: policy}
}

func (r openRun) apply(t *testing.T, batches int) {
	t.Helper()
	for n := range batches {
		batch := idBatch(t, n*1000, 1000)
		if _, err := r.sink.Apply(context.Background(), batch, filament.ApplyOptions{Policy: r.policy}); err != nil {
			t.Fatal(err)
		}
		batch.Release()
	}
}

// TestAppendWritesFilesDuringRunAndCommitsAll rotates the stream on every
// batch, so the run writes many files before Commit, and checks that none is
// visible until Commit and that Commit attaches every one.
func TestAppendWritesFilesDuringRunAndCommitsAll(t *testing.T) {
	rotateEveryBatch(t)
	env := newTestEnv(t)
	run := openAppendRun(t, env)
	run.apply(t, 6)

	if written := len(parquetFiles(t, env)); written < 5 {
		t.Fatalf("%d data files written before Commit, want the run's files written as it goes", written)
	}
	if rows := tableRows(t, env, "events"); rows != 0 {
		t.Fatalf("%d rows visible before Commit", rows)
	}
	if err := run.sink.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := run.sink.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rows := tableRows(t, env, "events"); rows != 6000 {
		t.Fatalf("table has %d rows, want 6000", rows)
	}
	if files := env.dataFiles(t); files != 6 {
		t.Fatalf("snapshot has %d data files, want 6", files)
	}
}

// TestAppendAbortDeletesWrittenFiles aborts a run that already wrote files and
// checks that none is left in the warehouse and the table is unchanged.
func TestAppendAbortDeletesWrittenFiles(t *testing.T) {
	rotateEveryBatch(t)
	env := newTestEnv(t)
	run := openAppendRun(t, env)
	run.apply(t, 4)
	if written := len(parquetFiles(t, env)); written == 0 {
		t.Fatal("no data files written before Abort")
	}
	if err := run.sink.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	if left := parquetFiles(t, env); len(left) != 0 {
		t.Fatalf("Abort left data files: %v", left)
	}
	if rows := tableRows(t, env, "events"); rows != 0 {
		t.Fatalf("aborted run left %d rows", rows)
	}
	_ = run.sink.Close(context.Background())
}

// TestFailedWriteClosesClean fails a write, which never reaches the catalog,
// and checks that the session still aborts and closes without error.
func TestFailedWriteClosesClean(t *testing.T) {
	env := newTestEnv(t)
	run := openAppendRun(t, env)
	run.apply(t, 1)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	batch := idBatch(t, 1000, 1000)
	_, err := run.sink.Apply(cancelled, batch, filament.ApplyOptions{Policy: run.policy})
	batch.Release()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Apply on a cancelled context = %v", err)
	}
	if err := run.sink.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := run.sink.Close(context.Background()); err != nil {
		t.Fatalf("Close after a failed write = %v, want clean", err)
	}
	if rows := tableRows(t, env, "events"); rows != 0 {
		t.Fatalf("failed write left %d rows", rows)
	}
}

// TestAbortSurvivesAFailedDataFileDelete removes the written files out from
// under the sink, so Abort cannot delete them, and checks that Abort and Close
// still succeed: an unreferenced data file says nothing about the table.
func TestAbortSurvivesAFailedDataFileDelete(t *testing.T) {
	rotateEveryBatch(t)
	env := newTestEnv(t)
	run := openAppendRun(t, env)
	run.apply(t, 4)
	written := parquetFiles(t, env)
	if len(written) == 0 {
		t.Fatal("no data files written before Abort")
	}
	for _, file := range written {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	if err := run.sink.Abort(context.Background()); err != nil {
		t.Fatalf("Abort with undeletable data files = %v", err)
	}
	if err := run.sink.Close(context.Background()); err != nil {
		t.Fatalf("Close after that Abort = %v, want clean", err)
	}
}

// TestStreamedFilesRotateWhenRowsWiden starts a stream on narrow rows, then
// sends rows far wider than its row group cap assumed. The stream starts a new
// file for them, so no row group outgrows the size it was cut for.
func TestStreamedFilesRotateWhenRowsWiden(t *testing.T) {
	previous := rowGroupBytes
	rowGroupBytes = 64 << 10
	t.Cleanup(func() { rowGroupBytes = previous })
	env := newTestEnv(t)
	narrow := idBatch(t, 0, 2000)
	defer narrow.Release()
	wide := wideBatch(t, 2000, 200, 4<<10)
	defer wide.Release()
	env.run(t, eventsPolicy(filament.IngestionFullAppend), func(apply func(*arrowbatch.Batch)) {
		apply(narrow)
		apply(wide)
	})

	files := parquetFiles(t, env)
	if len(files) != 2 {
		t.Fatalf("data files = %d, want 2", len(files))
	}
	// Each file holds one batch's rows, so its row count says which cap applies.
	limits := map[int64]int64{
		int64(narrow.NumRows()): rowGroupBytes / (streamWidthDrift * bytesPerRow(narrow.Rows())),
		int64(wide.NumRows()):   rowGroupBytes / (streamWidthDrift * bytesPerRow(wide.Rows())),
	}
	for _, path := range files {
		rdr, err := file.OpenParquetFile(path, false)
		if err != nil {
			t.Fatal(err)
		}
		limit, ok := limits[rdr.NumRows()]
		if !ok {
			t.Fatalf("%s holds %d rows, want one batch's", filepath.Base(path), rdr.NumRows())
		}
		for i := range rdr.NumRowGroups() {
			if rows := rdr.RowGroup(i).NumRows(); rows > limit {
				t.Errorf("%s row group %d has %d rows, over %d", filepath.Base(path), i, rows, limit)
			}
		}
		rdr.Close()
	}
	if got := tableRows(t, env, "events"); got != 2200 {
		t.Fatalf("rows = %d, want 2200", got)
	}
}

// TestStreamedFilesBoundRowGroupsAsRowsDrift starts a stream on one width,
// then sends rows almost streamWidthDrift times wider. They stay in the same
// file, and its row groups still fit rowGroupBytes at the wider width.
func TestStreamedFilesBoundRowGroupsAsRowsDrift(t *testing.T) {
	previous := rowGroupBytes
	rowGroupBytes = 64 << 10
	t.Cleanup(func() { rowGroupBytes = previous })
	env := newTestEnv(t)
	first := wideBatch(t, 0, 2000, 100)
	defer first.Release()
	wider := wideBatch(t, 2000, 2000, 190)
	defer wider.Release()
	if bytesPerRow(wider.Rows()) > streamWidthDrift*bytesPerRow(first.Rows()) {
		t.Fatal("the wider batch would start a new file")
	}
	env.run(t, eventsPolicy(filament.IngestionFullAppend), func(apply func(*arrowbatch.Batch)) {
		apply(first)
		apply(wider)
	})

	files := parquetFiles(t, env)
	if len(files) != 1 {
		t.Fatalf("data files = %d, want 1", len(files))
	}
	rdr, err := file.OpenParquetFile(files[0], false)
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Close()
	width := bytesPerRow(wider.Rows())
	for i := range rdr.NumRowGroups() {
		if size := rdr.RowGroup(i).NumRows() * width; size > rowGroupBytes {
			t.Errorf("row group %d holds about %d Arrow bytes, over %d", i, size, rowGroupBytes)
		}
	}
	if got := tableRows(t, env, "events"); got != 4000 {
		t.Fatalf("rows = %d, want 4000", got)
	}
}

// wideBatch builds events rows with ids start..start+count-1 and notes of
// noteBytes each.
func wideBatch(t *testing.T, start, count, noteBytes int) *arrowbatch.Batch {
	t.Helper()
	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(testSchema))
	defer builder.Release()
	note := strings.Repeat("w", noteBytes)
	for id := start; id < start+count; id++ {
		builder.Field(0).(*array.Int64Builder).Append(int64(id))
		builder.Field(1).(*array.StringBuilder).Append(note)
	}
	batch := arrowbatch.NewBatch(builder.NewRecordBatch(), arrowbatch.NewOperations(nil))
	batch.Resource = "events"
	return batch
}

// TestStreamedFilesCutRowGroupsBySize appends one batch under a tiny row group
// size and checks the data file holds many row groups, none over the rows that
// size allows, so a wide table's writer never buffers a large row group.
func TestStreamedFilesCutRowGroupsBySize(t *testing.T) {
	previous := rowGroupBytes
	rowGroupBytes = 1 << 10
	t.Cleanup(func() { rowGroupBytes = previous })
	env := newTestEnv(t)
	batch := idBatch(t, 0, 2000)
	defer batch.Release()
	limit := rowGroupBytes / (streamWidthDrift * bytesPerRow(batch.Rows()))
	env.run(t, eventsPolicy(filament.IngestionFullAppend), func(apply func(*arrowbatch.Batch)) { apply(batch) })

	files := parquetFiles(t, env)
	if len(files) != 1 {
		t.Fatalf("data files = %d, want 1", len(files))
	}
	rdr, err := file.OpenParquetFile(files[0], false)
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Close()
	if rdr.NumRowGroups() < 2 {
		t.Fatalf("row groups = %d, want several", rdr.NumRowGroups())
	}
	for i := range rdr.NumRowGroups() {
		if rows := rdr.RowGroup(i).NumRows(); rows > limit {
			t.Fatalf("row group %d has %d rows, over %d", i, rows, limit)
		}
	}
}

// TestWriterBudgetSplitsAcrossAppendTables opens runs with different mixes of
// tables and checks each append or replace table's row group share of
// stage_buffer_limit_mb. Merge tables stage rows instead, so they take no
// share.
func TestWriterBudgetSplitsAcrossAppendTables(t *testing.T) {
	for _, tc := range []struct {
		name            string
		appends, merges int
		want            int64
	}{
		{"one table takes the cap", 1, 0, 32 << 20},
		{"two tables split it", 2, 0, 16 << 20},
		{"merge tables take no share", 2, 3, 16 << 20},
		{"many tables stop at the floor", 50, 0, minFileRowGroupBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			env.cfg["stage_buffer_limit_mb"] = 64
			run := filament.RunSpec{Run: "split", Sink: filament.Ref{Config: env.cfg}, WritePolicies: map[string]filament.WritePolicy{}}
			for i := range tc.appends + tc.merges {
				resource := fmt.Sprintf("t%02d", i)
				ingestion := filament.IngestionFullAppend
				if i >= tc.appends {
					ingestion = filament.IngestionCDCMerge
				}
				run.Resources = append(run.Resources, resource)
				run.WritePolicies[resource] = filament.WritePolicyForIngestion(ingestion)
			}
			sink := New()
			if err := sink.open(context.Background(), run); err != nil {
				t.Fatal(err)
			}
			if sink.fileGroupBytes != tc.want {
				t.Fatalf("row group share = %d, want %d", sink.fileGroupBytes, tc.want)
			}
		})
	}
}

func TestResourceAbortRetriesOnlyPendingFiles(t *testing.T) {
	rotateEveryBatch(t)
	env := newTestEnv(t)
	r := openAppendRun(t, env)
	r.sink.isolate = true
	defer func() { _ = r.sink.Close(context.Background()) }()
	r.apply(t, 4)
	files := parquetFiles(t, env)
	if len(files) < 2 {
		t.Fatal("expected multiple streamed files")
	}
	path := files[0]
	if err := os.Rename(path, path+".held"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := r.sink.AbortResource(t.Context(), "events"); err == nil {
			t.Fatal("missing file cleanup was forgotten")
		}
	}
	if err := os.Rename(path+".held", path); err != nil {
		t.Fatal(err)
	}
	if err := r.sink.AbortResource(t.Context(), "events"); err != nil {
		t.Fatal(err)
	}
	if left := parquetFiles(t, env); len(left) != 0 {
		t.Fatalf("leaked files: %v", left)
	}
}
