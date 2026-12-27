package redshift

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/sinkstate"
	"github.com/galaxy-io/filament/rowmodel"
)

// fakeRedshift records every statement run on the pool or a transaction,
// answers the replay-ledger lookup and row count, and fails statements on
// demand. Statements of a rolled-back transaction stay recorded; committed
// ones are also kept in committed.
type fakeRedshift struct {
	mu         sync.Mutex
	statements []string
	committed  []string
	fail       func(statement string) error
}

func (f *fakeRedshift) record(statement string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statements = append(f.statements, statement)
	if f.fail != nil {
		return f.fail(statement)
	}
	return nil
}

func matching(statements []string, prefix string) []string {
	var out []string
	for _, statement := range statements {
		if strings.HasPrefix(statement, prefix) {
			out = append(out, statement)
		}
	}
	return out
}

func (f *fakeRedshift) ran(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return matching(f.statements, prefix)
}

func (f *fakeRedshift) durable(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return matching(f.committed, prefix)
}

func (f *fakeRedshift) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if err := f.record(sql); err != nil {
		return pgconn.CommandTag{}, err
	}
	f.mu.Lock()
	f.committed = append(f.committed, sql)
	f.mu.Unlock()
	return pgconn.CommandTag{}, nil
}

func (f *fakeRedshift) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("query unsupported")
}

func (f *fakeRedshift) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	return f.row(sql)
}

func (f *fakeRedshift) row(sql string) fakeRow {
	if err := f.record(sql); err != nil {
		return fakeRow{err: err}
	}
	if strings.HasPrefix(sql, "SELECT COUNT(*)") {
		return fakeRow{value: 2}
	}
	return fakeRow{err: pgx.ErrNoRows}
}

func (f *fakeRedshift) Begin(context.Context) (pgx.Tx, error) { return &fakeTx{f: f}, nil }
func (f *fakeRedshift) Close()                                {}

type fakeTx struct {
	pgx.Tx
	f       *fakeRedshift
	pending []string
	done    bool
}

func (t *fakeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if err := t.f.record(sql); err != nil {
		return pgconn.CommandTag{}, err
	}
	t.pending = append(t.pending, sql)
	return pgconn.CommandTag{}, nil
}

func (t *fakeTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row { return t.f.row(sql) }

func (t *fakeTx) Commit(context.Context) error {
	if t.done {
		return pgx.ErrTxClosed
	}
	t.done = true
	t.f.mu.Lock()
	t.f.committed = append(t.f.committed, t.pending...)
	t.f.mu.Unlock()
	return nil
}

func (t *fakeTx) Rollback(context.Context) error { t.done = true; return nil }

type fakeRow struct {
	value int
	err   error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*int) = r.value
	return nil
}

var testModel = rowmodel.Schema{
	Fields:     []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64}},
	PrimaryKey: []string{"id"},
}

func newTestSink(t *testing.T, db *fakeRedshift, s3 *fakeS3, isolate bool, ingestion filament.IngestionType) *Sink {
	t.Helper()
	capability := ingestion.WriteCapability()
	s := New()
	s.pool = db
	s.staging = &stagingStore{client: s3, bucket: "loads", prefix: "filament/pipeline-1"}
	s.run = "run-1"
	s.database = "dev"
	s.schema = "sc"
	s.ledger = qualified("sc", "_filament_load_batches")
	s.policies = map[string]filament.WritePolicy{"": {Capability: capability, Keys: []string{"id"}}}
	s.tables = map[string]tableDefinition{}
	for _, resource := range []string{"a", "b"} {
		table, err := defineTable("sc", resource, testModel, capability.Mode, s.run)
		if err != nil {
			t.Fatal(err)
		}
		s.tables[resource] = table
	}
	s.isolate = isolate
	s.lifecycle.Open()
	if err := s.Begin(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s
}

func testBatch(t *testing.T, resource string) *arrowbatch.Batch {
	t.Helper()
	builder := array.NewInt64Builder(memory.DefaultAllocator)
	defer builder.Release()
	builder.AppendValues([]int64{1, 2}, nil)
	column := builder.NewArray()
	defer column.Release()
	schema := arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}}, nil)
	batch := arrowbatch.NewBatch(array.NewRecordBatch(schema, []arrow.Array{column}, 2), arrowbatch.Operations{})
	batch.Resource = resource
	batch.Seq = 1
	t.Cleanup(batch.Release)
	return batch
}

func apply(t *testing.T, s *Sink, resource string) error {
	t.Helper()
	_, err := s.Apply(t.Context(), testBatch(t, resource), filament.ApplyOptions{Policy: s.policies[""]})
	return err
}

func failOn(prefix string, err error) func(string) error {
	return func(statement string) error {
		if strings.HasPrefix(statement, prefix) {
			return err
		}
		return nil
	}
}

var errNoPrivilege = &pgconn.PgError{Code: "42501", Message: "permission denied for relation a"}

// applyTarget is the statement that writes resource's rows on Apply.
func applyTarget(s *Sink, resource string, keyed bool) string {
	table := s.tables[resource]
	destination := table.qualified
	if table.replacement != "" {
		destination = table.replacement
	}
	if keyed {
		return "DELETE FROM " + destination + " USING"
	}
	return "INSERT INTO " + destination + " ("
}

func TestIsolationContainsTableFailure(t *testing.T) {
	for _, ingestion := range []filament.IngestionType{filament.IngestionFullReplace, filament.IngestionFullAppend, filament.IngestionFullUpsert} {
		t.Run(string(ingestion), func(t *testing.T) {
			db := &fakeRedshift{}
			s3 := &fakeS3{objects: map[string][]byte{}}
			s := newTestSink(t, db, s3, true, ingestion)
			if !s.IsolatesResources() {
				t.Fatal("IsolatesResources = false under isolation")
			}
			keyed := ingestion == filament.IngestionFullUpsert
			db.fail = failOn(applyTarget(s, "a", keyed), errNoPrivilege)

			err := apply(t, s, "a")
			var scoped *filament.ResourceError
			if !errors.As(err, &scoped) || scoped.Resource != "a" {
				t.Fatalf("Apply(a) error = %v, want ResourceError for a", err)
			}
			if err := apply(t, s, "a"); !errors.As(err, &scoped) {
				t.Fatalf("second Apply(a) error = %v, want blocked resource", err)
			}
			if err := apply(t, s, "b"); err != nil {
				t.Fatalf("Apply(b) = %v", err)
			}
			if err := s.AbortResource(t.Context(), "a"); err != nil {
				t.Fatalf("AbortResource(a) = %v", err)
			}
			if err := s.Commit(t.Context()); err != nil {
				t.Fatalf("Commit = %v", err)
			}

			if len(s3.objects) != 0 {
				t.Fatalf("staged objects left behind: %v", s3.objects)
			}
			if got := db.durable(applyTarget(s, "a", keyed)); len(got) != 0 {
				t.Fatalf("A's failed write became durable: %v", got)
			}
			if got := db.durable(applyTarget(s, "b", keyed)); len(got) != 1 {
				t.Fatalf("B writes = %v, want one", got)
			}
			a, b := s.tables["a"], s.tables["b"]
			if ingestion != filament.IngestionFullReplace {
				if got := db.ran("DROP TABLE IF EXISTS"); len(got) != 0 {
					t.Fatalf("durable mode dropped tables: %v", got)
				}
				return
			}
			if got := db.durable("DROP TABLE IF EXISTS "); len(got) != 1 || got[0] != "DROP TABLE IF EXISTS "+a.replacement {
				t.Fatalf("drops = %v, want only A's replacement", got)
			}
			if got := db.durable("DELETE FROM " + s.ledger); len(got) != 1 {
				t.Fatalf("ledger cleanup = %v, want A's only", got)
			}
			if got := db.durable("LOCK TABLE " + a.qualified); len(got) != 0 {
				t.Fatalf("aborted A was promoted: %v", got)
			}
			if got := db.durable("INSERT INTO " + b.qualified + " ("); len(got) != 1 {
				t.Fatalf("B promotion = %v, want one", got)
			}
		})
	}
}

func TestIsolationSessionFailures(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*fakeRedshift, *fakeS3)
	}{
		{"S3 upload", func(_ *fakeRedshift, s3 *fakeS3) { s3.putErr = errors.New("AccessDenied") }},
		{"replay ledger privilege", func(db *fakeRedshift, _ *fakeS3) {
			db.fail = failOn("SELECT payload_hash", errNoPrivilege)
		}},
		{"load table creation privilege", func(db *fakeRedshift, _ *fakeS3) {
			db.fail = failOn("CREATE TEMP TABLE", errNoPrivilege)
		}},
		{"internal COPY error", func(db *fakeRedshift, _ *fakeS3) {
			db.fail = failOn("COPY ", &pgconn.PgError{Code: "XX000", Message: "S3ServiceException"})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := &fakeRedshift{}
			s3 := &fakeS3{objects: map[string][]byte{}}
			s := newTestSink(t, db, s3, true, filament.IngestionFullReplace)
			tt.setup(db, s3)
			err := apply(t, s, "a")
			var scoped *filament.ResourceError
			if err == nil || errors.As(err, &scoped) {
				t.Fatalf("Apply(a) error = %v, want session error", err)
			}
			db.fail, s3.putErr = nil, nil
			if err := apply(t, s, "b"); !errors.Is(err, sinkstate.ErrState) {
				t.Fatalf("Apply(b) after session failure = %v, want ErrState", err)
			}
			if err := s.Commit(t.Context()); err == nil {
				t.Fatal("Commit succeeded after a session failure")
			}
		})
	}
}

func TestAbortResourceReportsCleanupFailure(t *testing.T) {
	t.Run("replacement drop", func(t *testing.T) {
		db := &fakeRedshift{}
		s := newTestSink(t, db, &fakeS3{objects: map[string][]byte{}}, true, filament.IngestionFullReplace)
		dropErr := errors.New("drop failed")
		db.fail = failOn("DROP TABLE IF EXISTS", dropErr)
		if err := s.AbortResource(t.Context(), "a"); !errors.Is(err, dropErr) {
			t.Fatalf("AbortResource = %v, want drop error", err)
		}
	})
	t.Run("ledger delete", func(t *testing.T) {
		db := &fakeRedshift{}
		s := newTestSink(t, db, &fakeS3{objects: map[string][]byte{}}, true, filament.IngestionFullReplace)
		deleteErr := errors.New("delete failed")
		db.fail = failOn("DELETE FROM "+s.ledger, deleteErr)
		if err := s.AbortResource(t.Context(), "a"); !errors.Is(err, deleteErr) {
			t.Fatalf("AbortResource = %v, want ledger error", err)
		}
	})
	t.Run("staged objects", func(t *testing.T) {
		db := &fakeRedshift{}
		s3 := &fakeS3{objects: map[string][]byte{}, deleteErr: errors.New("SlowDown")}
		s := newTestSink(t, db, s3, true, filament.IngestionFullAppend)
		db.fail = failOn(applyTarget(s, "a", false), errNoPrivilege)
		var scoped *filament.ResourceError
		if err := apply(t, s, "a"); !errors.As(err, &scoped) {
			t.Fatalf("Apply(a) = %v, want ResourceError", err)
		}
		if err := s.AbortResource(t.Context(), "a"); err == nil {
			t.Fatal("AbortResource ignored staged objects it could not delete")
		}
		s3.deleteErr = nil
		if err := s.AbortResource(t.Context(), "a"); err != nil {
			t.Fatalf("retried AbortResource = %v", err)
		}
		if len(s3.objects) != 0 {
			t.Fatalf("staged objects left behind: %v", s3.objects)
		}
	})
}

func TestStrictApplyFailureIsSessionScoped(t *testing.T) {
	db := &fakeRedshift{}
	s := newTestSink(t, db, &fakeS3{objects: map[string][]byte{}}, false, filament.IngestionFullReplace)
	if s.IsolatesResources() {
		t.Fatal("IsolatesResources = true without isolation")
	}
	db.fail = failOn(applyTarget(s, "a", false), errNoPrivilege)
	err := apply(t, s, "a")
	var scoped *filament.ResourceError
	if !errors.Is(err, errNoPrivilege) || errors.As(err, &scoped) {
		t.Fatalf("strict Apply(a) error = %v, want unscoped driver error", err)
	}
	if err := s.AbortResource(t.Context(), "a"); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("strict AbortResource = %v, want ErrState", err)
	}
	if err := s.Abort(t.Context()); err != nil {
		t.Fatalf("Abort = %v", err)
	}
	if got := db.durable("DROP TABLE IF EXISTS"); len(got) != 2 {
		t.Fatalf("strict Abort drops = %v, want both replacements", got)
	}
	dropErr := errors.New("drop failed")
	db.fail = failOn("DROP TABLE IF EXISTS", dropErr)
	if err := s.Abort(t.Context()); !errors.Is(err, dropErr) {
		t.Fatalf("Abort = %v, want reported drop error", err)
	}
}

func TestTableScopedWriteClassification(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"privilege on destination", onDestination(errNoPrivilege), true},
		{"missing column on destination", onDestination(&pgconn.PgError{Code: "42703"}), true},
		{"bad value on destination", onDestination(&pgconn.PgError{Code: "22P02"}), true},
		{"constraint on destination", onDestination(&pgconn.PgError{Code: "23502"}), true},
		{"bad value on load table", onLoad(&pgconn.PgError{Code: "22003"}), true},
		{"privilege on load table", onLoad(errNoPrivilege), false},
		{"internal on destination", onDestination(&pgconn.PgError{Code: "XX000"}), false},
		{"serialization on destination", onDestination(&pgconn.PgError{Code: "40001"}), false},
		{"connection on destination", onDestination(&pgconn.PgError{Code: "08006"}), false},
		{"unmarked privilege", errNoPrivilege, false},
		{"plain error", onDestination(errors.New("boom")), false},
	}
	for _, tt := range tests {
		if got := tableScopedWrite(tt.err); got != tt.want {
			t.Errorf("%s: tableScopedWrite = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestStrictCleanupDoesNotRetainKeys(t *testing.T) {
	store := &fakeS3{objects: map[string][]byte{}, deleteErr: errors.New("SlowDown")}
	s := newTestSink(t, &fakeRedshift{}, store, false, filament.IngestionFullAppend)
	if err := apply(t, s, "a"); err != nil {
		t.Fatal(err)
	}
	if len(store.objects) == 0 || len(s.leftover) != 0 {
		t.Fatalf("objects=%d retained=%v", len(store.objects), s.leftover)
	}
}

func TestSessionAbortRetriesAllStagedObjects(t *testing.T) {
	denied := errors.New("delete denied")
	store := &fakeS3{objects: map[string][]byte{}, deleteErr: denied}
	s := newTestSink(t, &fakeRedshift{}, store, true, filament.IngestionFullAppend)
	for _, name := range []string{"a", "b"} {
		if err := apply(t, s, name); err != nil {
			t.Fatal(err)
		}
	}
	// The runner stops resource cleanup on a's error and aborts the session.
	if err := s.AbortResource(t.Context(), "a"); !errors.Is(err, denied) {
		t.Fatalf("resource abort = %v", err)
	}
	err := s.Abort(t.Context())
	if !errors.Is(err, denied) || !strings.Contains(err.Error(), "\"a\"") || !strings.Contains(err.Error(), "\"b\"") {
		t.Fatalf("session abort = %v, want both failures", err)
	}
	store.deleteErr = nil
	if err := s.Abort(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(store.objects) != 0 || len(s.leftover) != 0 {
		t.Fatalf("objects=%d retained=%v", len(store.objects), s.leftover)
	}
}
