package delta

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/compress"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/google/uuid"
	"gocloud.dev/blob"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/delta/internal/deltalog"
)

// targetFileBytes is the compressed size a data file is finished at. arrow-go
// counts a row group's bytes once it is cut, so a file can pass it by up to
// one row group.
var targetFileBytes int64 = 128 << 20

// The Arrow size of each file's row group is its share of writeBufferBytes,
// held between minRowGroupBytes and maxRowGroupBytes. arrow-go keeps a whole
// row group in memory until it is cut, so the budget bounds what a run's open
// files hold.
const (
	writeBufferBytes int64 = 256 << 20
	minRowGroupBytes int64 = 4 << 20
	maxRowGroupBytes int64 = 64 << 20
)

// rowGroupBytes splits the write budget between tables, each of which keeps a
// file open. Each share is halved because arrow-go grows a buffered row group
// by doubling.
func rowGroupBytes(tables int) int64 {
	return min(maxRowGroupBytes, max(minRowGroupBytes, writeBufferBytes/int64(2*max(1, tables))))
}

// writerProperties are the Parquet settings of every data file: snappy, as
// Delta writers default to, and column statistics for readers that prune.
func writerProperties() *parquet.WriterProperties {
	return parquet.NewWriterProperties(
		parquet.WithCompression(compress.Codecs.Snappy),
		parquet.WithStats(true),
	)
}

// dataFiles writes one table's rows for one commit to Parquet data files in
// the table's folder. Files stay out of the table until a commit adds them,
// and are deleted if the write is abandoned before any commit was tried.
type dataFiles struct {
	store      *store
	table      *deltalog.Table
	groupBytes int64

	current *dataFile
	done    []writtenFile
	// keys is every file started, for cleanup.
	keys []string
}

// writtenFile is a finished data file, the columns it holds, and its rows.
type writtenFile struct {
	add    deltalog.Add
	schema *arrow.Schema
	rows   int64
	// nulls counts each column's nulls, so a commit can refuse a file whose
	// column another writer made NOT NULL after the rows were checked.
	nulls []int64
}

// dataFile is a data file being written.
type dataFile struct {
	rel    string
	cancel context.CancelFunc
	w      *blob.Writer
	count  *countingWriter
	fw     *pqarrow.FileWriter
	schema *arrow.Schema
	rows   int64
	nulls  []int64
	// groupBytes is the Arrow size written to the open row group.
	groupBytes int64
}

// countingWriter counts what reaches the object, which is the file's size.
// It has no Close, so closing the Parquet writer leaves the object open.
type countingWriter struct {
	w interface{ Write([]byte) (int, error) }
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func newDataFiles(st *store, table *deltalog.Table, groupBytes int64) *dataFiles {
	return &dataFiles{store: st, table: table, groupBytes: groupBytes}
}

// write adds conformed rows. Rows with other columns than the open file's
// start a new file. An empty batch writes nothing, so it adds no empty file.
func (d *dataFiles) write(ctx context.Context, rows arrow.RecordBatch) error {
	if rows.NumRows() == 0 {
		return nil
	}
	if d.current != nil && !d.current.schema.Equal(rows.Schema()) {
		if err := d.finish(ctx); err != nil {
			return err
		}
	}
	if d.current == nil {
		if err := d.open(ctx, rows.Schema()); err != nil {
			return err
		}
	}
	f := d.current
	// Cancelling this Apply stops the file's upload, which may block while
	// it flushes.
	defer context.AfterFunc(ctx, f.cancel)()
	nbytes := arrowbatch.Bytes(rows)
	if f.groupBytes > 0 && f.groupBytes+nbytes > d.groupBytes {
		if err := f.fw.NewBufferedRowGroupChecked(); err != nil {
			return d.fail(err)
		}
		f.groupBytes = 0
	}
	if err := f.fw.WriteBuffered(rows); err != nil {
		return d.fail(err)
	}
	f.groupBytes += nbytes
	f.rows += rows.NumRows()
	for i, col := range rows.Columns() {
		f.nulls[i] += int64(col.NullN())
	}
	if f.fw.TotalCompressedBytes() >= targetFileBytes {
		return d.finish(ctx)
	}
	return nil
}

func (d *dataFiles) open(ctx context.Context, schema *arrow.Schema) error {
	rel := fmt.Sprintf("part-00000-%s-c000.snappy.parquet", uuid.NewString())
	key := d.table.Key(rel)
	// The file outlives the Apply that starts it, so only discard, or the
	// Apply or Commit working on it, cancels it. Starting it writes the
	// Parquet header to the upload, which this Apply can cancel too.
	fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer context.AfterFunc(ctx, cancel)()
	w, err := d.store.Create(fctx, key)
	if err != nil {
		cancel()
		return fmt.Errorf("create data file: %w", err)
	}
	d.keys = append(d.keys, key)
	count := &countingWriter{w: w}
	fw, err := pqarrow.NewFileWriter(schema, count, writerProperties(), pqarrow.DefaultWriterProps())
	if err != nil {
		cancel()
		_ = w.Close()
		return fmt.Errorf("start data file: %w", err)
	}
	d.current = &dataFile{rel: rel, cancel: cancel, w: w, count: count, fw: fw, schema: schema, nulls: make([]int64, schema.NumFields())}
	return nil
}

// finish completes the open file, if any, and records it for the commit.
// Cancelling ctx stops the upload.
func (d *dataFiles) finish(ctx context.Context) error {
	f := d.current
	if f == nil {
		return nil
	}
	d.current = nil
	defer f.cancel()
	defer context.AfterFunc(ctx, f.cancel)()
	if err := ctx.Err(); err != nil {
		f.discard()
		return fmt.Errorf("finish data file: %w", err)
	}
	if err := f.fw.Close(); err != nil {
		f.cancel()
		_ = f.w.Close()
		return fmt.Errorf("finish data file: %w", err)
	}
	if err := f.w.Close(); err != nil {
		return fmt.Errorf("upload data file: %w", err)
	}
	d.done = append(d.done, writtenFile{
		add: deltalog.Add{
			Path:             f.rel,
			PartitionValues:  map[string]*string{},
			Size:             f.count.n,
			ModificationTime: time.Now().UnixMilli(),
			DataChange:       true,
			Stats:            deltalog.Stats(f.rows),
		},
		schema: f.schema,
		rows:   f.rows,
		nulls:  f.nulls,
	})
	return nil
}

// fail discards the open file after a write error.
func (d *dataFiles) fail(err error) error {
	d.discard()
	return fmt.Errorf("write data file: %w", err)
}

// discard abandons the open file without creating its object.
func (d *dataFiles) discard() {
	f := d.current
	if f == nil {
		return
	}
	d.current = nil
	f.discard()
}

// discard cancels the file's upload. Closing the upload before the Parquet
// writer deletes the partial object without first encoding the buffered row
// group, which the writer then fails to write.
func (f *dataFile) discard() {
	f.cancel()
	_ = f.w.Close()
	_ = f.fw.Close()
}

// adds are the finished files' add actions.
func (d *dataFiles) adds() []deltalog.Add {
	out := make([]deltalog.Add, len(d.done))
	for i, f := range d.done {
		out[i] = f.add
	}
	return out
}

// rows is the number of rows in finished files.
func (d *dataFiles) rows() int64 {
	var n int64
	for _, f := range d.done {
		n += f.rows
	}
	return n
}

// remove discards the open file and deletes every file written. It is only
// for files no commit has tried to add.
func (d *dataFiles) remove(ctx context.Context) error {
	d.discard()
	var errs []error
	for _, key := range d.keys {
		if err := d.store.Delete(ctx, key); err != nil {
			errs = append(errs, err)
		}
	}
	d.keys, d.done = nil, nil
	return errors.Join(errs...)
}
