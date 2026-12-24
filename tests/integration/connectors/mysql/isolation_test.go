//go:build integration

package mysql_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

const isoReader = "iso_reader"

// seedIsolation creates iso_a, iso_b and iso_c with 2000 rows each, the view
// iso_m whose j column raises ER_INVALID_JSON_TEXT_IN_PARAM from row 1001 on,
// and iso_n. The reader may SELECT everything except iso_b.
func seedIsolation(t *testing.T, ctx context.Context, db *testcontainers.MySQL) {
	t.Helper()
	stmts := []string{
		"DROP VIEW IF EXISTS iso_m",
		"DROP TABLE IF EXISTS iso_a, iso_b, iso_c, iso_m_base, iso_n",
		"CREATE TABLE iso_a (id bigint PRIMARY KEY, v varchar(16) NOT NULL)",
		"CREATE TABLE iso_b (id bigint PRIMARY KEY, v varchar(16) NOT NULL)",
		"CREATE TABLE iso_c (id bigint PRIMARY KEY, v varchar(16) NOT NULL)",
		"CREATE TABLE iso_m_base (id bigint PRIMARY KEY, v varchar(16) NOT NULL)",
		"CREATE TABLE iso_n (id bigint PRIMARY KEY, v varchar(16) NOT NULL)",
		"SET SESSION cte_max_recursion_depth = 10000",
		"INSERT INTO iso_a WITH RECURSIVE g(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM g WHERE n < 2000) SELECT n, 'a' FROM g",
		"INSERT INTO iso_b SELECT id, 'b' FROM iso_a",
		"INSERT INTO iso_c SELECT id, 'c' FROM iso_a",
		"INSERT INTO iso_n SELECT id, 'n' FROM iso_a WHERE id <= 500",
		"INSERT INTO iso_m_base SELECT id, IF(id <= 1000, '{}', 'not json') FROM iso_a",
		"CREATE VIEW iso_m AS SELECT id, v, IF(id <= 1000, NULL, JSON_EXTRACT(v, '$')) AS j FROM iso_m_base",
		"ANALYZE TABLE iso_a, iso_b, iso_c",
		fmt.Sprintf("DROP USER IF EXISTS '%s'@'%%'", isoReader),
		fmt.Sprintf("CREATE USER '%s'@'%%' IDENTIFIED BY 'iso'", isoReader),
	}
	for _, table := range []string{"iso_a", "iso_c", "iso_m", "iso_n"} {
		stmts = append(stmts, fmt.Sprintf("GRANT SELECT ON %s.%s TO '%s'@'%%'", db.Database, table, isoReader))
	}
	for _, stmt := range stmts {
		// Only root may create users and grant.
		x := db.DB
		if strings.Contains(stmt, "USER") || strings.HasPrefix(stmt, "GRANT") {
			x = db.RootDB
		}
		if _, err := x.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
}

func readerDSN(db *testcontainers.MySQL) string {
	return strings.Replace(db.DSN, db.Username+":"+db.Password+"@", isoReader+":iso@", 1)
}

func readerSource(t *testing.T, ctx context.Context, db *testcontainers.MySQL, extra map[string]any) *mysqlsource.Source {
	t.Helper()
	cfg := map[string]any{"dsn": readerDSN(db), "shard_pages": 1, "page_size": 100, "max_conns": 8}
	for k, v := range extra {
		cfg[k] = v
	}
	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(cfg)); err != nil {
		t.Fatalf("configure: %v", err)
	}
	t.Cleanup(func() { _ = src.Teardown(ctx) })
	return src
}

var isoTables = []string{"iso_a", "iso_b", "iso_c"}

func TestMySQLSourceIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	db := testcontainers.SharedMySQL(t)
	seedIsolation(t, ctx, db)

	// The reader holds no privilege on iso_b, so information_schema hides it
	// and the probe gets ER_TABLEACCESS_DENIED_ERROR. Sequentially and in
	// parallel the failure must not cancel the other tables.
	for _, parallelism := range []int{1, 4} {
		t.Run(fmt.Sprintf("denied parallelism=%d", parallelism), func(t *testing.T) {
			src := readerSource(t, ctx, db, nil)
			sink := &testutil.IsolationSink{}
			if err := src.Extract(ctx, sink, filament.ExtractOpts{Resources: isoTables, Parallelism: parallelism}); err != nil {
				t.Fatalf("Extract = %v, want nil with iso_b isolated", err)
			}
			sink.Finish(t)
			if a, c := sink.Rows["iso_a"], sink.Rows["iso_c"]; a != 2000 || c != 2000 {
				t.Fatalf("rows a=%d c=%d, want 2000 each", a, c)
			}
			var server *mysqldriver.MySQLError
			if err := sink.Failed["iso_b"]; !errors.As(err, &server) || server.Number != 1142 || len(sink.Failed) != 1 {
				t.Fatalf("failed = %v, want only iso_b with 1142", sink.Failed)
			}
			if sink.Rows["iso_b"] != 0 {
				t.Fatalf("iso_b rows = %d, want 0", sink.Rows["iso_b"])
			}
		})
	}

	t.Run("strict still fails", func(t *testing.T) {
		src := readerSource(t, ctx, db, nil)
		sink := &testutil.CollectSink{}
		defer sink.Release()
		err := src.Extract(ctx, sink, filament.ExtractOpts{Resources: isoTables, Parallelism: 1})
		var server *mysqldriver.MySQLError
		if !errors.As(err, &server) || server.Number != 1142 {
			t.Fatalf("Extract = %v, want the permission error", err)
		}
	})

	t.Run("resumable", func(t *testing.T) {
		src := readerSource(t, ctx, db, nil)
		plan, err := src.PlanResume(ctx, []string{"iso_a", "iso_c"}, nil)
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		// iso_b's plan is built by the owner; the reader cannot read it.
		plan["iso_b"] = checkpoint.KeysetCheckpoint{Cols: []string{"id"}, Types: []string{"bigint"}, Shards: []checkpoint.KeysetShard{{}}}.ToCheckpoint("iso_b")
		for _, parallelism := range []int{1, 4} {
			sink := &testutil.IsolationSink{}
			if err := src.ExtractFrom(ctx, sink, filament.ExtractOpts{Resources: isoTables, Parallelism: parallelism}, plan); err != nil {
				t.Fatalf("parallelism %d: ExtractFrom = %v", parallelism, err)
			}
			sink.Finish(t)
			var server *mysqldriver.MySQLError
			if sink.Rows["iso_a"] != 2000 || sink.Rows["iso_c"] != 2000 || sink.Rows["iso_b"] != 0 || len(sink.Failed) != 1 || !errors.As(sink.Failed["iso_b"], &server) || server.Number != 1142 {
				t.Fatalf("parallelism %d: rows a=%d c=%d failed=%v", parallelism, sink.Rows["iso_a"], sink.Rows["iso_c"], sink.Failed)
			}
		}
	})

	// iso_m fails mid-read after rows were emitted; iso_n, read after it, must
	// still land whole.
	for _, parallelism := range []int{1, 4} {
		t.Run(fmt.Sprintf("mid-read parallelism=%d", parallelism), func(t *testing.T) {
			src := readerSource(t, ctx, db, nil)
			sink := &testutil.IsolationSink{}
			if err := src.Extract(ctx, sink, filament.ExtractOpts{Resources: []string{"iso_m", "iso_n", "iso_a"}, Parallelism: parallelism}); err != nil {
				t.Fatalf("Extract = %v, want nil with iso_m isolated", err)
			}
			sink.Finish(t)
			t.Logf("iso_m failure after %d rows: %v", sink.Rows["iso_m"], sink.Failed["iso_m"])
			var server *mysqldriver.MySQLError
			if err := sink.Failed["iso_m"]; !errors.As(err, &server) || server.Number != 3141 || len(sink.Failed) != 1 {
				t.Fatalf("failed = %v, want iso_m with 3141", sink.Failed)
			}
			if sink.Rows["iso_m"] == 0 {
				t.Fatal("iso_m emitted no rows before failing; the test no longer exercises a mid-read failure")
			}
			if n, a := sink.Rows["iso_n"], sink.Rows["iso_a"]; n != 500 || a != 2000 {
				t.Fatalf("rows n=%d a=%d, want 500 and 2000", n, a)
			}
		})
	}

	// The source gives every read job its own snapshot transaction, so no
	// statement shares one with another table. This pins the MySQL semantics
	// that design rests on anyway: none of the classified errors ends an
	// InnoDB consistent-snapshot transaction or moves its snapshot.
	t.Run("classified errors keep the snapshot transaction", func(t *testing.T) {
		reader, err := sql.Open("mysql", readerDSN(db))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reader.Close() }()
		conn, err := reader.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		if _, err := conn.ExecContext(ctx, "START TRANSACTION WITH CONSISTENT SNAPSHOT, READ ONLY"); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()
		var before int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM iso_n").Scan(&before); err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB.ExecContext(ctx, "INSERT INTO iso_n VALUES (100000, 'late')"); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = db.DB.ExecContext(ctx, "DELETE FROM iso_n WHERE id = 100000") }()
		for query, number := range map[string]uint16{
			"SELECT * FROM iso_b":       1142,
			"SELECT * FROM iso_missing": 1142, // no privilege hides whether it exists
			"SELECT nope FROM iso_n":    1054,
			"SELECT j FROM iso_m":       3141,
		} {
			rows, err := conn.QueryContext(ctx, query)
			if err == nil {
				for rows.Next() {
				}
				err = rows.Err()
				_ = rows.Close()
			}
			var server *mysqldriver.MySQLError
			if !errors.As(err, &server) || server.Number != number {
				t.Fatalf("%s: err = %v, want %d", query, err, number)
			}
		}
		var after int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM iso_n").Scan(&after); err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Fatalf("count %d -> %d: the failed statements ended the snapshot", before, after)
		}
	})
}
