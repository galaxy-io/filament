package motherduck

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/sinkstate"
	"github.com/galaxy-io/filament/rowmodel"
)

var isolationSchema = filament.RecordSchema{
	Fields: []filament.SchemaField{
		{Name: "id", Logical: filament.LogicalInt64},
		{Name: "name", Logical: filament.LogicalString, Nullable: true},
	},
	PrimaryKey: []string{"id"},
}

// isolationBatch builds rows start..start+count-1. A mistyped batch carries
// name as an integer, which the VARCHAR column rejects on the appender.
func isolationBatch(t *testing.T, resource string, start int64, count int, mistyped bool) *arrowbatch.Batch {
	t.Helper()
	schema := isolationSchema
	if mistyped {
		schema = filament.RecordSchema{Fields: []filament.SchemaField{
			{Name: "id", Logical: filament.LogicalInt64},
			{Name: "name", Logical: filament.LogicalInt64},
		}}
	}
	collector := &integrationCollector{}
	builder := arrowbatch.NewBuilder(arrowbatch.Schema(schema), nil, arrowbatch.Options{MaxRows: count + 1}, collector)
	for id := start; id < start+int64(count); id++ {
		builder.Int64(id)
		if mistyped {
			builder.Int64(id)
		} else {
			builder.String(fmt.Sprintf("name-%d", id))
		}
		if err := builder.EndRow(rowmodel.Meta{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := builder.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := builder.Close(); err != nil {
		t.Fatal(err)
	}
	batch := collector.batches[0]
	batch.Resource = resource
	t.Cleanup(batch.Release)
	return batch
}

func isolationPolicies() map[string]filament.WritePolicy {
	policies := map[string]filament.WritePolicy{}
	for resource, mode := range map[string]filament.WriteMode{
		"good": filament.WriteReplace, "bad": filament.WriteReplace,
		"rejected": filament.WriteAppend, "merged": filament.WriteUpsert,
	} {
		policy := writePolicy(mode, nil)
		policy.Resource = resource
		if mode == filament.WriteUpsert {
			policy.Keys = []string{"id"}
		}
		policies[resource] = policy
	}
	return policies
}

// openIsolationSink opens a session over one pooled connection, so every
// resource shares a connection, and ensures each resource's table. "bad"
// already holds two rows, and "rejected" requires a column the source lacks.
func openIsolationSink(t *testing.T, ctx context.Context, path string, isolate bool) *Sink {
	t.Helper()
	queryLocal(t, path, `CREATE TABLE "main"."bad" ("id" BIGINT NOT NULL, "name" VARCHAR)`)
	queryLocal(t, path, `INSERT INTO "main"."bad" VALUES (1, 'old'), (2, 'old')`)
	queryLocal(t, path, `CREATE TABLE "main"."rejected" ("id" BIGINT NOT NULL, "name" VARCHAR, "required" VARCHAR NOT NULL)`)
	sink := newLocal(path)
	err := sink.Open(ctx, filament.RunSpec{
		Run:           "isolation-run",
		Sink:          filament.Ref{Config: map[string]any{"schema": "main"}},
		Options:       filament.RunOptions{SnapshotParallelism: 1, IsolateResourceFailures: isolate},
		WritePolicies: isolationPolicies(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close(context.Background()) })
	if err := sink.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	for _, resource := range []string{"good", "bad", "rejected", "merged"} {
		if err := sink.EnsureSchema(ctx, resource, isolationSchema); err != nil {
			t.Fatal(err)
		}
	}
	return sink
}

func applyResource(ctx context.Context, sink *Sink, batch *arrowbatch.Batch) error {
	_, err := sink.Apply(ctx, batch, filament.ApplyOptions{Policy: sink.policyFor(batch.Resource)})
	return err
}

func wantResourceError(t *testing.T, err error, resource string) {
	t.Helper()
	var scoped *filament.ResourceError
	if !errors.As(err, &scoped) || scoped.Resource != resource {
		t.Fatalf("error = %v, want a ResourceError for %q", err, resource)
	}
}

func count(t *testing.T, path, table string) int64 {
	t.Helper()
	return queryLocal(t, path, `SELECT count(*) FROM "main".`+quoteIdent(table))[0][0].(int64)
}

func stageCount(t *testing.T, path string) int64 {
	t.Helper()
	return queryLocal(t, path, `SELECT count(*) FROM information_schema.tables WHERE table_name LIKE '%__stage_%'`)[0][0].(int64)
}

func TestLocalIsolatedFailuresCommitOnlyHealthyResourcesIntegration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "isolation.duckdb")
	sink := openIsolationSink(t, ctx, path, true)
	if !sink.IsolatesResources() {
		t.Fatal("isolating session does not report isolation")
	}

	// bad stages one batch, then rejects a mistyped one mid-resource.
	if err := applyResource(ctx, sink, isolationBatch(t, "bad", 10, 3, false)); err != nil {
		t.Fatal(err)
	}
	wantResourceError(t, applyResource(ctx, sink, isolationBatch(t, "bad", 20, 3, true)), "bad")
	// Cross DuckDB's automatic flush threshold during AppendRow.
	wantResourceError(t, applyResource(ctx, sink, isolationBatch(t, "rejected", 1, 204_801, false)), "rejected")
	// The shared connection keeps serving every other resource.
	for _, resource := range []string{"good", "merged"} {
		if err := applyResource(ctx, sink, isolationBatch(t, resource, 1, 3, false)); err != nil {
			t.Fatalf("apply %s after another resource failed: %v", resource, err)
		}
	}
	// A failed resource stays blocked even when its next batch is valid.
	err := applyResource(ctx, sink, isolationBatch(t, "bad", 30, 3, false))
	wantResourceError(t, err, "bad")
	if !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("second apply bad = %v, want the retained failure", err)
	}

	for _, resource := range []string{"bad", "rejected"} {
		if err := sink.AbortResource(ctx, resource); err != nil {
			t.Fatalf("AbortResource(%s): %v", resource, err)
		}
	}
	if err := sink.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := count(t, path, "good"); got != 3 {
		t.Fatalf("good = %d rows, want 3", got)
	}
	if got := count(t, path, "merged"); got != 3 {
		t.Fatalf("merged = %d rows, want 3", got)
	}
	rows := queryLocal(t, path, `SELECT id, name FROM "main"."bad" ORDER BY id`)
	if fmt.Sprint(rows) != fmt.Sprint([][]any{{int64(1), "old"}, {int64(2), "old"}}) {
		t.Fatalf("bad = %v, want its earlier rows untouched", rows)
	}
	if got := count(t, path, "rejected"); got != 0 {
		t.Fatalf("rejected = %d rows, want 0", got)
	}
	if got := stageCount(t, path); got != 0 {
		t.Fatalf("%d stage tables left behind", got)
	}
}

func TestLocalStrictFailureIsUnchangedIntegration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "strict.duckdb")
	sink := openIsolationSink(t, ctx, path, false)
	if sink.IsolatesResources() {
		t.Fatal("strict session reports isolation")
	}
	err := applyResource(ctx, sink, isolationBatch(t, "bad", 20, 3, true))
	var scoped *filament.ResourceError
	if err == nil || errors.As(err, &scoped) {
		t.Fatalf("apply bad = %v, want a plain failure", err)
	}
	if err := sink.AbortResource(ctx, "bad"); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("AbortResource = %v, want ErrState", err)
	}
	if err := sink.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	if got := count(t, path, "bad"); got != 2 {
		t.Fatalf("bad = %d rows, want 2", got)
	}
}

func TestLocalIsolatedSessionFailurePoisonsSessionIntegration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "session.duckdb")
	sink := openIsolationSink(t, ctx, path, true)
	lost := errors.New("connection lost")
	if err := sink.settleApply("bad", lost); err != lost {
		t.Fatalf("settleApply = %v, want the session failure unchanged", err)
	}
	if err := applyResource(ctx, sink, isolationBatch(t, "good", 1, 3, false)); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("apply good = %v, want the poisoned session", err)
	}
	if err := sink.Commit(ctx); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("commit = %v, want the poisoned session", err)
	}
}

func TestLocalAbortResourceRejectsUnknownResourceIntegration(t *testing.T) {
	ctx := context.Background()
	sink := openIsolationSink(t, ctx, filepath.Join(t.TempDir(), "unknown.duckdb"), true)
	if err := sink.AbortResource(ctx, "renamed"); err == nil {
		t.Fatal("AbortResource accepted a resource the session never saw")
	}
}

func TestTableScopedWrite(t *testing.T) {
	tests := []struct {
		msg  string
		want bool
	}{
		{"database/sql/driver: could not append row: cast error: cannot cast int64 to string: index: 2", true},
		{"database/sql/driver: could not append row: Failed to append: NOT NULL constraint failed: t.required", true},
		{"database/sql/driver: could not append row: Constraint Error: CHECK constraint failed", true},
		{"database/sql/driver: could not append row: Failed to append: IO Error: disk full", false},
		{"database/sql/driver: could not append row: invalid column count: expected 2, got 3", false},
		{"database/sql/driver: could not flush appender: Failed to append: NOT NULL constraint failed: t.required: appended and not yet flushed data has been invalidated due to error", true},
		{`database/sql/driver: could not flush appender: Failed to append: Duplicate key "id: 1" violates primary key constraint.: appended and not yet flushed data has been invalidated due to error`, true},
		{"database/sql/driver: could not flush appender: Failed to append: CHECK constraint failed on table t with expression CHECK((id < 0)): appended and not yet flushed data has been invalidated due to error", true},
		{"database/sql/driver: could not flush appender: Failed to append: IO Error: could not write file: appended and not yet flushed data has been invalidated due to error", false},
		{"database/sql/driver: could not flush appender: Constraint Error: NOT NULL constraint failed: t.required", true},
		{"database/sql/driver: could not flush appender: Conversion Error: Could not convert string 'x' to INT64", true},
		{"database/sql/driver: could not flush appender: IO Error: disk full", false},
		{"database/sql/driver: could not flush appender: TransactionContext Error: Conflict on update", false},
		{"database/sql/driver: could not flush appender: Permission Error: read-only", false},
		{`database/sql/driver: could not create appender: Table ".main.t" could not be found`, true},
		{"database/sql/driver: could not create appender: Catalog Error: Schema with name s does not exist!", false},
		{"connection lost", false},
	}
	for _, tt := range tests {
		err := fmt.Errorf("motherduck sink: append t seq 0: %w", errors.New(tt.msg))
		if got := tableScopedWrite(err); got != tt.want {
			t.Errorf("tableScopedWrite(%q) = %v, want %v", tt.msg, got, tt.want)
		}
	}
	if !tableScopedWrite(fmt.Errorf("row 0: %w", &missingColumnError{column: "x"})) {
		t.Error("a missing destination column is not table-scoped")
	}
	if tableScopedWrite(context.Canceled) {
		t.Error("cancellation is table-scoped")
	}
}

func TestLocalAbortNeverAppliedResourceSkipsCommitIntegration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "never.duckdb")
	sink := openIsolationSink(t, ctx, path, true)
	if err := applyResource(ctx, sink, isolationBatch(t, "good", 1, 3, false)); err != nil {
		t.Fatal(err)
	}
	// bad (replace) and merged (upsert) have empty stages; rejected never wrote.
	for _, resource := range []string{"bad", "merged", "rejected"} {
		if err := sink.AbortResource(ctx, resource); err != nil {
			t.Fatalf("AbortResource(%s): %v", resource, err)
		}
	}
	if err := sink.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := count(t, path, "good"); got != 3 {
		t.Fatalf("good = %d rows, want 3", got)
	}
	if got := count(t, path, "bad"); got != 2 {
		t.Fatalf("bad = %d rows, want its 2 earlier rows, not an empty replacement", got)
	}
	if got := stageCount(t, path); got != 0 {
		t.Fatalf("%d stage tables left behind", got)
	}
}

func TestAbortedAppendRejectsFurtherWrites(t *testing.T) {
	ctx := t.Context()
	s := openIsolationSink(t, ctx, filepath.Join(t.TempDir(), "abort.duckdb"), true)
	if err := s.AbortResource(ctx, "rejected"); err != nil {
		t.Fatal(err)
	}
	if err := applyResource(ctx, s, isolationBatch(t, "rejected", 1, 1, false)); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("Apply after abort: %v", err)
	}
	if err := applyResource(ctx, s, isolationBatch(t, "good", 1, 1, false)); err != nil {
		t.Fatal(err)
	}
}

func TestRejectedReplacementKeepsHealthyWrites(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "policy.duckdb")
	s := openIsolationSink(t, ctx, path, true)
	rows := isolationBatch(t, "bad", 1, 1, false).Rows()
	rows.Retain()
	bad := arrowbatch.NewBatch(rows, arrowbatch.NewOperations([]rowmodel.Operation{rowmodel.OpDelete}))
	bad.Resource = "bad"
	t.Cleanup(bad.Release)
	wantResourceError(t, applyResource(ctx, s, bad), "bad")
	if err := applyResource(ctx, s, isolationBatch(t, "good", 1, 1, false)); err != nil {
		t.Fatal(err)
	}
	if err := s.AbortResource(ctx, "bad"); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if count(t, path, "good") != 1 || count(t, path, "bad") != 2 {
		t.Fatal("expected new good row and both original bad rows")
	}
}
