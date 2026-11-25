//go:build integration

package snapshot_test

import (
	"context"
	"slices"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

func TestPostgresIncrementalExpressionCursorWithStart(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)
	if _, err := pg.Pool().Exec(ctx, `
		CREATE TABLE expr_cursor_users (
			id bigint PRIMARY KEY,
			name text NOT NULL,
			created_at timestamptz NOT NULL,
			updated_at timestamptz
		);
		INSERT INTO expr_cursor_users (id, name, created_at)
		SELECT g, 'user-' || g, timestamptz '2026-08-01 00:00:00+00' + g * interval '1 hour'
		FROM generate_series(1, 10) g;
	`); err != nil {
		t.Fatal(err)
	}
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "page_size": 2})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(ctx) }()

	const table = "expr_cursor_users"
	cursors := map[string]filament.ResourceCursorConfig{
		table: {Expression: "COALESCE(updated_at, created_at)", Start: "2026-08-01 05:00:00+00"},
	}
	run := func(prev filament.Checkpoint) (filament.Checkpoint, []string) {
		t.Helper()
		plan, err := src.PlanIncremental(ctx, []string{table}, map[string]filament.Checkpoint{table: prev}, cursors)
		if err != nil {
			t.Fatal(err)
		}
		sink := &testutil.CollectSink{}
		defer sink.Release()
		if err := src.ExtractFrom(ctx, sink, filament.ExtractOpts{Resources: []string{table}}, plan); err != nil {
			t.Fatal(err)
		}
		next := plan[table]
		var ids []string
		for _, record := range testutil.DataRecords(sink.Records) {
			ids = append(ids, record.ID)
			next = checkpoint.MergeShardDelta(next, checkpoint.NewShardDelta(table, 0, record.Key))
		}
		return next, ids
	}

	// The start value skips the backfill and reads the rows after it.
	cp, ids := run(nil)
	if want := []string{"6", "7", "8", "9", "10"}; !slices.Equal(ids, want) {
		t.Fatalf("first run ids = %v, want %v", ids, want)
	}
	if _, err := pg.Pool().Exec(ctx, `
		UPDATE expr_cursor_users SET updated_at = '2026-08-02 00:00:00+00' WHERE id = 2;
		INSERT INTO expr_cursor_users (id, name, created_at) VALUES (11, 'new', '2026-08-02 00:00:01+00');
	`); err != nil {
		t.Fatal(err)
	}
	// The default lookback re-reads row 10, the last row the first run read.
	cp, ids = run(cp)
	if want := []string{"10", "2", "11"}; !slices.Equal(ids, want) {
		t.Fatalf("second run ids = %v, want %v", ids, want)
	}

	// A changed start value restarts the resource from it.
	cursors[table] = filament.ResourceCursorConfig{Expression: "COALESCE(updated_at, created_at)", Start: "2026-08-01 09:00:00+00"}
	_, ids = run(cp)
	if want := []string{"10", "2", "11"}; !slices.Equal(ids, want) {
		t.Fatalf("restarted ids = %v, want %v", ids, want)
	}

	for _, expr := range []string{
		"name", "MAX(id)", "ROW_NUMBER() OVER (ORDER BY id)",
		"statement_timestamp()", "GREATEST(updated_at, clock_timestamp())", "pg_catalog.clock_timestamp()",
	} {
		cursors[table] = filament.ResourceCursorConfig{Expression: expr, Start: "1"}
		if _, err := src.PlanIncremental(ctx, []string{table}, nil, cursors); err == nil {
			t.Fatalf("expression %q should be rejected", expr)
		}
	}
	// now() gives each run its own time, so a row's cursor would move.
	cursors[table] = filament.ResourceCursorConfig{Expression: "GREATEST(COALESCE(updated_at, created_at), now())"}
	if _, err := src.PlanIncremental(ctx, []string{table}, nil, cursors); err == nil {
		t.Fatal("an expression that reads the clock should be rejected")
	}
	cursors[table] = filament.ResourceCursorConfig{Expression: "COALESCE(updated_at, created_at)", Start: "now"}
	if _, err := src.PlanIncremental(ctx, []string{table}, nil, cursors); err == nil {
		t.Fatal("a relative start value should be rejected")
	}
	cursors[table] = filament.ResourceCursorConfig{Expression: "id) FROM expr_cursor_users; SELECT (1"}
	if _, err := src.PlanIncremental(ctx, []string{table}, nil, cursors); err == nil {
		t.Fatal("an expression that escapes its parentheses should be rejected")
	}
}

func TestPostgresIncrementalIntegerCursor(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)
	if _, err := pg.Pool().Exec(ctx, `
		CREATE TABLE int_cursor_events (id bigserial PRIMARY KEY, name text NOT NULL);
		INSERT INTO int_cursor_events (name) SELECT 'event-' || g FROM generate_series(1, 100) g;
	`); err != nil {
		t.Fatal(err)
	}
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "page_size": 25})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(ctx) }()

	const table = "int_cursor_events"
	columns, err := src.CursorColumns(ctx, table)
	if err != nil {
		t.Fatal(err)
	}
	if !columns[0].Eligible || !columns[0].Recommended || columns[0].SupportsLookback {
		t.Fatalf("id cursor column = %+v", columns[0])
	}
	// No cursor is configured: the table's only eligible column is used, and
	// an integer cursor takes no default lookback.
	plan, err := src.PlanIncremental(ctx, []string{table}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	promoted, ok := checkpoint.PromoteIncrementalBackfill(plan[table])
	if !ok {
		t.Fatal("backfill did not promote")
	}
	if _, err := pg.Pool().Exec(ctx, `INSERT INTO int_cursor_events (name) VALUES ('late')`); err != nil {
		t.Fatal(err)
	}
	next, err := src.PlanIncremental(ctx, []string{table}, map[string]filament.Checkpoint{table: promoted}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sink := &testutil.CollectSink{}
	defer sink.Release()
	if err := src.ExtractFrom(ctx, sink, filament.ExtractOpts{Resources: []string{table}}, next); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, record := range testutil.DataRecords(sink.Records) {
		ids = append(ids, record.ID)
	}
	if want := []string{"101"}; !slices.Equal(ids, want) {
		t.Fatalf("incremental ids = %v, want %v", ids, want)
	}
	if _, err := src.PlanIncremental(ctx, []string{table}, nil, map[string]filament.ResourceCursorConfig{
		table: {Field: "id", LookbackSeconds: 60},
	}); err == nil {
		t.Fatal("a lookback on an integer cursor should be rejected")
	}
}
