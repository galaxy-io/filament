package iceberg

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	iceberg "github.com/apache/iceberg-go"
	icecatalog "github.com/apache/iceberg-go/catalog"
	icetable "github.com/apache/iceberg-go/table"

	"github.com/galaxy-io/filament/arrowbatch"
)

// streamRotateAfter bounds how long one data file stream runs. A stream holds
// the storage credentials of the table it was loaded with, and catalogs that
// vend credentials expire them, so a long run restarts its stream from a
// freshly loaded table.
var streamRotateAfter = 15 * time.Minute

// Batches reach a data file's writer in slices of about writeChunkBytes, and
// iceberg-go's own queue inside the writer is held to writerQueue. The stream
// queues up to its row group share, and at least streamQueueBytes, of slices
// ahead of the writer: enough that Apply, which the pipeline calls for one
// table at a time, mostly enqueues and returns, so the tables' writers encode
// in parallel, while a writer slower than its source holds a bounded amount
// rather than every batch it has not written yet. Benchmarks with 16 MiB
// batches across 4 and 20 wide tables reached full speed at 16 MiB and gained
// nothing above it.
const (
	streamQueueBytes = 16 << 20
	writerQueue      = 1
)

// streamQueue is the slices a stream with row groups of groupBytes queues.
func streamQueue(groupBytes int64) int {
	return int(max(groupBytes, streamQueueBytes) / writeChunkBytes)
}

// rowGroupBytes is the Arrow size a Parquet row group is cut at. iceberg-go
// buffers a whole row group per open file before writing it, and its default
// cut is 1,048,576 rows or 128 MiB compressed, so a wide table buffers several
// hundred megabytes per file and a partitioned one per partition. Narrow rows
// still reach the row default first.
var rowGroupBytes int64 = 64 << 20

// minFileRowGroupBytes is the smallest row group a streamed data file is cut
// at, however many tables share the writer budget, so a run with very many
// tables still writes row groups readers can scan efficiently.
const minFileRowGroupBytes = 4 << 20

// streamWidthDrift is how much wider than its first batch a data file stream's
// rows may grow before the stream starts a new file. The stream cuts its row
// groups for rows this many times its first batch's width, so a row group
// stays within the share fileRowGroupBytes gives it however the width drifts.
// A smaller drift writes larger row groups and starts more files when widths
// vary.
const streamWidthDrift = 2

// fileRowGroupBytes splits budget between the run's append and replace tables,
// each of which keeps a data file open, and so a row group buffered, from its
// first batch until the file rotates or commits. Each share is halved because
// arrow-go grows a buffered row group by doubling, so a row group cut at n
// Arrow bytes can hold about 2n.
func fileRowGroupBytes(budget int64, files int) int64 {
	return min(rowGroupBytes, max(minFileRowGroupBytes, budget/int64(2*max(1, files))))
}

// writeOptions bounds what one iceberg-go writer holds: its input queue, and
// its row group by rows of rowBytes each, cut at groupBytes. A smaller row
// limit the table sets still applies.
func writeOptions(tbl *icetable.Table, rowBytes, groupBytes int64) []icetable.WriteRecordOption {
	limit := tbl.Properties().GetInt(icetable.ParquetRowGroupLimitKey, icetable.ParquetRowGroupLimitDefault)
	if rowBytes > 0 {
		limit = min(limit, int(max(1, groupBytes/rowBytes)))
	}
	return []icetable.WriteRecordOption{
		icetable.WithRecordBatchBufferSize(writerQueue),
		icetable.WithParquetRowGroupLimit(limit),
	}
}

// bytesPerRow is rows' average Arrow size per row.
func bytesPerRow(rows arrow.RecordBatch) int64 {
	if rows.NumRows() == 0 {
		return 0
	}
	return arrowbatch.Bytes(rows) / rows.NumRows()
}

// streamedFiles writes one resource's append or replace batches to Parquet data
// files while the run is in progress, so Commit only attaches finished files
// instead of writing the whole run. Files stay invisible until Commit adds them
// to the table, and an aborted run deletes them.
type streamedFiles struct {
	mu        sync.Mutex // keeps the rotation timer from closing a stream mid-write
	load      func(context.Context) (*icetable.Table, error)
	current   *dataFileStream
	files     []iceberg.DataFile
	tbl       *icetable.Table // most recent table, for its file IO
	attempted bool            // a commit was attempted; files must not be deleted
	// groupBytes is this resource's share of the writer budget, the Arrow
	// size its data files cut row groups at.
	groupBytes int64
	// landing names the baseline rows the files hold, if they hold any. The
	// commit that adds them records it.
	landing string
}

// landingProperty records a landing, in the summary of the snapshot that added
// it and, for the latest one, in the table's properties. There
// landingBaseProperty names the snapshot it was added to, and
// landingFileProperty one of the data files it added.
const (
	landingProperty     = "filament.baseline.landing"
	landingBaseProperty = "filament.baseline.landing-base"
	landingFileProperty = "filament.baseline.landing-file"
)

// landed reports whether the table's current snapshot or one it descends from
// added landing. An epoch that committed and was never certified is read again,
// and its rows must not be appended twice. A snapshot that was rolled back does
// not count, since its rows are gone.
//
// Once the landing's snapshot has expired, the table's properties stand in for
// it. What is left of the history may pass by the landing: it reaches the
// snapshot the landing was added to, or that snapshot's child. Otherwise the
// landing counts while the current snapshot holds a data file it added. Without
// that file a rollback cannot be told from a compaction, which keeps the rows
// in other files, so landed fails with errLandingUnknown rather than guess.
func landed(ctx context.Context, tbl *icetable.Table, landing string) (bool, error) {
	if landing == "" {
		return false, nil
	}
	props := tbl.Properties()
	base := ""
	if props[landingProperty] == landing {
		base = props[landingBaseProperty]
	}
	for s := tbl.CurrentSnapshot(); s != nil; {
		if s.Summary != nil && s.Summary.Properties[landingProperty] == landing {
			return true, nil
		}
		if base != "" && strconv.FormatInt(s.SnapshotID, 10) == base {
			return false, nil
		}
		if s.ParentSnapshotID == nil {
			return false, nil
		}
		parent := *s.ParentSnapshotID
		if s = tbl.SnapshotByID(parent); s == nil {
			if props[landingProperty] != landing || props[landingBaseProperty] == strconv.FormatInt(parent, 10) {
				return false, nil
			}
			held, err := holds(ctx, tbl, props[landingFileProperty])
			if err != nil || held {
				return held, err
			}
			return false, fmt.Errorf("%w: %s", errLandingUnknown, landing)
		}
	}
	return false, nil
}

// errLandingUnknown is a landing whose rows the table may or may not hold. The
// stream stops until the table is resynced.
var errLandingUnknown = errors.New("cannot tell whether the table holds a baseline window whose snapshots have expired; resync the table")

// holds reports whether the table's current snapshot has the data file.
func holds(ctx context.Context, tbl *icetable.Table, file string) (bool, error) {
	fs, err := tbl.FS(ctx)
	if err != nil {
		return false, err
	}
	manifests, err := tbl.CurrentSnapshot().Manifests(fs)
	if err != nil {
		return false, err
	}
	for _, m := range manifests {
		if m.ManifestContent() != iceberg.ManifestContentData {
			continue
		}
		for e, err := range m.Entries(fs, true) {
			if err != nil {
				return false, err
			}
			if e.DataFile().FilePath() == file {
				return true, nil
			}
		}
	}
	return false, nil
}

func newStreamedFiles(cat icecatalog.Catalog, ident icetable.Identifier, groupBytes int64) *streamedFiles {
	return &streamedFiles{groupBytes: groupBytes, load: func(ctx context.Context) (*icetable.Table, error) {
		return cat.LoadTable(ctx, ident)
	}}
}

// write conforms rows to the table schema and queues them for the writer.
func (a *streamedFiles) write(ctx context.Context, rows arrow.RecordBatch) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	// A batch wider than the stream's row group cap allows would let one row
	// group outgrow its share, so it starts a new file sized for it.
	if a.current != nil && (time.Since(a.current.started) >= streamRotateAfter || bytesPerRow(rows) > a.current.rowBytes) {
		if err := a.finishCurrent(ctx); err != nil {
			return err
		}
	}
	if a.current == nil {
		tbl, err := a.load(ctx)
		if err != nil {
			return fmt.Errorf("load table: %w", err)
		}
		stream, err := startDataFileStream(tbl, streamWidthDrift*bytesPerRow(rows), a.groupBytes)
		if err != nil {
			return err
		}
		// A resource that stops receiving rows still finishes its file before
		// the credentials expire.
		stream.expire = time.AfterFunc(streamRotateAfter, func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			stream.closeInput()
		})
		a.tbl, a.current = tbl, stream
	}
	rec, err := conform(rows, a.current.schema)
	if err != nil {
		return err
	}
	defer rec.Release()
	step := chunkRows(rec)
	for lo := int64(0); lo < rec.NumRows(); lo += step {
		if err := a.current.write(ctx, rec.NewSlice(lo, min(lo+step, rec.NumRows()))); err != nil {
			return err
		}
	}
	return nil
}

func (a *streamedFiles) finishCurrent(ctx context.Context) error {
	if a.current == nil {
		return nil
	}
	a.current.closeInput()
	select {
	case <-a.current.done:
	case <-ctx.Done():
		// The stream stays current, so abort cancels its writer.
		return ctx.Err()
	}
	files, err := a.current.finish()
	a.files = append(a.files, files...)
	a.current = nil
	return err
}

// addFiles stages written data files as an append. AddDataFiles demands a
// first_row_id on format v3 that written files do not carry, so a v3 table
// takes them as a row delta and its snapshot assigns row lineage.
func addFiles(ctx context.Context, txn *icetable.Transaction, tbl *icetable.Table, files []iceberg.DataFile, props iceberg.Properties) error {
	if tbl.Metadata().Version() < 3 {
		return txn.AddDataFiles(ctx, files, props)
	}
	return txn.NewRowDelta(props).AddRows(files...).Commit(ctx)
}

// commitAppend finishes writing and adds every file to the table in one
// snapshot.
func (a *streamedFiles) commitAppend(ctx context.Context, tbl *icetable.Table) (*icetable.Table, error) {
	if err := a.finishCurrent(ctx); err != nil {
		return nil, fmt.Errorf("write data files: %w", err)
	}
	if len(a.files) == 0 {
		return tbl, nil
	}
	txn := tbl.NewTransaction()
	props, err := a.pinLanding(txn, tbl)
	if err != nil {
		return nil, err
	}
	if err := addFiles(ctx, txn, tbl, a.files, props); err != nil {
		return nil, fmt.Errorf("add data files: %w", err)
	}
	a.attempted = true
	return commitTransaction(ctx, txn)
}

// pinLanding records the files' landing in the table's properties and returns
// the summary properties that record it in the snapshot. It pins the branch head, because a commit that arrives first may be the same
// landing from a worker this one replaced. The append then fails, and its
// retry looks for the landing again.
func (a *streamedFiles) pinLanding(txn *icetable.Transaction, tbl *icetable.Table) (iceberg.Properties, error) {
	if a.landing == "" {
		return nil, nil
	}
	if err := txn.AssertRefSnapshotID(""); err != nil {
		return nil, err
	}
	base := ""
	if s := tbl.CurrentSnapshot(); s != nil {
		base = strconv.FormatInt(s.SnapshotID, 10)
	}
	return iceberg.Properties{landingProperty: a.landing}, txn.SetProperties(iceberg.Properties{landingProperty: a.landing, landingBaseProperty: base, landingFileProperty: a.files[0].FilePath()})
}

// commitReplace finishes writing and, in one overwrite snapshot, removes every
// data file of the table's current snapshot and adds the written files. Delete
// files stay in place, as they do for a full overwrite: they only apply to the
// data files being removed. A nil receiver is a replace that received no rows,
// which empties the table.
func (a *streamedFiles) commitReplace(ctx context.Context, tbl *icetable.Table) (*icetable.Table, error) {
	var written []iceberg.DataFile
	if a != nil {
		if err := a.finishCurrent(ctx); err != nil {
			return nil, fmt.Errorf("write data files: %w", err)
		}
		written = a.files
	}
	current, err := currentDataFiles(ctx, tbl)
	if err != nil {
		return nil, fmt.Errorf("list current data files: %w", err)
	}
	if len(current) == 0 && len(written) == 0 {
		return tbl, nil
	}
	txn := tbl.NewTransaction()
	if len(current) > 0 && tbl.Metadata().Version() < 3 {
		err = txn.ReplaceDataFilesWithDataFiles(ctx, current, written, nil)
	} else {
		err = replacePinned(ctx, txn, tbl, current, written)
	}
	if err != nil {
		return nil, fmt.Errorf("replace data files: %w", err)
	}
	if a != nil {
		a.attempted = true
	}
	return commitTransaction(ctx, txn)
}

// replacePinned stages the replaces that add their files as an append: into an
// empty table, and on format v3, where the current files are removed first. A
// commit retry would replay that append over another writer's snapshot, so the
// branch head is pinned and the commit fails instead.
func replacePinned(ctx context.Context, txn *icetable.Transaction, tbl *icetable.Table, current, written []iceberg.DataFile) error {
	if err := txn.AssertRefSnapshotID(""); err != nil {
		return err
	}
	if len(current) > 0 {
		if err := txn.ReplaceDataFilesWithDataFiles(ctx, current, nil, nil); err != nil {
			return err
		}
	}
	if len(written) == 0 {
		return nil
	}
	return addFiles(ctx, txn, tbl, written, nil)
}

// currentDataFiles lists the live data files of the table's current snapshot
// from its data manifests.
func currentDataFiles(ctx context.Context, tbl *icetable.Table) ([]iceberg.DataFile, error) {
	snapshot := tbl.CurrentSnapshot()
	if snapshot == nil {
		return nil, nil
	}
	fs, err := tbl.FS(ctx)
	if err != nil {
		return nil, err
	}
	manifests, err := snapshot.Manifests(fs)
	if err != nil {
		return nil, err
	}
	var files []iceberg.DataFile
	for _, manifest := range manifests {
		if manifest.ManifestContent() != iceberg.ManifestContentData {
			continue
		}
		for entry, err := range manifest.Entries(fs, true) {
			if err != nil {
				return nil, err
			}
			if entry.DataFile().ContentType() == iceberg.EntryContentData {
				files = append(files, entry.DataFile())
			}
		}
	}
	return files, nil
}

// abort stops the writer and deletes the files it wrote, unless a commit was
// attempted: a failed commit may still have landed, and its files belong to
// the table.
func (a *streamedFiles) abort(ctx context.Context) error {
	if a.current != nil {
		a.files = append(a.files, a.current.abort()...)
		a.current = nil
	}
	if a.attempted || len(a.files) == 0 || a.tbl == nil {
		return nil
	}
	fs, err := a.tbl.FS(ctx)
	if err != nil {
		return fmt.Errorf("remove uncommitted data files: %w", err)
	}
	var errs []error
	pending := a.files[:0]
	for _, file := range a.files {
		if err := fs.Remove(file.FilePath()); err != nil {
			pending = append(pending, file)
			errs = append(errs, fmt.Errorf("remove uncommitted data file %s: %w", file.FilePath(), err))
		}
	}
	a.files = pending
	return errors.Join(errs...)
}

// dataFileStream feeds batches to one iceberg-go WriteRecords call running in
// the background and collects the data files it produces.
type dataFileStream struct {
	schema   *arrow.Schema
	started  time.Time
	rowBytes int64 // the widest row it takes, which its row group cap was sized for
	cancel   context.CancelFunc
	expire   *time.Timer // closes the input once the stream is due to rotate
	records  chan arrow.RecordBatch
	closed   sync.Once
	done     chan struct{}
	files    []iceberg.DataFile // valid after done
	err      error              // valid after done
}

func startDataFileStream(tbl *icetable.Table, rowBytes, groupBytes int64) (*dataFileStream, error) {
	schema, err := icetable.SchemaToArrowSchema(tbl.Schema(), nil, false, false)
	if err != nil {
		return nil, fmt.Errorf("build arrow schema: %w", err)
	}
	// The stream outlives any one Apply call; Commit or Abort ends it.
	ctx, cancel := context.WithCancel(context.Background())
	s := &dataFileStream{
		schema: schema, started: time.Now(), rowBytes: rowBytes, cancel: cancel,
		records: make(chan arrow.RecordBatch, streamQueue(groupBytes)), done: make(chan struct{}),
	}
	go s.run(ctx, tbl, rowBytes, groupBytes)
	return s, nil
}

func (s *dataFileStream) run(ctx context.Context, tbl *icetable.Table, rowBytes, groupBytes int64) {
	defer close(s.done)
	records := func(yield func(arrow.RecordBatch, error) bool) {
		for rec := range s.records {
			if !yield(rec, nil) {
				return
			}
		}
	}
	for file, err := range icetable.WriteRecords(ctx, tbl, s.schema, records, writeOptions(tbl, rowBytes, groupBytes)...) {
		if err != nil {
			s.err = err
			return
		}
		s.files = append(s.files, file)
	}
}

// write hands rec to the writer, which releases it.
func (s *dataFileStream) write(ctx context.Context, rec arrow.RecordBatch) error {
	select {
	case s.records <- rec:
		return nil
	case <-s.done:
		rec.Release()
		if s.err != nil {
			return fmt.Errorf("write data files: %w", s.err)
		}
		return errors.New("write data files: writer stopped")
	case <-ctx.Done():
		rec.Release()
		return ctx.Err()
	}
}

func (s *dataFileStream) closeInput() {
	s.expire.Stop()
	s.closed.Do(func() { close(s.records) })
}

// finish waits for queued batches to be written and returns the files.
func (s *dataFileStream) finish() ([]iceberg.DataFile, error) {
	s.closeInput()
	<-s.done
	s.cancel()
	s.drain()
	return s.files, s.err
}

// abort cancels the writer, which abandons its in-progress file, and returns
// the files it had already completed.
func (s *dataFileStream) abort() []iceberg.DataFile {
	s.cancel()
	s.closeInput()
	<-s.done
	s.drain()
	return s.files
}

// drain releases batches the writer never took after stopping early.
func (s *dataFileStream) drain() {
	for rec := range s.records {
		rec.Release()
	}
}

type uncertainCommitError struct{ err error }

func (e uncertainCommitError) Error() string { return e.err.Error() }

func (e uncertainCommitError) Unwrap() error { return e.err }

func commitTransaction(ctx context.Context, txn *icetable.Transaction) (*icetable.Table, error) {
	updated, err := txn.Commit(ctx)
	if err != nil && !errors.Is(err, icetable.ErrCommitFailed) {
		return nil, uncertainCommitError{err: err}
	}
	return updated, err
}

func isUncertainCommit(err error) bool {
	var uncertain uncertainCommitError
	return errors.As(err, &uncertain)
}
