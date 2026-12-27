package snowflake

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	gosnowflake "github.com/snowflakedb/gosnowflake/v2"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/sinkstate"
	"github.com/galaxy-io/filament/rowmodel"
)

// fakeSnowflake is a database/sql driver that records statements, answers PUT
// and COPY with Snowflake-shaped results, and fails statements on demand.
type fakeSnowflake struct {
	mu         sync.Mutex
	statements []string
	fail       func(statement string) error
}

func (f *fakeSnowflake) Connect(context.Context) (driver.Conn, error) { return &fakeConn{f: f}, nil }
func (f *fakeSnowflake) Driver() driver.Driver                        { return nil }

func (f *fakeSnowflake) record(statement string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statements = append(f.statements, statement)
	if f.fail != nil {
		return f.fail(statement)
	}
	return nil
}

func (f *fakeSnowflake) ran(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, statement := range f.statements {
		if strings.HasPrefix(statement, prefix) {
			out = append(out, statement)
		}
	}
	return out
}

type fakeConn struct{ f *fakeSnowflake }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare unsupported")
}
func (c *fakeConn) Close() error              { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) { return fakeTx{}, nil }
func (c *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return fakeTx{}, nil
}

func (c *fakeConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if err := c.f.record(query); err != nil {
		return nil, err
	}
	return driver.RowsAffected(0), nil
}

func (c *fakeConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if err := c.f.record(query); err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(query, "PUT "):
		return &fakeRows{columns: []string{"status"}, values: [][]driver.Value{{"UPLOADED"}}}, nil
	case strings.HasPrefix(query, "COPY INTO "):
		return &fakeRows{columns: []string{"status", "rows_loaded"}, values: [][]driver.Value{{"LOADED", "2"}}}, nil
	default:
		return &fakeRows{}, nil
	}
}

type fakeTx struct{}

func (fakeTx) Commit() error   { return nil }
func (fakeTx) Rollback() error { return nil }

type fakeRows struct {
	columns []string
	values  [][]driver.Value
}

func (r *fakeRows) Columns() []string { return r.columns }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if len(r.values) == 0 {
		return io.EOF
	}
	copy(dest, r.values[0])
	r.values = r.values[1:]
	return nil
}

var testModel = rowmodel.Schema{
	Fields:     []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64}},
	PrimaryKey: []string{"id"},
}

func newTestSink(t *testing.T, fake *fakeSnowflake, isolate bool, ingestion filament.IngestionType) *Sink {
	t.Helper()
	capability := ingestion.WriteCapability()
	s := New()
	s.db = sql.OpenDB(fake)
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	s.run = "run-1"
	s.database = "DB"
	s.schema = "SC"
	s.policies = map[string]filament.WritePolicy{"": {Capability: capability, Keys: []string{"id"}}}
	s.tables = map[string]tableDefinition{}
	for _, resource := range []string{"a", "b"} {
		table, err := defineTable("DB", "SC", resource, testModel)
		if err != nil {
			t.Fatal(err)
		}
		table.replace = capability.Mode == filament.WriteReplace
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

var (
	errNoPrivilege = &gosnowflake.SnowflakeError{Number: 3001, SQLState: "42501", Message: "Insufficient privileges to operate on table"}
	errAuthExpired = &gosnowflake.SnowflakeError{Number: 390114, SQLState: "08001", Message: "Authentication token has expired"}
)

func TestIsolationContainsTableFailure(t *testing.T) {
	for _, ingestion := range []filament.IngestionType{filament.IngestionFullReplace, filament.IngestionFullAppend, filament.IngestionFullUpsert} {
		t.Run(string(ingestion), func(t *testing.T) {
			fake := &fakeSnowflake{}
			s := newTestSink(t, fake, true, ingestion)
			if !s.IsolatesResources() {
				t.Fatal("IsolatesResources = false under isolation")
			}
			target := `COPY INTO "DB"."SC"."a"`
			keyed := ingestion == filament.IngestionFullUpsert
			if keyed {
				target = `MERGE INTO "DB"."SC"."a"`
			}
			fake.fail = failOn(target, errNoPrivilege)

			err := apply(t, s, "a")
			var scoped *filament.ResourceError
			if !errors.As(err, &scoped) || scoped.Resource != "a" {
				t.Fatalf("Apply(a) error = %v, want ResourceError for a", err)
			}
			before := len(fake.ran(""))
			if err := apply(t, s, "a"); !errors.As(err, &scoped) {
				t.Fatalf("second Apply(a) error = %v, want blocked resource", err)
			}
			if len(fake.ran("")) != before {
				t.Fatal("blocked Apply issued SQL")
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

			aDir := stageDirectory(s.tables["a"], s.run)
			if got := fake.ran("REMOVE " + aDir); len(got) == 0 || got[len(got)-1] != "REMOVE "+aDir {
				t.Fatalf("A's stage directory was not removed: %v", fake.ran("REMOVE"))
			}
			truncates := fake.ran("TRUNCATE TABLE")
			if ingestion == filament.IngestionFullReplace {
				if len(truncates) != 1 || truncates[0] != `TRUNCATE TABLE "DB"."SC"."a"` {
					t.Fatalf("truncates = %v, want only A", truncates)
				}
			} else if len(truncates) != 0 {
				t.Fatalf("truncates = %v, want none for durable writes", truncates)
			}
			if got := fake.ran(`COPY INTO "DB"."SC"."b"`); !keyed && len(got) != 1 {
				t.Fatalf("B loads = %v", got)
			}
			if got := fake.ran(`MERGE INTO "DB"."SC"."b"`); keyed && len(got) != 1 {
				t.Fatalf("B merges = %v", got)
			}
		})
	}
}

func TestIsolationStageUploadFailureIsSessionScoped(t *testing.T) {
	fake := &fakeSnowflake{fail: failOn("PUT ", errAuthExpired)}
	s := newTestSink(t, fake, true, filament.IngestionFullReplace)
	err := apply(t, s, "a")
	var scoped *filament.ResourceError
	if err == nil || errors.As(err, &scoped) {
		t.Fatalf("Apply(a) error = %v, want session error", err)
	}
	fake.fail = nil
	if err := apply(t, s, "b"); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("Apply(b) after session failure = %v, want ErrState", err)
	}
	if err := s.Commit(t.Context()); err == nil {
		t.Fatal("Commit succeeded after a session failure")
	}
}

func TestAbortResourceReportsCleanupFailure(t *testing.T) {
	for _, prefix := range []string{"REMOVE ", "TRUNCATE TABLE"} {
		t.Run(prefix, func(t *testing.T) {
			fake := &fakeSnowflake{}
			s := newTestSink(t, fake, true, filament.IngestionFullReplace)
			cleanupErr := errors.New("cleanup failed")
			fake.fail = failOn(prefix, cleanupErr)
			if err := s.AbortResource(t.Context(), "a"); !errors.Is(err, cleanupErr) {
				t.Fatalf("AbortResource = %v, want cleanup error", err)
			}
		})
	}
}

func TestStrictApplyFailureIsSessionScoped(t *testing.T) {
	fake := &fakeSnowflake{fail: failOn(`COPY INTO "DB"."SC"."a"`, errNoPrivilege)}
	s := newTestSink(t, fake, false, filament.IngestionFullReplace)
	if s.IsolatesResources() {
		t.Fatal("IsolatesResources = true without isolation")
	}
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
	if got := fake.ran("TRUNCATE TABLE"); len(got) != 2 {
		t.Fatalf("strict Abort truncates = %v, want both replacement tables", got)
	}
}

func TestTableScopedWriteClassification(t *testing.T) {
	data := &gosnowflake.SnowflakeError{Number: 100038, SQLState: "22018", Message: "Numeric value 'x' is not recognized"}
	noWarehouse := &gosnowflake.SnowflakeError{Number: 606, SQLState: "57P03", Message: "No active warehouse selected"}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"privilege on destination", onDestination(errNoPrivilege), true},
		{"missing object on destination", onDestination(&gosnowflake.SnowflakeError{Number: 2003, SQLState: "42S02"}), true},
		{"data error on destination", onDestination(data), true},
		{"data error on load table", onLoad(data), true},
		{"privilege on load table", onLoad(errNoPrivilege), false},
		{"warehouse on destination", onDestination(noWarehouse), false},
		{"auth on destination", onDestination(errAuthExpired), false},
		{"unmarked privilege error", errNoPrivilege, false},
		{"plain error", onDestination(errors.New("COPY INTO loaded 1 of 2 rows")), false},
	}
	for _, tt := range tests {
		if got := tableScopedWrite(tt.err); got != tt.want {
			t.Errorf("%s: tableScopedWrite = %v, want %v", tt.name, got, tt.want)
		}
	}
}
