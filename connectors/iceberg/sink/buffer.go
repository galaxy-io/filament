package iceberg

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// stageBudget bounds the Arrow bytes that every buffer of a stage holds in
// memory together, so a run staging many tables holds stage_buffer_limit_mb in
// all rather than that much per table. A buffer whose next batch does not fit
// spills itself; it never waits on another buffer's lock.
type stageBudget struct {
	mu    sync.Mutex
	limit int64
	used  int64
}

func newStageBudget(limit int64) *stageBudget {
	return &stageBudget{limit: limit}
}

// reserve claims n bytes if they fit.
func (b *stageBudget) reserve(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used+n > b.limit {
		return false
	}
	b.used += n
	return true
}

func (b *stageBudget) release(n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used -= n
}

// recordBuf accumulates one resource's batches for a pending commit. It holds
// them in memory while they fit the stage's budget, then spills every batch
// to an Arrow IPC file (LZ4) and streams the rest straight to disk,
// with a second file holding only the key columns, so folding by key never
// decodes whole rows. Row operations stay in memory (one byte per row) beside
// the batches. An append
// or replace buffer instead writes its batches to data files as they arrive
// (see files).
// mu serializes Apply calls for the resource; Commit and Abort run after every
// Apply has returned.
type recordBuf struct {
	mu        sync.Mutex
	budget    *stageBudget
	bytes     int64 // Arrow buffer bytes appended
	count     int   // rows appended
	rowBytes  int64 // the widest batch's Arrow bytes per row
	hasUpdate bool
	hasDelete bool
	policy    *filament.WritePolicy
	schema    *arrow.Schema

	// in-memory path: retained owned batches, and the budget they hold
	mem      []*arrowbatch.Batch
	memBytes int64

	// spill path — non-nil once a batch did not fit the budget: every
	// batch, and the same batches' key columns alone
	file *spillFile
	keys *spillFile

	// keySchema and keyIdx project a batch onto its primary key columns.
	keySchema *arrow.Schema
	keyIdx    []int

	// ops holds each spilled or retained batch's operations, in batch order; nil
	// entries are all-insert batches.
	ops [][]rowmodel.Operation
	// Sparse, owned masks survive release of spilled Arrow records.
	masks  map[int]arrowbatch.Unchanged
	replay mutationReplay

	// files, when set, holds an append or replace buffer's rows as data files
	// written during the run; mem, file, and ops stay empty.
	files *streamedFiles

	// landing, when set, names the baseline rows files holds. Their keys are
	// not in the table, so a merge buffer commits them as an append.
	landing string

	// truncate empties the table at commit, before the buffer's rows land.
	truncate bool
}

// buffer returns resource's buffer, creating it on first use.
func (st *stage) buffer(resource string) *recordBuf {
	st.mu.Lock()
	defer st.mu.Unlock()
	if rb := st.buf[resource]; rb != nil {
		return rb
	}
	rb := newRecordBuf(st.budget)
	st.buf[resource] = rb
	return rb
}

func newRecordBuf(budget *stageBudget) *recordBuf {
	return &recordBuf{budget: budget}
}

func (rb *recordBuf) setPolicy(policy filament.WritePolicy) error {
	if rb.policy == nil {
		cp := policy
		cp.Keys = append([]string(nil), policy.Keys...)
		rb.policy = &cp
		return nil
	}
	if rb.policy.Capability.Mode != policy.Capability.Mode {
		return fmt.Errorf("mixed write policies %q and %q", rb.policy.Capability.Mode, policy.Capability.Mode)
	}
	if !slices.Equal(rb.policy.Keys, policy.Keys) {
		return fmt.Errorf("mixed primary keys %v and %v", rb.policy.Keys, policy.Keys)
	}
	return nil
}

// accepts reports whether the bound write policy admits op.
func (rb *recordBuf) accepts(op rowmodel.Operation) bool {
	return rb.policy != nil && rb.policy.Capability.Accepts(op)
}

func (rb *recordBuf) writeMode(fallback writeMode) writeMode {
	if rb.policy == nil {
		return fallback
	}
	switch rb.policy.Capability.Mode {
	case filament.WriteAppend:
		return writeModeAppend
	case filament.WriteReplace:
		return writeModeReplace
	case filament.WriteUpsert:
		return writeModeUpsert
	case filament.WriteDelete:
		return writeModeDelete
	case filament.WriteMerge:
		return writeModeMerge
	default:
		return fallback
	}
}

// commitMode is how the buffer commits when mode is the session's fallback.
// A truncated table takes rows that need no folding as a replace, which empties
// it in the same snapshot.
func (rb *recordBuf) commitMode(mode writeMode) writeMode {
	switch {
	case rb.truncate && len(rb.ops) == 0:
		return writeModeReplace
	case rb.landing != "":
		return writeModeAppend
	}
	return rb.writeMode(mode)
}

// add holds one batch until commit. Rows that land as they are go to data
// files now, so Commit only attaches them: an append's, a replace's, and the
// baseline rows landing names. The rest are buffered to be folded by key. An
// epoch that already holds such rows folds its baseline rows too, which is
// always correct, but files cannot take back rows a later one must fold.
func (rb *recordBuf) add(ctx context.Context, b *arrowbatch.Batch, nbytes int64, landing string, files func() *streamedFiles) error {
	if mode := rb.policy.Capability.Mode; mode == filament.WriteAppend || mode == filament.WriteReplace {
		return rb.appendFile(ctx, b, nbytes, files)
	}
	baseline := landing != "" && len(rb.ops) == 0
	switch {
	case baseline && rb.landing != "" && rb.landing != landing:
		return fmt.Errorf("baseline landings %s and %s share an epoch", rb.landing, landing)
	case baseline:
		rb.landing = landing
		return rb.appendFile(ctx, b, nbytes, func() *streamedFiles {
			f := files()
			f.landing = landing
			return f
		})
	case rb.landing != "":
		return errors.New("merge rows share an epoch with baseline rows")
	}
	return rb.append(b, nbytes)
}

// track checks a batch's schema and records its size, row count, and kinds of
// operations, which validate checks at commit.
func (rb *recordBuf) track(b *arrowbatch.Batch, nbytes int64) ([]rowmodel.Operation, error) {
	rows := b.Rows()
	ops := b.Operations().Clone()
	if rb.schema == nil {
		rb.schema = rows.Schema()
	} else if !rb.schema.Equal(rows.Schema()) {
		return nil, tableFault{fmt.Errorf("batch schema differs from the buffer's")}
	}
	rb.bytes += nbytes
	rb.count += int(rows.NumRows())
	if rows.NumRows() > 0 {
		rb.rowBytes = max(rb.rowBytes, nbytes/rows.NumRows())
	}
	for _, op := range ops {
		switch op {
		case rowmodel.OpUpdate:
			rb.hasUpdate = true
		case rowmodel.OpDelete:
			rb.hasDelete = true
		}
	}
	return ops, nil
}

// appendFile writes a batch to the resource's data files. Append and replace
// land rows as they are, so the operations are counted but not kept.
func (rb *recordBuf) appendFile(ctx context.Context, b *arrowbatch.Batch, nbytes int64, files func() *streamedFiles) error {
	if _, err := rb.track(b, nbytes); err != nil {
		return err
	}
	if rb.files == nil {
		rb.files = files()
	}
	return rb.files.write(ctx, b.Rows())
}

// append adds one batch, retaining it (the pipeline releases its reference after
// Apply) or spilling it. Every batch of a buffer must share one Arrow schema.
func (rb *recordBuf) append(b *arrowbatch.Batch, nbytes int64) error {
	ops, err := rb.track(b, nbytes)
	if err != nil {
		return err
	}
	rows := b.Rows()
	if rb.keySchema == nil {
		if err := rb.bindKeys(); err != nil {
			return err
		}
	}
	if b.HasPartialUpdates() {
		if rb.masks == nil {
			rb.masks = make(map[int]arrowbatch.Unchanged)
		}
		rb.masks[len(rb.ops)] = b.Unchanged()
	}
	rb.ops = append(rb.ops, ops)

	if rb.file == nil {
		if rb.budget.reserve(nbytes) {
			rb.mem = append(rb.mem, b.Retain())
			rb.memBytes += nbytes
			return nil
		}
		if err := rb.spill(); err != nil {
			return err
		}
	}
	return rb.spillBatch(rows)
}

// releaseMem drops the retained batches and returns their budget.
func (rb *recordBuf) releaseMem() {
	for _, b := range rb.mem {
		b.Release()
	}
	rb.mem = nil
	rb.budget.release(rb.memBytes)
	rb.memBytes = 0
}

// bindKeys resolves the policy's key columns in the buffer's schema.
func (rb *recordBuf) bindKeys() error {
	fields := make([]arrow.Field, len(rb.policy.Keys))
	idx := make([]int, len(rb.policy.Keys))
	for n, k := range rb.policy.Keys {
		found := rb.schema.FieldIndices(k)
		if len(found) == 0 {
			return fmt.Errorf("primary key %q is not in the batch schema", k)
		}
		idx[n], fields[n] = found[0], rb.schema.Field(found[0])
	}
	rb.keySchema, rb.keyIdx = arrow.NewSchema(fields, nil), idx
	return nil
}

// keyBatch projects rows onto the key columns without copying them.
func (rb *recordBuf) keyBatch(rows arrow.RecordBatch) arrow.RecordBatch {
	cols := make([]arrow.Array, len(rb.keyIdx))
	for n, c := range rb.keyIdx {
		cols[n] = rows.Column(c)
	}
	return array.NewRecordBatch(rb.keySchema, cols, rows.NumRows())
}

// spillBatch writes rows to the row file and their keys to the key file.
func (rb *recordBuf) spillBatch(rows arrow.RecordBatch) error {
	if err := rb.file.write(rows); err != nil {
		return err
	}
	keys := rb.keyBatch(rows)
	defer keys.Release()
	return rb.keys.write(keys)
}

func (rb *recordBuf) validate(mode writeMode) error {
	switch mode {
	case writeModeAppend:
		// Append lands every row as-is, so a policy that accepts updates and
		// deletes (CDC history, incremental append) is fine; only a plain
		// insert-only append rejects them.
		if (rb.hasUpdate && !rb.accepts(rowmodel.OpUpdate)) || (rb.hasDelete && !rb.accepts(rowmodel.OpDelete)) {
			return fmt.Errorf("append mode does not support update/delete rows")
		}
	case writeModeReplace:
		if rb.hasDelete {
			return fmt.Errorf("replace mode does not support delete rows")
		}
	case writeModeUpsert:
		if rb.hasDelete {
			return fmt.Errorf("upsert mode does not support delete rows")
		}
		if rb.policy == nil || len(rb.policy.Keys) == 0 {
			return fmt.Errorf("upsert mode requires primary key columns")
		}
	case writeModeDelete, writeModeMerge:
		if rb.policy == nil || len(rb.policy.Keys) == 0 {
			return fmt.Errorf("%s mode requires primary key columns", mode)
		}
	}
	return nil
}

// spill moves the retained batches to new IPC temp files and switches to disk
// mode.
func (rb *recordBuf) spill() error {
	var err error
	if rb.file, err = newSpillFile(rb.schema); err != nil {
		return err
	}
	if rb.keys, err = newSpillFile(rb.keySchema); err != nil {
		return err
	}
	for _, b := range rb.mem {
		if err := rb.spillBatch(b.Rows()); err != nil {
			return err // rb.mem still owns every batch; close releases them
		}
	}
	rb.releaseMem()
	return nil
}

// stream yields the buffered batches with their operations, in append order,
// reading a spilled file back lazily so the whole buffer is never resident at
// once. Each yielded batch belongs to fn for the duration of the call only. It
// may run more than once (a retried commit); nothing may be appended after it.
func (rb *recordBuf) stream(fn func(rows arrow.RecordBatch, ops []rowmodel.Operation) error) error {
	if rb.file == nil {
		for i, b := range rb.mem {
			if err := fn(b.Rows(), rb.ops[i]); err != nil {
				return err
			}
		}
		return nil
	}
	return rb.file.each(func(i int, rows arrow.RecordBatch) error { return fn(rows, rb.ops[i]) })
}

// streamKeys yields each buffered batch's key columns, in append order, as
// stream does the whole batches. A spilled buffer reads its key file, so the
// rest of each row is never decoded.
func (rb *recordBuf) streamKeys(fn func(i int, keys arrow.RecordBatch) error) error {
	if rb.file == nil {
		for i, b := range rb.mem {
			keys := rb.keyBatch(b.Rows())
			err := fn(i, keys)
			keys.Release()
			if err != nil {
				return err
			}
		}
		return nil
	}
	return rb.keys.each(fn)
}

// close releases retained batches, removes any temp file, and deletes data
// files no commit was attempted for. Idempotent.
func (rb *recordBuf) close(ctx context.Context) error {
	var err error
	if rb.files != nil {
		err = rb.files.abort(ctx)
		if err == nil {
			rb.files = nil
		}
	}
	rb.releaseMem()
	rb.file.close()
	rb.keys.close()
	rb.file, rb.keys = nil, nil
	return err
}

// spillFile is an Arrow IPC temp file (LZ4) written in order and then read
// back any number of times.
type spillFile struct {
	file   *os.File
	bw     *bufio.Writer
	writer *ipc.Writer
}

func newSpillFile(schema *arrow.Schema) (*spillFile, error) {
	f, err := os.CreateTemp("", "iceberg-stage-*.arrow")
	if err != nil {
		return nil, fmt.Errorf("iceberg sink: spill: %w", err)
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	w := ipc.NewWriter(bw, ipc.WithSchema(schema), ipc.WithLZ4(), ipc.WithAllocator(memory.DefaultAllocator))
	return &spillFile{file: f, bw: bw, writer: w}, nil
}

func (s *spillFile) write(rec arrow.RecordBatch) error {
	return s.writer.Write(rec)
}

// each seals the file on its first call, then yields its batches in order.
// Each batch belongs to fn for the duration of the call only.
func (s *spillFile) each(fn func(i int, rec arrow.RecordBatch) error) error {
	if s.writer != nil {
		if err := s.writer.Close(); err != nil {
			return err
		}
		if err := s.bw.Flush(); err != nil {
			return err
		}
		s.writer = nil
	}
	if _, err := s.file.Seek(0, 0); err != nil {
		return err
	}
	rdr, err := ipc.NewReader(bufio.NewReaderSize(s.file, 1<<20), ipc.WithAllocator(memory.DefaultAllocator))
	if err != nil {
		return err
	}
	defer rdr.Release()
	i := 0
	for rdr.Next() {
		if err := fn(i, rdr.RecordBatch()); err != nil {
			return err
		}
		i++
	}
	return rdr.Err()
}

// close removes the file. A nil spill file closes as a no-op.
func (s *spillFile) close() {
	if s == nil {
		return
	}
	_ = s.file.Close()
	_ = os.Remove(s.file.Name())
}
