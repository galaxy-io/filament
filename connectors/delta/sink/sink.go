// Package delta implements filament.Sink writing Arrow batches as Parquet
// data files into Delta Lake tables stored by path in Amazon S3, Google Cloud
// Storage, or a local directory. It writes the transaction log itself, with
// conditional writes, and needs no catalog or Spark cluster.
package delta

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"path"
	"slices"
	"sync"
	"time"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/delta/internal/deltalog"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

const (
	// preferredBatchBytes sizes each Apply, about one row group of a table
	// that has the write budget to itself.
	preferredBatchBytes   = 16 << 20
	defaultCommitInterval = time.Minute
	// epochBytes ends a continuous epoch, so a replayed epoch stays bounded.
	epochBytes = 256 << 20
	// commitConcurrency is how many tables a boundary commits at once.
	commitConcurrency = 8
	// A commit that loses its version is tried again up to commitRetries
	// times, after a jittered wait that doubles from commitRetryWait.
	commitRetries      = 10
	commitRetryWait    = 50 * time.Millisecond
	maxCommitRetryWait = 2 * time.Second
)

type writeMode string

const (
	writeAppend  writeMode = "append"
	writeReplace writeMode = "replace"
)

// Sink writes to Delta tables, one folder per resource under the pipeline's
// prefix.
type Sink struct {
	lifecycle sinkstate.Lifecycle
	run       filament.RunID
	store     *store
	// logStore is what the transaction log is read and committed through:
	// store, which tests wrap.
	logStore       deltalog.Store
	prefix         string
	policies       map[string]filament.WritePolicy
	ingestionTypes map[string]filament.IngestionType
	groupBytes     int64

	mu     sync.Mutex
	tables map[string]*table // populated by EnsureSchema
	active *epoch
	// uncertain is a failed commit that may still have landed, or a failure
	// after another table of the same boundary committed. Replaying either
	// can duplicate rows, so the session cannot close clean.
	uncertain error
}

// table is one resource's Delta table, as of its last read or commit.
type table struct {
	mu   sync.Mutex
	log  *deltalog.Table
	snap *deltalog.Snapshot
	// seen is the version this session read in its first EnsureSchema, or
	// the last one it committed on top of that. A replace fails if another
	// writer committed after it.
	seen       int64
	mode       writeMode
	primaryKey []string
}

// epoch is one write boundary's data files, by resource.
type epoch struct {
	mu        sync.Mutex
	writes    map[string]*tableWrite
	committed map[string]bool
}

// tableWrite is one table's files for a boundary.
type tableWrite struct {
	mu    sync.Mutex
	mode  writeMode
	files *dataFiles
	// attempted is set once a commit of the files landed or may have landed.
	// They may then be in the table, so they are never deleted. A commit that
	// definitely failed leaves it unset, so an abort deletes the files.
	attempted bool
}

// New returns an unconfigured Delta sink.
func New() *Sink {
	return &Sink{tables: map[string]*table{}}
}

var (
	_ filament.Sink            = (*Sink)(nil)
	_ filament.LiveValidatable = (*Sink)(nil)
	_ filament.Schematized     = (*Sink)(nil)
	_ filament.EpochBounded    = (*Sink)(nil)
)

// Name identifies this sink implementation.
func (s *Sink) Name() string { return "delta" }

func errorf(format string, args ...any) error {
	return fmt.Errorf("delta sink: "+format, args...)
}

// TestConnection opens the storage and lists the pipeline's folder, which
// checks the credentials and bucket or directory without writing anything.
func (s *Sink) TestConnection(ctx context.Context, cfg filament.Config) error {
	storage, err := parseStorage(cfg)
	if err != nil {
		return errorf("%w", err)
	}
	prefix, err := parsePrefix(cfg)
	if err != nil {
		return errorf("%w", err)
	}
	st, err := openStore(ctx, storage)
	if err != nil {
		return errorf("%w", err)
	}
	defer func() { _ = st.Close() }()
	if err := st.Check(ctx, prefix); err != nil {
		return errorf("list %s: %w", st.URI(prefix), err)
	}
	return nil
}

// Open reads the configuration and opens the storage.
func (s *Sink) Open(ctx context.Context, run filament.RunSpec) error {
	if err := s.open(ctx, run); err != nil {
		return err
	}
	s.lifecycle.Open()
	return nil
}

func (s *Sink) open(ctx context.Context, run filament.RunSpec) error {
	cfg := filament.NewConfig(run.Sink.Config)
	storage, err := parseStorage(cfg)
	if err != nil {
		return errorf("%w", err)
	}
	prefix, err := parsePrefix(cfg)
	if err != nil {
		return errorf("%w", err)
	}
	if _, err := commitInterval(cfg); err != nil {
		return errorf("%w", err)
	}
	st, err := openStore(ctx, storage)
	if err != nil {
		return errorf("%w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run = run.Run
	s.store = st
	s.logStore = st
	s.prefix = prefix
	s.policies = maps.Clone(run.WritePolicies)
	s.ingestionTypes = maps.Clone(run.IngestionTypes)
	s.groupBytes = rowGroupBytes(len(run.Resources))
	s.tables = map[string]*table{}
	s.active = nil
	return nil
}

// Begin starts a write boundary.
func (s *Sink) Begin(ctx context.Context) error {
	if s.store == nil {
		return sinkstate.ErrState
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.lifecycle.CheckBegin(); err != nil {
		return err
	}
	if err := s.lifecycle.MarkBegun(); err != nil {
		return err
	}
	s.mu.Lock()
	s.active = &epoch{writes: map[string]*tableWrite{}, committed: map[string]bool{}}
	s.mu.Unlock()
	return nil
}

// Apply writes a batch to the resource's data files. They join the table at
// Commit.
func (s *Sink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	if err := s.lifecycle.CheckApply(); err != nil {
		return filament.WriteReceipt{}, err
	}
	if err := ctx.Err(); err != nil {
		s.lifecycle.Fail(err)
		return filament.WriteReceipt{}, err
	}
	r, err := s.apply(ctx, b, opts)
	if err != nil {
		s.lifecycle.Fail(err)
		return filament.WriteReceipt{}, err
	}
	return r, nil
}

func (s *Sink) apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	mode, ok := writeModeOf(opts.Policy.Capability.Mode)
	if !ok {
		return filament.WriteReceipt{}, errors.Join(sinkstate.ErrState, errorf("write mode %q is not supported", opts.Policy.Capability.Mode))
	}
	s.mu.Lock()
	t, ep := s.tables[b.Resource], s.active
	s.mu.Unlock()
	if t == nil {
		return filament.WriteReceipt{}, errorf("no schema ensured for resource %q", b.Resource)
	}
	t.mu.Lock()
	schema := t.snap.Schema
	policy := opts.Policy
	if len(policy.Keys) == 0 {
		policy.Keys = slices.Clone(t.primaryKey)
	}
	t.mu.Unlock()
	if policy.Capability.RequiresPK && len(policy.Keys) == 0 {
		return filament.WriteReceipt{}, errorf("write policy %q requires a primary key for resource %q", policy.Capability.Mode, b.Resource)
	}
	if err := policy.ValidateBatch(b.Resource, b); err != nil {
		return filament.WriteReceipt{}, errorf("%w", err)
	}
	rows, err := conform(b.Rows(), schema)
	if err != nil {
		return filament.WriteReceipt{}, errorf("%s: %w", b.Resource, err)
	}
	defer rows.Release()

	tw := ep.write(b.Resource, func() *dataFiles { return newDataFiles(s.store, t.log, s.groupBytes) })
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.mode == "" {
		tw.mode = mode
	} else if tw.mode != mode {
		return filament.WriteReceipt{}, errorf("%s gets %s and %s rows in one boundary", b.Resource, tw.mode, mode)
	}
	if err := tw.files.write(ctx, rows); err != nil {
		return filament.WriteReceipt{}, errorf("%s: %w", b.Resource, err)
	}
	return filament.WriteReceipt{
		URI:      s.store.URI(t.log.Root()),
		Bytes:    arrowbatch.Bytes(b.Rows()),
		Rows:     b.NumRows(),
		WriteCRC: b.IntegrityCRC(),
	}, nil
}

// write is the resource's files for the boundary, started on first use.
func (ep *epoch) write(resource string, files func() *dataFiles) *tableWrite {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	tw := ep.writes[resource]
	if tw == nil {
		tw = &tableWrite{files: files()}
		ep.writes[resource] = tw
	}
	return tw
}

// commitJob is one table's pending commit.
type commitJob struct {
	resource string
	t        *table
	tw       *tableWrite
	mode     writeMode
}

// Commit adds each table's files in one commit per table. Atomicity is per
// table. Any error poisons the session.
func (s *Sink) Commit(ctx context.Context) error {
	if err := s.lifecycle.CheckApply(); err != nil {
		return err
	}
	if err := s.commit(ctx); err != nil {
		s.lifecycle.Fail(err)
		return err
	}
	if err := s.lifecycle.MarkCommitted(); err != nil {
		return err
	}
	s.mu.Lock()
	s.active = nil
	s.mu.Unlock()
	return nil
}

// commit finishes every table's files, then commits the tables
// commitConcurrency at a time. A replace with no rows empties its table. A
// failure starts no further commits and lets those in flight finish.
func (s *Sink) commit(ctx context.Context) error {
	s.mu.Lock()
	ep := s.active
	resources := slices.Sorted(maps.Keys(s.tables))
	s.mu.Unlock()

	var jobs []commitJob
	for _, resource := range resources {
		s.mu.Lock()
		t := s.tables[resource]
		s.mu.Unlock()
		tw := ep.writes[resource]
		mode := t.mode
		if tw == nil {
			if mode != writeReplace {
				continue
			}
			tw = ep.write(resource, func() *dataFiles { return newDataFiles(s.store, t.log, s.groupBytes) })
		}
		if tw.mode != "" {
			mode = tw.mode
		}
		if err := tw.files.finish(ctx); err != nil {
			return errorf("%s: %w", resource, err)
		}
		if mode == writeAppend && len(tw.files.done) == 0 {
			continue
		}
		jobs = append(jobs, commitJob{resource: resource, t: t, tw: tw, mode: mode})
	}

	var (
		mu    sync.Mutex
		first error
		wg    sync.WaitGroup
	)
	failed := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return first != nil
	}
	slots := make(chan struct{}, commitConcurrency)
	for _, job := range jobs {
		slots <- struct{}{}
		if failed() {
			<-slots
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			err := s.commitTable(ctx, job)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				err = errorf("commit %s: %w", job.resource, err)
				if first == nil {
					first = err
				}
				var uncertain *deltalog.UncertainError
				if errors.As(err, &uncertain) {
					s.markUncertain(err)
				}
				return
			}
			ep.mu.Lock()
			ep.committed[job.resource] = true
			ep.mu.Unlock()
		})
	}
	wg.Wait()
	if first != nil && len(ep.committed) > 0 {
		s.markUncertain(first)
	}
	return first
}

func (s *Sink) markUncertain(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.uncertain == nil {
		s.uncertain = err
	}
}

// commitTable commits one table's files as its next version. An append that
// loses its version to another writer is tried again at the next one, unless
// that writer changed the table so the files no longer fit. A replace is not
// tried again, since that would discard the other writer's rows.
func (s *Sink) commitTable(ctx context.Context, job commitJob) error {
	t, files := job.t, job.tw.files
	t.mu.Lock()
	defer t.mu.Unlock()
	txnID := newTxnID()
	for attempt := 0; ; attempt++ {
		if _, err := t.log.Update(ctx, t.snap); err != nil {
			return fmt.Errorf("read log: %w", err)
		}
		if err := t.snap.CheckWritable(job.mode == writeReplace); err != nil {
			return err
		}
		if job.mode == writeReplace && t.snap.Version != t.seen {
			// Replacing now would also remove the other writer's files.
			return fmt.Errorf("another writer committed version %d during the replace: %w", t.snap.Version, deltalog.ErrConflict)
		}
		for _, f := range files.done {
			if err := fits(f, t.snap.Schema); err != nil {
				return fmt.Errorf("the table changed while its files were written: %w", err)
			}
		}
		actions := writeActions(t.snap, files, job.mode, txnID)
		err := t.log.Commit(ctx, t.snap.Version+1, actions)
		var uncertain *deltalog.UncertainError
		if err == nil || errors.As(err, &uncertain) {
			job.tw.attempted = true
		}
		if err == nil {
			t.seen = t.snap.Version + 1
		}
		if err == nil || job.mode == writeReplace || attempt == commitRetries || !errors.Is(err, deltalog.ErrConflict) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(retryWait(attempt)):
		}
	}
}

// retryWait is how long to wait before retry attempt+1: a random part of a
// doubling bound, so writers that collided do not collide again in step.
func retryWait(attempt int) time.Duration {
	bound := min(commitRetryWait<<attempt, maxCommitRetryWait)
	return bound/2 + rand.N(bound/2+1) //nolint:gosec // jitter, not a secret
}

// fits checks that a data file's columns still match the table: each is
// still a column of the same type, and every NOT NULL column is among them
// and holds no nulls.
func fits(f writtenFile, table deltalog.Schema) error {
	for i, field := range f.schema.Fields() {
		col, ok := table.Field(field.Name)
		if !ok {
			return fmt.Errorf("column %q is gone", field.Name)
		}
		want, err := columnType(col)
		if err != nil {
			return err
		}
		if !arrow.TypeEqual(want, field.Type) {
			return fmt.Errorf("column %q is now %s", field.Name, want)
		}
		if !col.Nullable && f.nulls[i] > 0 {
			return fmt.Errorf("column %q is now NOT NULL", field.Name)
		}
	}
	for _, col := range table.Fields {
		if !col.Nullable && len(f.schema.FieldIndices(col.Name)) == 0 {
			return fmt.Errorf("column %q is now NOT NULL", col.Name)
		}
	}
	return nil
}

// writeActions is the commit that adds files to the table: an append, or a
// replace that also removes every file the table holds.
func writeActions(snap *deltalog.Snapshot, files *dataFiles, mode writeMode, txnID string) []deltalog.Action {
	now := time.Now().UnixMilli()
	adds := files.adds()
	var removes []deltalog.Remove
	if mode == writeReplace {
		for _, add := range snap.Files() {
			removes = append(removes, deltalog.RemoveFor(add, now))
		}
	}
	var bytes int64
	for _, add := range adds {
		bytes += add.Size
	}
	blind := mode == writeAppend
	saveMode := "Append"
	if mode == writeReplace {
		saveMode = "Overwrite"
	}
	actions := make([]deltalog.Action, 0, 1+len(removes)+len(adds))
	actions = append(actions, deltalog.Action{CommitInfo: &deltalog.CommitInfo{
		Timestamp:           now,
		Operation:           "WRITE",
		OperationParameters: map[string]string{"mode": saveMode, "partitionBy": "[]"},
		IsBlindAppend:       &blind,
		OperationMetrics: map[string]string{
			"numFiles":        fmt.Sprint(len(adds)),
			"numOutputRows":   fmt.Sprint(files.rows()),
			"numOutputBytes":  fmt.Sprint(bytes),
			"numRemovedFiles": fmt.Sprint(len(removes)),
		},
		EngineInfo: engineInfo(),
		TxnID:      txnID,
	}})
	for i := range removes {
		actions = append(actions, deltalog.Action{Remove: &removes[i]})
	}
	for i := range adds {
		actions = append(actions, deltalog.Action{Add: &adds[i]})
	}
	return actions
}

// Abort deletes the data files of tables no commit was tried for. It cannot
// undo tables that committed. A file it fails to delete is in no table, so
// that is logged and does not fail the abort.
func (s *Sink) Abort(ctx context.Context) error {
	if err := s.lifecycle.CheckAbort(); err != nil {
		return err
	}
	s.mu.Lock()
	ep := s.active
	s.active = nil
	s.mu.Unlock()
	if ep == nil {
		return nil
	}
	ep.mu.Lock()
	for resource, tw := range ep.writes {
		if tw.attempted {
			tw.files.discard()
			continue
		}
		if err := tw.files.remove(ctx); err != nil {
			slog.WarnContext(ctx, "delta sink left uncommitted data files behind", "component", "delta", "event.name", "delta.abort.cleanup_failed", "run_id", s.run, "resource", resource, "error", err)
		}
	}
	ep.mu.Unlock()
	return s.lifecycle.MarkAborted()
}

// Close is called after all Apply calls have joined. A commit that may have
// landed, or a failure after another table committed, leaves the destination
// uncertain.
func (s *Sink) Close(ctx context.Context) error {
	if closed, err := s.lifecycle.Closed(); closed {
		return err
	}
	var err error
	s.mu.Lock()
	active := s.active != nil
	s.mu.Unlock()
	if active {
		err = s.Abort(ctx)
	}
	s.mu.Lock()
	if s.uncertain != nil {
		err = errors.Join(err, errors.New("delta epoch: destination quiescence is unproven"), s.uncertain)
	}
	st := s.store
	s.store = nil
	s.mu.Unlock()
	if st != nil {
		err = errors.Join(err, st.Close())
	}
	err = errors.Join(err, ctx.Err())
	s.lifecycle.MarkClosed(err)
	return err
}

func writeModeOf(mode filament.WriteMode) (writeMode, bool) {
	switch mode {
	case filament.WriteAppend:
		return writeAppend, true
	case filament.WriteReplace:
		return writeReplace, true
	default:
		return "", false
	}
}

// writeModeFor is the mode the run's policies give resource, or empty for a
// mode this sink does not write.
func (s *Sink) writeModeFor(resource string) writeMode {
	policy, ok := s.policies[resource]
	if !ok {
		policy, ok = s.policies[""]
	}
	if !ok {
		policy = filament.TypeFor(s.ingestionTypes, resource).WritePolicy()
	}
	mode, _ := writeModeOf(policy.Capability.Mode)
	return mode
}

// tableRoot is the key prefix of resource's table.
func (s *Sink) tableRoot(resource string) string {
	return path.Join(s.prefix, resource)
}
