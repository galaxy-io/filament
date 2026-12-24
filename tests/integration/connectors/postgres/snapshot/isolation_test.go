//go:build integration

package snapshot_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

func permissionDenied(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

// restrictedSource seeds iso_a, iso_b and iso_c, grants a fresh role SELECT
// on iso_a and iso_c only, and returns a source connected as that role.
func restrictedSource(t *testing.T, ctx context.Context, pg *testcontainers.PG, role string) filament.Source {
	t.Helper()
	ddl := fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS iso_a (id bigint PRIMARY KEY, v text);
		CREATE TABLE IF NOT EXISTS iso_b (id bigint PRIMARY KEY, v text);
		CREATE TABLE IF NOT EXISTS iso_c (id bigint PRIMARY KEY, v text);
		TRUNCATE iso_a, iso_b, iso_c;
		INSERT INTO iso_a SELECT g, 'a' FROM generate_series(1, 500) g;
		INSERT INTO iso_b SELECT g, 'b' FROM generate_series(1, 500) g;
		INSERT INTO iso_c SELECT g, 'c' FROM generate_series(1, 500) g;
		DO $$ BEGIN
			IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%[1]s') THEN
				CREATE ROLE %[1]s LOGIN PASSWORD 'iso';
			END IF;
		END $$;
		GRANT USAGE ON SCHEMA public TO %[1]s;
		GRANT SELECT ON iso_a, iso_c TO %[1]s;`, role)
	if _, err := pg.Pool().Exec(ctx, ddl); err != nil {
		t.Fatalf("seed: %v", err)
	}
	dsn, err := url.Parse(pg.DSN())
	if err != nil {
		t.Fatal(err)
	}
	dsn.User = url.UserPassword(role, "iso")
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": dsn.String(), "shard_pages": 1})); err != nil {
		t.Fatalf("configure: %v", err)
	}
	t.Cleanup(func() { _ = src.Teardown(ctx) })
	return src
}

var isoTables = []string{"iso_a", "iso_b", "iso_c"}

// TestSnapshotIsolatesPermissionDenied reads three tables with no SELECT on the
// middle one. Sequentially all three share one snapshot transaction, which the
// denied query would abort without a savepoint; in parallel each shard has its
// own transaction and the failure must not cancel its siblings.
func TestSnapshotIsolatesPermissionDenied(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)
	for _, parallelism := range []int{1, 4} {
		t.Run(fmt.Sprintf("parallelism=%d", parallelism), func(t *testing.T) {
			src := restrictedSource(t, ctx, pg, fmt.Sprintf("iso_reader_%d", parallelism))
			sink := &testutil.IsolationSink{}
			if err := src.Extract(ctx, sink, filament.ExtractOpts{Resources: isoTables, Parallelism: parallelism}); err != nil {
				t.Fatalf("Extract = %v, want nil with iso_b isolated", err)
			}
			sink.Finish(t)
			if sink.Rows["iso_a"] != 500 || sink.Rows["iso_c"] != 500 {
				t.Fatalf("rows a=%d c=%d, want 500 each", sink.Rows["iso_a"], sink.Rows["iso_c"])
			}
			if sink.Rows["iso_b"] != 0 {
				t.Fatalf("iso_b rows = %d, want 0", sink.Rows["iso_b"])
			}
			t.Logf("iso_b failure: %v", sink.Failed["iso_b"])
			if err := sink.Failed["iso_b"]; !permissionDenied(err) || len(sink.Failed) != 1 {
				t.Fatalf("failed = %v, want only iso_b", sink.Failed)
			}
		})
	}
}

// TestSnapshotStrictStillFails keeps the stop-on-error contract for a sink that
// does not take resource failures.
func TestSnapshotStrictStillFails(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)
	src := restrictedSource(t, ctx, pg, "iso_reader_strict")
	sink := &testutil.CollectSink{}
	defer sink.Release()
	err := src.Extract(ctx, sink, filament.ExtractOpts{Resources: isoTables, Parallelism: 1})
	if !permissionDenied(err) {
		t.Fatalf("Extract = %v, want the permission error itself", err)
	}
}

// TestResumableExtractIsolatesPermissionDenied covers ExtractFrom's job runner
// with keyset plans.
func TestResumableExtractIsolatesPermissionDenied(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)
	src := restrictedSource(t, ctx, pg, "iso_reader_resume")
	resumable := src.(filament.Resumable)
	planner := src.(filament.ResumePlanner)
	plan, err := planner.PlanResume(ctx, []string{"iso_a", "iso_c"}, nil)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	// iso_b's plan is built by the owner; the restricted role cannot read it.
	plan["iso_b"] = checkpoint.KeysetCheckpoint{Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}}}.ToCheckpoint("iso_b")
	for _, parallelism := range []int{1, 4} {
		sink := &testutil.IsolationSink{}
		if err := resumable.ExtractFrom(ctx, sink, filament.ExtractOpts{Resources: isoTables, Parallelism: parallelism}, plan); err != nil {
			t.Fatalf("parallelism %d: ExtractFrom = %v", parallelism, err)
		}
		sink.Finish(t)
		if sink.Rows["iso_a"] != 500 || sink.Rows["iso_c"] != 500 || !permissionDenied(sink.Failed["iso_b"]) || len(sink.Failed) != 1 || sink.Rows["iso_b"] != 0 {
			t.Fatalf("parallelism %d: rows a=%d c=%d failed=%v", parallelism, sink.Rows["iso_a"], sink.Rows["iso_c"], sink.Failed)
		}
	}
}

// TestSnapshotIsolatesMidReadFailure fails iso_m only after its first block:
// planning succeeds, rows are already emitted, then a read raises 42501. Read
// sequentially, all tables share one snapshot transaction, so the table after
// it reads only because the failed statement is rolled back to a savepoint.
func TestSnapshotIsolatesMidReadFailure(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)
	const role = "iso_reader_midread"
	ddl := fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS iso_m (id bigint PRIMARY KEY, v text);
		CREATE TABLE IF NOT EXISTS iso_n (id bigint PRIMARY KEY, v text);
		TRUNCATE iso_m, iso_n;
		INSERT INTO iso_m SELECT g, 'm' FROM generate_series(1, 5000) g;
		INSERT INTO iso_n SELECT g, 'n' FROM generate_series(1, 500) g;
		CREATE OR REPLACE FUNCTION iso_deny() RETURNS boolean LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'row access denied' USING ERRCODE = '42501'; END $$;
		DROP POLICY IF EXISTS iso_m_policy ON iso_m;
		ALTER TABLE iso_m ENABLE ROW LEVEL SECURITY;
		DO $$ BEGIN
			IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%[1]s') THEN
				CREATE ROLE %[1]s LOGIN PASSWORD 'iso';
			END IF;
		END $$;
		GRANT USAGE ON SCHEMA public TO %[1]s;
		GRANT SELECT ON iso_m, iso_n TO %[1]s;
		CREATE POLICY iso_m_policy ON iso_m FOR SELECT TO %[1]s USING (id < 1000 OR iso_deny());`, role)
	if _, err := pg.Pool().Exec(ctx, ddl); err != nil {
		t.Fatalf("seed: %v", err)
	}
	dsn, err := url.Parse(pg.DSN())
	if err != nil {
		t.Fatal(err)
	}
	dsn.User = url.UserPassword(role, "iso")
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": dsn.String(), "page_size": 100})); err != nil {
		t.Fatalf("configure: %v", err)
	}
	defer func() { _ = src.Teardown(ctx) }()

	sink := &testutil.IsolationSink{}
	if err := src.Extract(ctx, sink, filament.ExtractOpts{Resources: []string{"iso_m", "iso_n"}, Parallelism: 1}); err != nil {
		t.Fatalf("Extract = %v, want nil with iso_m isolated", err)
	}
	sink.Finish(t)
	t.Logf("iso_m failure after %d rows: %v", sink.Rows["iso_m"], sink.Failed["iso_m"])
	if !permissionDenied(sink.Failed["iso_m"]) || len(sink.Failed) != 1 {
		t.Fatal("iso_m did not fail mid-read; the test no longer exercises the read path")
	}
	if sink.Rows["iso_m"] == 0 {
		t.Fatal("iso_m emitted no rows before failing; the test no longer exercises a mid-read failure")
	}
	if got := sink.Rows["iso_n"]; got != 500 {
		t.Fatalf("iso_n rows = %d, want 500: the failed statement poisoned the shared snapshot", got)
	}
}
