//go:build integration

package isolation_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	mysqlsink "github.com/galaxy-io/filament/connectors/mysql/sink"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

const (
	mysqlReader = "iso_e2e_reader"
	mysqlDest   = "iso_e2e_dst"
)

// seedMySQL creates three 500-row tables and the view iso_e2e_d, whose j
// column raises ER_INVALID_JSON_TEXT_IN_PARAM after its first 100 rows. The
// destination table for iso_e2e_b accepts its first 100 rows and then fails a
// CHECK, so that resource has durable rows before it fails.
func seedMySQL(t *testing.T, ctx context.Context, db *testcontainers.MySQL) {
	t.Helper()
	stmts := []string{
		"DROP DATABASE IF EXISTS " + mysqlDest,
		"CREATE DATABASE " + mysqlDest,
		"CREATE TABLE " + mysqlDest + ".iso_e2e_b (id bigint NOT NULL, v varchar(16) NOT NULL, PRIMARY KEY (id), CHECK (v <> 'b' OR id <= 100))",
		"DROP VIEW IF EXISTS iso_e2e_d",
		"DROP TABLE IF EXISTS iso_e2e_a, iso_e2e_b, iso_e2e_c, iso_e2e_d_base",
		"CREATE TABLE iso_e2e_a (id bigint PRIMARY KEY, v varchar(16) NOT NULL)",
		"CREATE TABLE iso_e2e_b (id bigint PRIMARY KEY, v varchar(16) NOT NULL)",
		"CREATE TABLE iso_e2e_c (id bigint PRIMARY KEY, v varchar(16) NOT NULL)",
		"CREATE TABLE iso_e2e_d_base (id bigint PRIMARY KEY, v varchar(16) NOT NULL)",
		"INSERT INTO iso_e2e_a WITH RECURSIVE g(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM g WHERE n < 500) SELECT n, 'a' FROM g",
		"INSERT INTO iso_e2e_b SELECT id, 'b' FROM iso_e2e_a",
		"INSERT INTO iso_e2e_c SELECT id, 'c' FROM iso_e2e_a",
		"INSERT INTO iso_e2e_d_base SELECT id, IF(id <= 100, '{}', 'not json') FROM iso_e2e_a",
		"CREATE VIEW iso_e2e_d AS SELECT id, v, IF(id <= 100, NULL, JSON_EXTRACT(v, '$')) AS j FROM iso_e2e_d_base",
		fmt.Sprintf("DROP USER IF EXISTS '%s'@'%%'", mysqlReader),
		fmt.Sprintf("CREATE USER '%s'@'%%' IDENTIFIED BY 'iso'", mysqlReader),
		fmt.Sprintf("GRANT SELECT ON %s.* TO '%s'@'%%'", db.Database, mysqlReader),
	}
	for _, stmt := range stmts {
		x := db.DB
		if strings.Contains(stmt, "USER") || strings.HasPrefix(stmt, "GRANT") {
			x = db.RootDB
		}
		if _, err := x.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
}

func mysqlCount(t *testing.T, ctx context.Context, db *testcontainers.MySQL, table string) int {
	t.Helper()
	var n int
	if err := db.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+mysqlDest+"."+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func runMySQL(t *testing.T, ctx context.Context, db *testcontainers.MySQL, isolate bool, parallelism int) events.Fact {
	t.Helper()
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("mysql", func() filament.Source { return mysqlsource.New() })
	sinks.Register("mysql", func() filament.Sink { return mysqlsink.New() })
	readerDSN := strings.Replace(db.DSN, db.Username+":"+db.Password+"@", mysqlReader+":iso@", 1)
	spec := filament.RunSpec{
		Tenant: "t1", Run: filament.RunID(fmt.Sprintf("mysql-iso-%v-%d", isolate, parallelism)),
		Source:         filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": readerDSN, "shard_pages": 1, "page_size": 50}},
		Sink:           filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": db.DSN, "database": mysqlDest}},
		Resources:      []string{"iso_e2e_a", "iso_e2e_b", "iso_e2e_c", "iso_e2e_d"},
		IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionFullReplace},
		Options:        filament.RunOptions{IsolateResourceFailures: isolate, SnapshotParallelism: parallelism, BatchMaxRows: 50},
	}
	if !isolate {
		// Exercise exactly one failure so source planning cannot race a sink write.
		spec.Resources = []string{"iso_e2e_a", "iso_e2e_b"}
	}
	return testutil.RunToTerminal(t, ctx, sources, sinks, spec)
}

func TestMySQLRunIsolatesSourceAndSinkFailures(t *testing.T) {
	ctx := context.Background()
	db := testcontainers.SharedMySQL(t)
	for _, parallelism := range []int{1, 4} {
		t.Run(fmt.Sprintf("parallelism=%d", parallelism), func(t *testing.T) {
			seedMySQL(t, ctx, db)
			f := runMySQL(t, ctx, db, true, parallelism)
			done, ok := f.Data.(events.RunCompletedEvent)
			if !ok {
				t.Fatalf("terminal = %#v, want run.completed", f.Data)
			}
			if !slices.Equal(done.FailedResources, []string{"iso_e2e_b", "iso_e2e_d"}) {
				t.Fatalf("failed resources = %v, want iso_e2e_b and iso_e2e_d", done.FailedResources)
			}
			// iso_e2e_b had 100 rows land before it failed. AbortResource
			// truncates the replacement, so they must not count.
			if done.Records != 1000 {
				t.Fatalf("records = %d, want 1000", done.Records)
			}
			if a, c := mysqlCount(t, ctx, db, "iso_e2e_a"), mysqlCount(t, ctx, db, "iso_e2e_c"); a != 500 || c != 500 {
				t.Fatalf("destination a=%d c=%d, want 500 each", a, c)
			}
			// Neither failed replacement may retain partial rows.
			if b, d := mysqlCount(t, ctx, db, "iso_e2e_b"), mysqlCount(t, ctx, db, "iso_e2e_d"); b != 0 || d != 0 {
				t.Fatalf("destination b=%d d=%d, want 0 each", b, d)
			}
		})
	}
}

func TestMySQLRunStrictStillFails(t *testing.T) {
	ctx := context.Background()
	db := testcontainers.SharedMySQL(t)
	seedMySQL(t, ctx, db)
	f := runMySQL(t, ctx, db, false, 1)
	if failed, ok := f.Data.(events.RunFailedEvent); !ok || failed.ErrorType != "sink_write" || !strings.Contains(failed.Error, "iso_e2e_b") {
		t.Fatalf("terminal = %#v, want sink_write failure containing iso_e2e_b", f.Data)
	}
}

func TestMySQLIsolatesPlanningFailures(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("mysql", func() filament.Source { return mysqlsource.New() })
	sinks.Register("mysql", func() filament.Sink { return mysqlsink.New() })
	dsn := strings.Replace(db.DSN, db.Username+":"+db.Password+"@", mysqlReader+":iso@", 1)
	checkPlanning(t, sources, sinks, "iso_e2e_d_base", filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": dsn}}, filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": db.DSN, "database": mysqlDest}}, func(t *testing.T) {
		seedMySQL(t, t.Context(), db)
		if _, err := db.DB.ExecContext(t.Context(), "CREATE TABLE IF NOT EXISTS iso_e2e_keyless (id bigint NOT NULL)"); err != nil {
			t.Fatal(err)
		}
		// Let planning see d's primary key, but deny the range query.
		for _, stmt := range []string{
			"REVOKE SELECT ON " + db.Database + ".* FROM '" + mysqlReader + "'@'%'",
			"GRANT SELECT ON " + db.Database + ".iso_e2e_a TO '" + mysqlReader + "'@'%'",
			"GRANT SELECT ON " + db.Database + ".iso_e2e_keyless TO '" + mysqlReader + "'@'%'",
			"GRANT SELECT ON " + db.Database + ".iso_e2e_c TO '" + mysqlReader + "'@'%'",
			"GRANT INSERT ON " + db.Database + ".iso_e2e_d_base TO '" + mysqlReader + "'@'%'",
		} {
			if _, err := db.RootDB.ExecContext(t.Context(), stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
	})
}
