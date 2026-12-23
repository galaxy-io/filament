package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/column"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	chproto "github.com/ClickHouse/clickhouse-go/v2/lib/proto"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/sinkstate"
	"github.com/galaxy-io/filament/rowmodel"
)

// fakeConn records statements and fails inserts whose SQL names failOn.
type fakeConn struct {
	mu      sync.Mutex
	execs   []string
	inserts map[string]int
	failOn  string
	failErr error
}

func (c *fakeConn) Exec(_ context.Context, query string, _ ...any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.execs = append(c.execs, query)
	return nil
}

func (c *fakeConn) Query(context.Context, string, ...any) (chdriver.Rows, error) {
	return nil, errors.New("unexpected query")
}

func (c *fakeConn) QueryRow(context.Context, string, ...any) chdriver.Row { return existsRow{} }

func (c *fakeConn) PrepareBatch(_ context.Context, query string, _ ...chdriver.PrepareBatchOption) (chdriver.Batch, error) {
	return &fakeBatch{conn: c, query: query}, nil
}

func (c *fakeConn) Ping(context.Context) error { return nil }
func (c *fakeConn) Close() error               { return nil }

func (c *fakeConn) statements() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.execs, "\n")
}

// existsRow answers EXISTS TABLE with "absent", so a promotion is a RENAME.
type existsRow struct{ chdriver.Row }

func (existsRow) Scan(dest ...any) error { *dest[0].(*uint8) = 0; return nil }

type fakeBatch struct {
	chdriver.Batch
	conn  *fakeConn
	query string
	rows  int
}

func (b *fakeBatch) Columns() []column.Interface { return nil }
func (b *fakeBatch) Append(...any) error         { b.rows++; return nil }
func (b *fakeBatch) Close() error                { return nil }

func (b *fakeBatch) Send() error {
	b.conn.mu.Lock()
	defer b.conn.mu.Unlock()
	if b.conn.failOn != "" && strings.Contains(b.query, b.conn.failOn) {
		return b.conn.failErr
	}
	if b.conn.inserts == nil {
		b.conn.inserts = map[string]int{}
	}
	b.conn.inserts[b.query] += b.rows
	return nil
}

func isolationBatch(t *testing.T, resource string) *arrowbatch.Batch {
	t.Helper()
	return batchWithOp(t, resource, rowmodel.OpInsert)
}

func batchWithOp(t *testing.T, resource string, op rowmodel.Operation) *arrowbatch.Batch {
	t.Helper()
	c := &collect{}
	b := arrowbatch.NewBuilder(arrowbatch.Schema(filament.RecordSchema{
		Fields: []filament.SchemaField{{Name: "id", Logical: filament.LogicalInt64}},
	}), nil, arrowbatch.Options{MaxRows: 4}, c)
	for i := range 3 {
		b.Int64(int64(i))
		if err := b.EndRow(rowmodel.Meta{Op: op}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	c.chunks[0].Resource = resource
	t.Cleanup(c.chunks[0].Release)
	return c.chunks[0]
}

// isolationSink is a replace-mode session over a fake connection with a
// staged table for each resource, opened and begun.
func isolationSink(t *testing.T, conn *fakeConn, isolate bool, resources ...string) *Sink {
	t.Helper()
	s := New()
	s.conn = conn
	s.database = "db"
	s.run = "run-1"
	s.isolate = isolate
	s.policies = map[string]filament.WritePolicy{}
	s.tables = map[string]*table{}
	for _, resource := range resources {
		s.policies[resource] = filament.WritePolicy{Capability: filament.WritePolicyCapability{Mode: filament.WriteReplace}}
		stage := stageTableName(s.run, resource)
		writeTo := qualified(s.database, stage)
		s.tables[resource] = &table{
			name: resource, qualified: qualified(s.database, resource), writeTo: writeTo,
			stage: stage, insertSQL: "INSERT INTO " + writeTo + " (`id`)",
		}
	}
	if isolate {
		s.lifecycle.Open()
	}
	if err := s.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

func applyTo(s *Sink, b *arrowbatch.Batch) error {
	_, err := s.Apply(context.Background(), b, filament.ApplyOptions{
		Policy: filament.WritePolicy{Capability: filament.WritePolicyCapability{Mode: filament.WriteReplace}},
	})
	return err
}

func TestIsolatedApplyFailureAbortsOnlyThatResource(t *testing.T) {
	ctx := context.Background()
	conn := &fakeConn{}
	s := isolationSink(t, conn, true, "a", "b")
	stageB := s.tables["b"].writeTo
	conn.failOn = stageB
	conn.failErr = &ch.Exception{Code: 469, Message: "constraint violated"}

	if err := applyTo(s, isolationBatch(t, "a")); err != nil {
		t.Fatalf("apply a: %v", err)
	}
	err := applyTo(s, isolationBatch(t, "b"))
	var scoped *filament.ResourceError
	if !errors.As(err, &scoped) || scoped.Resource != "b" {
		t.Fatalf("apply b = %v, want a ResourceError for b", err)
	}
	conn.failOn = "" // a retry of b must be refused by the session, not the server
	if err := applyTo(s, isolationBatch(t, "b")); !errors.As(err, &scoped) || !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("second apply b = %v, want the retained resource failure", err)
	}
	if err := applyTo(s, isolationBatch(t, "a")); err != nil {
		t.Fatalf("apply a after b failed: %v", err)
	}
	if err := s.AbortResource(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	statements := conn.statements()
	if !strings.Contains(statements, "DROP TABLE IF EXISTS "+stageB) {
		t.Fatalf("b's stage was not dropped:\n%s", statements)
	}
	if !strings.Contains(statements, "RENAME TABLE "+s.tables["a"].writeTo+" TO "+s.tables["a"].qualified) {
		t.Fatalf("a was not promoted:\n%s", statements)
	}
	if strings.Contains(statements, "TO "+s.tables["b"].qualified) || strings.Contains(statements, "AND "+stageB) {
		t.Fatalf("b was promoted:\n%s", statements)
	}
	if got := conn.inserts[s.tables["a"].insertSQL]; got != 6 {
		t.Fatalf("a rows = %d, want 6", got)
	}
}

func TestIsolatedSessionFailurePoisonsEveryResource(t *testing.T) {
	conn := &fakeConn{}
	s := isolationSink(t, conn, true, "a", "b")
	conn.failOn = s.tables["b"].writeTo
	conn.failErr = &ch.Exception{Code: 241, Message: "memory limit exceeded"}
	err := applyTo(s, isolationBatch(t, "b"))
	var scoped *filament.ResourceError
	if err == nil || errors.As(err, &scoped) {
		t.Fatalf("apply b = %v, want a session failure", err)
	}
	if err := applyTo(s, isolationBatch(t, "a")); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("apply a = %v, want the poisoned session", err)
	}
	if err := s.Commit(context.Background()); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("commit = %v, want the poisoned session", err)
	}
}

func TestStrictApplyFailureIsUnchanged(t *testing.T) {
	conn := &fakeConn{}
	s := isolationSink(t, conn, false, "a", "b")
	conn.failOn = s.tables["b"].writeTo
	conn.failErr = &ch.Exception{Code: 469, Message: "constraint violated"}
	if s.IsolatesResources() {
		t.Fatal("strict session reports isolation")
	}
	err := applyTo(s, isolationBatch(t, "b"))
	var scoped *filament.ResourceError
	if err == nil || errors.As(err, &scoped) {
		t.Fatalf("apply b = %v, want a plain failure", err)
	}
	if err := s.AbortResource(context.Background(), "b"); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("AbortResource = %v, want ErrState", err)
	}
}

func TestAbortResourceRejectsUnknownResource(t *testing.T) {
	s := isolationSink(t, &fakeConn{}, true, "a")
	if err := s.AbortResource(context.Background(), "renamed"); err == nil {
		t.Fatal("AbortResource accepted a resource the session never saw")
	}
}

func TestTableScopedWrite(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{&ch.Exception{Code: 60}, true},  // UNKNOWN_TABLE
		{&ch.Exception{Code: 16}, true},  // NO_SUCH_COLUMN_IN_TABLE
		{&ch.Exception{Code: 53}, true},  // TYPE_MISMATCH
		{&ch.Exception{Code: 469}, true}, // VIOLATED_CONSTRAINT
		{&ch.Exception{Code: 497}, true}, // ACCESS_DENIED
		{&ch.Exception{Code: 81}, false}, // UNKNOWN_DATABASE is shared
		{&ch.Exception{Code: 241}, false},
		{&ch.Exception{Code: 516}, false}, // AUTHENTICATION_FAILED
		{&ch.Exception{Code: 210}, false}, // NETWORK_ERROR
		{&chproto.BlockError{Op: "AppendRow", Err: errors.New("bad value")}, true},
		{&chproto.BlockError{Op: "Decode", Err: errors.New("bad block")}, false},
		{errors.New("connection reset"), false},
		{context.DeadlineExceeded, false},
	}
	for _, tt := range tests {
		wrapped := fmt.Errorf("clickhouse sink: send: %w", tt.err)
		if got := tableScopedWrite(wrapped); got != tt.want {
			t.Errorf("tableScopedWrite(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestAbortResourceSkipsNeverAppliedResource(t *testing.T) {
	ctx := context.Background()
	conn := &fakeConn{}
	s := isolationSink(t, conn, true, "a", "b")
	s.policies["c"] = s.policies["a"] // bound to the run, but no schema was ensured
	if err := applyTo(s, isolationBatch(t, "a")); err != nil {
		t.Fatal(err)
	}
	for _, resource := range []string{"b", "c"} {
		if err := s.AbortResource(ctx, resource); err != nil {
			t.Fatalf("AbortResource(%s): %v", resource, err)
		}
	}
	if err := s.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	statements := conn.statements()
	if !strings.Contains(statements, "RENAME TABLE "+s.tables["a"].writeTo) {
		t.Fatalf("a was not promoted:\n%s", statements)
	}
	if strings.Contains(statements, "TO "+s.tables["b"].qualified) || strings.Contains(statements, "AND "+s.tables["b"].writeTo) {
		t.Fatalf("never-applied b was promoted as an empty replacement:\n%s", statements)
	}
	if !strings.Contains(statements, "DROP TABLE IF EXISTS "+s.tables["b"].writeTo) {
		t.Fatalf("b's empty stage was not dropped:\n%s", statements)
	}
}

func TestAbortBeforeSchemaWithDefaultPolicy(t *testing.T) {
	s := isolationSink(t, &fakeConn{}, true, "")
	delete(s.tables, "")
	if err := s.AbortResource(t.Context(), "dynamic"); err != nil {
		t.Fatal(err)
	}
	if err := applyTo(s, isolationBatch(t, "dynamic")); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("Apply after abort: %v", err)
	}
}

func TestRejectedReplacementIsResourceScoped(t *testing.T) {
	for _, isolate := range []bool{true, false} {
		s := isolationSink(t, &fakeConn{}, isolate, "a", "b")
		bad := batchWithOp(t, "b", rowmodel.OpDelete)
		err := applyTo(s, bad)
		var scoped *filament.ResourceError
		if err == nil || errors.As(err, &scoped) != isolate || isolate && scoped.Resource != "b" {
			t.Fatalf("isolate=%v: rejected batch = %v", isolate, err)
		}
		if !isolate {
			continue
		}
		if err := applyTo(s, isolationBatch(t, "a")); err != nil {
			t.Fatal(err)
		}
		if err := s.AbortResource(t.Context(), "b"); err != nil {
			t.Fatal(err)
		}
		if err := s.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}
