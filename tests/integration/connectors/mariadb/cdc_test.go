//go:build integration

package mariadb_test

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/galaxy-io/filament"
	mysqlsink "github.com/galaxy-io/filament/connectors/mysql/sink"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// capture is a CDC pipeline of some tables from test into the database copy,
// one bounded run at a time.
type capture struct {
	t      *testing.T
	db     *testcontainers.MariaDB
	dsn    string
	tables []string
	config map[string]any
	at     map[string]filament.Checkpoint
}

func newCapture(t *testing.T, db *testcontainers.MariaDB, tables ...string) *capture {
	return &capture{t: t, db: db, dsn: db.DSN, tables: tables, at: map[string]filament.Checkpoint{}}
}

func (c *capture) source(ctx context.Context) (*mysqlsource.Source, error) {
	cfg := map[string]any{"dsn": c.dsn, "replication": "cdc", "server_id": 62400}
	for k, v := range c.config {
		cfg[k] = v
	}
	src := mysqlsource.NewMariaDB()
	if err := src.Configure(ctx, filament.NewConfig(cfg)); err != nil {
		return nil, err
	}
	return src, nil
}

// read runs one bounded cycle into out without saving a checkpoint.
func (c *capture) read(ctx context.Context, out *testutil.CollectSink, limit int) error {
	src, err := c.source(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = src.Teardown(ctx) }()
	return src.ExtractChanges(ctx, out, filament.ChangeExtractOpts{Resources: c.tables, Checkpoints: c.at, Limit: limit})
}

// run runs one cycle, merges what it read into copy and saves the checkpoints.
// It returns the changes as "table op id".
func (c *capture) run(ctx context.Context) []string {
	c.t.Helper()
	return c.runLimited(ctx, 0)
}

func (c *capture) runLimited(ctx context.Context, limit int) []string {
	c.t.Helper()
	out := &testutil.CollectSink{}
	defer out.Release()
	if err := c.read(ctx, out, limit); err != nil {
		c.t.Fatal(err)
	}
	src, err := c.source(ctx)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = src.Teardown(ctx) }()

	policies := map[string]filament.WritePolicy{}
	for _, table := range c.tables {
		schema, err := src.Schema(ctx, table)
		if err != nil {
			c.t.Fatal(err)
		}
		policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
		policy.Resource, policy.Keys = table, schema.PrimaryKey
		policies[table] = policy
	}
	dst := mysqlsink.NewMariaDB()
	if err := dst.Open(ctx, filament.RunSpec{Run: "cdc", Resources: c.tables, Sink: filament.Ref{Config: map[string]any{"dsn": c.db.RootDSN, "database": "copy"}}, WritePolicies: policies}); err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = dst.Close(ctx) }()
	for _, table := range c.tables {
		schema, err := src.Schema(ctx, table)
		if err != nil {
			c.t.Fatal(err)
		}
		if err := dst.EnsureSchema(ctx, table, schema); err != nil {
			c.t.Fatal(err)
		}
		if err := testutil.ApplyAll(ctx, dst, out.BatchesFor(table), policies[table]); err != nil {
			c.t.Fatal(err)
		}
	}
	var changes []string
	for _, row := range testutil.DataRecords(out.Records) {
		changes = append(changes, fmt.Sprintf("%s %s %s", row.Resource, filament.OperationName(row.Op), row.ID))
	}
	for _, table := range c.tables {
		c.at[table] = testutil.StreamCheckpoint(c.t, out.Records, table)
	}
	return changes
}

// same checks that query reads the same rows from the source table and its copy.
func (c *capture) same(ctx context.Context, query, table string) {
	c.t.Helper()
	want := lines(ctx, c.t, c.db.RootDB, fmt.Sprintf(query, "test."+table))
	got := lines(ctx, c.t, c.db.RootDB, fmt.Sprintf(query, "copy."+table))
	if !slices.Equal(got, want) {
		c.t.Fatalf("copy of %s = %q, want %q", table, got, want)
	}
}

// statements runs each statement on one session.
func statements(ctx context.Context, t *testing.T, db *sql.DB, script ...string) {
	t.Helper()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	for _, statement := range script {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// global sets a server variable and restores it when the test ends.
func global(ctx context.Context, t *testing.T, db *testcontainers.MariaDB, name, value string) {
	t.Helper()
	var was string
	if err := db.RootDB.QueryRowContext(ctx, "SELECT @@global."+name).Scan(&was); err != nil {
		t.Fatal(err)
	}
	literal := func(v string) string {
		if _, err := strconv.Atoi(v); err == nil {
			return v
		}
		return "'" + v + "'"
	}
	statements(ctx, t, db.RootDB, "SET GLOBAL "+name+" = "+literal(value))
	t.Cleanup(func() {
		if _, err := db.RootDB.Exec("SET GLOBAL " + name + " = " + literal(was)); err != nil {
			t.Error(err)
		}
	})
}

const everyTypeByID = everyTypeRows + "%s ORDER BY id"

// The binlog carries values in its own forms. Rows the stream delivers must
// read the same as rows the snapshot read.
func TestMariaDBChangeCaptureKeepsEveryType(t *testing.T) {
	for _, compressed := range []string{"OFF", "ON"} {
		t.Run("log_bin_compress="+compressed, func(t *testing.T) {
			forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
				global(ctx, t, db, "log_bin_compress_min_len", "10")
				global(ctx, t, db, "log_bin_compress", compressed)
				// The stream cannot read a compressed column.
				table := strings.Replace(everyType, "varchar(200) COMPRESSED", "varchar(200)", 1)
				create, rows, _ := strings.Cut(table, "INSERT INTO")
				exec(ctx, t, db.DB, create)

				c := newCapture(t, db, "every_type")
				if got := c.run(ctx); len(got) != 0 {
					t.Fatalf("bootstrap of an empty table = %v", got)
				}
				exec(ctx, t, db.DB, "INSERT INTO"+rows)
				if got := len(c.run(ctx)); got != 2 {
					t.Fatalf("inserts = %d, want 2", got)
				}
				c.same(ctx, everyTypeByID, "every_type")

				exec(ctx, t, db.DB, `UPDATE every_type SET tag = 'ffffffff-ffff-4fff-bfff-ffffffffff00', v4 = '10.0.0.0', v6 = '::ffff:10.1.0.0',
					code = X'41', bits = b'1', seen = '2030-01-01 00:00:00.5', note = REPEAT('long ', 100) WHERE id = 1;
					UPDATE every_type SET id = 3, v6 = '::1.2.3.4' WHERE id = 18446744073709551614`)
				c.run(ctx)
				c.same(ctx, everyTypeByID, "every_type")

				exec(ctx, t, db.DB, `DELETE FROM every_type WHERE id = 1`)
				if got, want := c.run(ctx), []string{"every_type delete 1"}; !slices.Equal(got, want) {
					t.Fatalf("delete = %v, want %v", got, want)
				}
				c.same(ctx, everyTypeByID, "every_type")
				if got := c.run(ctx); len(got) != 0 {
					t.Fatalf("idle run = %v", got)
				}
			})
		})
	}
}

// MariaDB declares eight more fraction digits than MySQL. A copy keeps them, from
// the snapshot and from the binlog.
func TestMariaDBKeepsHighScaleDecimals(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, `CREATE TABLE fractions (id int PRIMARY KEY, fine decimal(38,35), finest decimal(65,38));
			INSERT INTO fractions VALUES (1, 123.45678901234567890123456789012345678, 123456789012345678901234567.12345678901234567890123456789012345678)`)
		c := newCapture(t, db, "fractions")
		c.run(ctx)
		exec(ctx, t, db.DB, `INSERT INTO fractions VALUES (2, -0.00000000000000000000000000000000001, -0.00000000000000000000000000000000000001), (3, NULL, NULL)`)
		if got := len(c.run(ctx)); got != 2 {
			t.Fatalf("changes = %d, want 2", got)
		}
		c.same(ctx, "SELECT id, fine, finest FROM %s ORDER BY id", "fractions")
		if got, want := columnTypes(ctx, t, db.RootDB, "copy", "fractions"), columnTypes(ctx, t, db.RootDB, "test", "fractions"); !slices.Equal(got, want) {
			t.Fatalf("column types = %q, want %q", got, want)
		}
	})
}

// Every way MariaDB ends a group of events moves the position, so a run over
// them reaches the server's position and returns.
func TestMariaDBChangeCaptureReadsEveryTransactionShape(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, `CREATE TABLE kept (id int PRIMARY KEY, v uuid NULL);
			CREATE TABLE other (id int PRIMARY KEY);
			CREATE TABLE loose (id int PRIMARY KEY) ENGINE=MyISAM;
			INSERT INTO kept VALUES (1, NULL)`)
		c := newCapture(t, db, "kept")
		c.run(ctx)

		statements(ctx, t, db.DB,
			"BEGIN", "INSERT INTO kept VALUES (2, NULL)", "SAVEPOINT a", "INSERT INTO kept VALUES (3, NULL)", "ROLLBACK TO a", "COMMIT",
			"BEGIN", "INSERT INTO kept VALUES (4, NULL)", "ROLLBACK",
			"XA START 'two'", "INSERT INTO other VALUES (1)", "XA END 'two'", "XA PREPARE 'two'", "XA COMMIT 'two'",
			"XA START 'one'", "INSERT INTO kept VALUES (5, NULL)", "XA END 'one'", "XA COMMIT 'one' ONE PHASE",
			"CREATE TABLE copied AS SELECT * FROM kept",
			"ALTER TABLE other ADD COLUMN note int",
		)
		statements(ctx, t, db.RootDB, "SET SESSION gtid_domain_id = 7", "INSERT INTO test.kept VALUES (6, NULL)", "SET SESSION gtid_domain_id = 0")
		// A statement that ends its group with COMMIT, last in the binlog.
		statements(ctx, t, db.DB, "INSERT INTO loose VALUES (1)")

		want := []string{"kept insert 2", "kept insert 5", "kept insert 6"}
		if got := c.run(ctx); !slices.Equal(got, want) {
			t.Fatalf("changes = %v, want %v", got, want)
		}
		if got := c.run(ctx); len(got) != 0 {
			t.Fatalf("second run = %v", got)
		}
		c.same(ctx, "SELECT id FROM %s ORDER BY id", "kept")

		statements(ctx, t, db.DB, "BEGIN", "INSERT INTO kept VALUES (7, NULL)", "INSERT INTO kept VALUES (8, NULL)", "COMMIT", "INSERT INTO kept VALUES (9, NULL)")
		// The limit is reached inside a transaction, which is read to its end.
		if got, want := c.runLimited(ctx, 1), []string{"kept insert 7", "kept insert 8"}; !slices.Equal(got, want) {
			t.Fatalf("limited run = %v, want %v", got, want)
		}
		if got, want := c.run(ctx), []string{"kept insert 9"}; !slices.Equal(got, want) {
			t.Fatalf("resumed changes = %v, want %v", got, want)
		}
	})
}

// A statement that removes a streamed table's rows without logging them, and a
// change the binlog cannot carry whole, stop the run.
func TestMariaDBChangeCaptureRefusesUnreadableChanges(t *testing.T) {
	// A second row, loaded as a file.
	mysqldriver.RegisterReaderHandler("mariadb_rows", func() io.Reader { return strings.NewReader("8\n") })
	t.Cleanup(func() { mysqldriver.DeregisterReaderHandler("mariadb_rows") })
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		for i, tc := range []struct {
			change []string
			want   string
		}{
			{[]string{"TRUNCATE %s"}, "was truncated"},
			{[]string{"SET STATEMENT max_statement_time=10 FOR TRUNCATE TABLE %s"}, "was truncated"},
			{[]string{"DROP TABLE %s", "CREATE TABLE %s (id int PRIMARY KEY, note int)"}, "was dropped"},
			{[]string{"CREATE OR REPLACE TABLE %s (id int PRIMARY KEY)"}, "CREATE OR REPLACE TABLE"},
			{[]string{"ALTER TABLE IF EXISTS %s DROP PARTITION p0"}, "partition statement"},
			// A dropped duplicate leaves no delete in the binlog.
			{[]string{"INSERT INTO %s VALUES (2, 7), (3, 7)", "ALTER TABLE %s REMOVE PARTITIONING", "ALTER IGNORE TABLE %s ADD UNIQUE KEY (note)"}, "ALTER IGNORE TABLE"},
			{[]string{"ALTER TABLE %s /*M!100000 TRUNCATE PARTITION p0 */"}, "partition statement"},
			{[]string{"ALTER TABLE %s CONVERT PARTITION p0 TO TABLE gone"}, "partition statement"},
			{[]string{"XA START 'x'", "INSERT INTO %s (id) VALUES (7)", "XA END 'x'", "XA PREPARE 'x'", "XA COMMIT 'x'"}, "XA transaction"},
			{[]string{"SET SESSION binlog_row_image = 'MINIMAL'", "DELETE FROM %s", "SET SESSION binlog_row_image = 'FULL'"}, "leaves out some of its columns"},
			{[]string{"SET SESSION binlog_format = 'STATEMENT'", "INSERT INTO %s (id) VALUES (8)", "SET SESSION binlog_format = 'ROW'"}, "statement-based change"},
			// Neither a load nor a function's writes are logged as an ordinary statement.
			{[]string{"SET SESSION binlog_format = 'STATEMENT'", "LOAD DATA LOCAL INFILE 'Reader::mariadb_rows' INTO TABLE %s (id)", "SET SESSION binlog_format = 'ROW'"}, "statement-based change"},
			{[]string{"CREATE FUNCTION add_%s() RETURNS int DETERMINISTIC MODIFIES SQL DATA BEGIN INSERT INTO %s (id) VALUES (9); RETURN 1; END", "SET SESSION binlog_format = 'STATEMENT'", "SELECT add_%s()", "SET SESSION binlog_format = 'ROW'"}, "statement-based change"},
		} {
			table := fmt.Sprintf("refused_%d", i)
			exec(ctx, t, db.DB, "CREATE TABLE "+table+" (id int PRIMARY KEY, note int) PARTITION BY RANGE (id) (PARTITION p0 VALUES LESS THAN (5), PARTITION p1 VALUES LESS THAN MAXVALUE); INSERT INTO "+table+" (id) VALUES (1), (6)")
			c := newCapture(t, db, table)
			c.run(ctx)
			for n, statement := range tc.change {
				tc.change[n] = strings.ReplaceAll(statement, "%s", table)
			}
			statements(ctx, t, db.RootDB, append([]string{"USE test"}, tc.change...)...)
			out := &testutil.CollectSink{}
			err := c.read(ctx, out, 0)
			out.Release()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%v: error = %v, want %q", tc.change, err, tc.want)
			}
		}
	})
}

func TestMariaDBChangeCaptureRefusesUnreadableTables(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		global(ctx, t, db, "mysql56_temporal_format", "OFF")
		statements(ctx, t, db.DB, "CREATE TABLE ancient (id int PRIMARY KEY, d datetime(6), t time(3), s timestamp(2))")
		statements(ctx, t, db.RootDB, "SET GLOBAL mysql56_temporal_format = ON")
		exec(ctx, t, db.DB, `CREATE TABLE packed (id int PRIMARY KEY, body text COMPRESSED);
			CREATE TABLE versioned (id int PRIMARY KEY) WITH SYSTEM VERSIONING;
			CREATE TABLE plain (id int PRIMARY KEY);
			CREATE TABLE labeled (id int PRIMARY KEY, kind enum('RAW','COMPRESSED'))`)
		for table, want := range map[string]string{"ancient": "old temporal format", "packed": "compressed column", "versioned": "system versioned table"} {
			out := &testutil.CollectSink{}
			err := newCapture(t, db, table).read(ctx, out, 0)
			out.Release()
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error = %v, want %q", table, err, want)
			}
		}

		// A table the run does not read must not stop it, whatever its format.
		c := newCapture(t, db, "plain")
		c.run(ctx)
		exec(ctx, t, db.DB, "INSERT INTO ancient VALUES (1, '2026-01-02 03:04:05.123456', '01:02:03.456', '2026-01-02 03:04:05.12'); INSERT INTO plain VALUES (1)")
		if got, want := c.run(ctx), []string{"plain insert 1"}; !slices.Equal(got, want) {
			t.Fatalf("changes = %v, want %v", got, want)
		}

		// A column compressed after the table has a checkpoint is named too.
		exec(ctx, t, db.DB, "CREATE TABLE repacked (id int PRIMARY KEY, body text)")
		repacked := newCapture(t, db, "repacked")
		repacked.run(ctx)
		exec(ctx, t, db.DB, "ALTER TABLE repacked MODIFY body text COMPRESSED; INSERT INTO repacked VALUES (1, 'x')")
		out := &testutil.CollectSink{}
		err := repacked.read(ctx, out, 0)
		out.Release()
		if err == nil || !strings.Contains(err.Error(), "compressed column") {
			t.Errorf("repacked: error = %v, want a refusal of the compressed column", err)
		}

		// A member named after the attribute does not make a column compressed.
		labeled := newCapture(t, db, "labeled")
		labeled.run(ctx)
		exec(ctx, t, db.DB, "INSERT INTO labeled VALUES (1, 'COMPRESSED')")
		if got, want := labeled.run(ctx), []string{"labeled insert 1"}; !slices.Equal(got, want) {
			t.Fatalf("changes = %v, want %v", got, want)
		}

		for name, value := range map[string]string{"binlog_format": "MIXED", "binlog_row_image": "MINIMAL"} {
			t.Run(name, func(t *testing.T) {
				global(ctx, t, db, name, value)
				out := &testutil.CollectSink{}
				defer out.Release()
				if err := c.read(ctx, out, 0); err == nil || !strings.Contains(err.Error(), name+" is "+value) {
					t.Fatalf("error = %v, want a refusal of %s", err, name)
				}
			})
		}
	})
}

// Once a transaction also wrote a table that cannot roll back, the binlog keeps
// the changes it rolled back. Only what committed is delivered.
func TestMariaDBChangeCaptureSkipsRolledBackChanges(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, "CREATE TABLE loose (id int PRIMARY KEY) ENGINE=MyISAM; CREATE TABLE undone (id int PRIMARY KEY, body longtext)")
		c := newCapture(t, db, "undone")
		c.run(ctx)

		statements(ctx, t, db.DB,
			// Nothing of the first two commits.
			"BEGIN", "SAVEPOINT a", "INSERT INTO undone (id) VALUES (1)", "INSERT INTO loose VALUES (1)", "ROLLBACK TO a", "ROLLBACK",
			"BEGIN", "INSERT INTO undone (id) VALUES (2)", "SAVEPOINT a", "INSERT INTO undone (id) VALUES (3)", "INSERT INTO loose VALUES (2)", "ROLLBACK TO a", "ROLLBACK",
			"BEGIN", "INSERT INTO undone (id) VALUES (4)", "SAVEPOINT a", "INSERT INTO undone (id) VALUES (5)", "INSERT INTO loose VALUES (3)", "ROLLBACK TO a", "INSERT INTO undone (id) VALUES (6)", "COMMIT",
			// The server quotes each name as the session says at the time.
			"BEGIN", "SAVEPOINT `Sp One`", "INSERT INTO undone (id) VALUES (7)", "SAVEPOINT b", "INSERT INTO undone (id) VALUES (8)", "SET sql_mode = 'ANSI_QUOTES'",
			"INSERT INTO loose VALUES (5)", `ROLLBACK TO "B"`, "COMMIT", "SET sql_mode = DEFAULT",
		)
		// A row limit does not deliver part of a transaction.
		if got, want := c.runLimited(ctx, 1), []string{"undone insert 4", "undone insert 6"}; !slices.Equal(got, want) {
			t.Fatalf("changes = %v, want %v", got, want)
		}

		// Larger than what is held in memory, on both sides of the savepoint.
		statements(ctx, t, db.DB,
			"BEGIN", "INSERT INTO undone SELECT seq, REPEAT('k', 1000000) FROM seq_101_to_120", "SAVEPOINT a",
			"INSERT INTO undone SELECT seq, REPEAT('g', 1000000) FROM seq_201_to_220", "INSERT INTO loose VALUES (4)", "ROLLBACK TO a", "COMMIT",
		)
		want := []string{"undone insert 7"}
		for id := 101; id <= 120; id++ {
			want = append(want, fmt.Sprintf("undone insert %d", id))
		}
		if got := c.run(ctx); !slices.Equal(got, want) {
			t.Fatalf("changes = %v, want %v", got, want)
		}
		c.same(ctx, "SELECT id, md5(body) FROM %s ORDER BY id", "undone")

		// A captured table that cannot roll back keeps what was written to it.
		exec(ctx, t, db.DB, "CREATE TABLE steady (id int PRIMARY KEY, val int DEFAULT 0); CREATE TABLE stays (id int PRIMARY KEY, val int DEFAULT 0) ENGINE=MyISAM")
		mixed := newCapture(t, db, "steady", "stays")
		mixed.config = map[string]any{"snapshot_mode": "none"}
		mixed.run(ctx)
		statements(ctx, t, db.DB,
			"BEGIN", "INSERT INTO steady (id) VALUES (1)", "SAVEPOINT a", "INSERT INTO steady (id) VALUES (2)", "INSERT INTO stays (id) VALUES (2)", "ROLLBACK TO a", "COMMIT",
			"BEGIN", "INSERT INTO steady (id) VALUES (3)", "INSERT INTO stays (id) VALUES (3)", "ROLLBACK",
			"BEGIN", "UPDATE steady JOIN stays ON steady.id=1 AND stays.id=2 SET steady.val=11, stays.val=11", "ROLLBACK",
			"BEGIN", "UPDATE steady SET val=14 WHERE id=1", "SAVEPOINT a",
			"UPDATE steady JOIN stays ON steady.id=1 AND stays.id=3 SET steady.val=22, stays.val=22", "ROLLBACK TO a", "COMMIT",
		)
		got := mixed.run(ctx)
		slices.Sort(got)
		if want := []string{"stays insert 2", "stays insert 3", "stays update 2", "stays update 3", "steady insert 1", "steady update 1"}; !slices.Equal(got, want) {
			t.Fatalf("changes = %v, want %v", got, want)
		}
		for _, table := range mixed.tables {
			mixed.same(ctx, "SELECT id, val FROM %s ORDER BY id", table)
		}
	})
}

// log_bin_compress=ON compresses statements as well as rows.
func TestMariaDBChangeCaptureRefusesACompressedStatement(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		global(ctx, t, db, "log_bin_compress_min_len", "10")
		global(ctx, t, db, "log_bin_compress", "1")
		exec(ctx, t, db.DB, "CREATE TABLE squeezed (id int PRIMARY KEY); INSERT INTO squeezed VALUES (1)")
		c := newCapture(t, db, "squeezed")
		c.run(ctx)
		exec(ctx, t, db.DB, "TRUNCATE TABLE squeezed")
		out := &testutil.CollectSink{}
		defer out.Release()
		if err := c.read(ctx, out, 0); err == nil || !strings.Contains(err.Error(), "was truncated") {
			t.Fatalf("error = %v, want a refusal of the truncate", err)
		}
	})
}

// A server that ignores the case of names logs the database as it stores it.
func TestMariaDBChangeCaptureReadsADatabaseNamedInAnotherCase(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, "CREATE TABLE cased (id int PRIMARY KEY); INSERT INTO cased VALUES (1)")
		c := newCapture(t, db, "cased")
		c.config = map[string]any{"database": "TEST"}
		c.run(ctx)
		exec(ctx, t, db.DB, "INSERT INTO cased VALUES (2)")
		if got, want := c.run(ctx), []string{"cased insert 2"}; !slices.Equal(got, want) {
			t.Fatalf("changes = %v, want %v", got, want)
		}
	})
}

// A GTID sequence that goes back would read as nothing new.
func TestMariaDBChangeCaptureFailsWhenTheSequenceGoesBack(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, "CREATE TABLE rows_kept (id int PRIMARY KEY); INSERT INTO rows_kept VALUES (1); INSERT INTO rows_kept VALUES (2)")
		c := newCapture(t, db, "rows_kept")
		c.run(ctx)
		statements(ctx, t, db.RootDB, "SET SESSION gtid_seq_no = 1", "INSERT INTO test.rows_kept VALUES (3)")
		out := &testutil.CollectSink{}
		defer out.Release()
		if err := c.read(ctx, out, 0); err == nil || !strings.Contains(err.Error(), "does not cover the checkpoint") {
			t.Fatalf("error = %v, want a refusal of the position", err)
		}
	})
}

// Changes that are no longer in the binlog cannot be skipped.
func TestMariaDBChangeCaptureFailsWhenTheBinlogIsPurged(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, "CREATE TABLE purged (id int PRIMARY KEY); INSERT INTO purged VALUES (1)")
		c := newCapture(t, db, "purged")
		c.run(ctx)
		statements(ctx, t, db.RootDB, "INSERT INTO test.purged VALUES (2)", "FLUSH BINARY LOGS", "INSERT INTO test.purged VALUES (3)")
		var file string
		var size int64
		rows, err := db.RootDB.QueryContext(ctx, "SHOW BINARY LOGS")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var count int
		for rows.Next() {
			if err := rows.Scan(&file, &size); err != nil {
				t.Fatal(err)
			}
			count++
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if count < 2 {
			t.Fatalf("need at least two binlogs after rotation, found %d", count)
		}

		// MariaDB can leave a binlog in place while a replication connection
		// is still closing. Confirm the purge before attempting to resume.
		purgeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for {
			statements(purgeCtx, t, db.RootDB, "PURGE BINARY LOGS TO '"+file+"'")
			var oldest string
			if err := db.RootDB.QueryRowContext(purgeCtx, "SHOW BINARY LOGS").Scan(&oldest, &size); err != nil {
				t.Fatal(err)
			}
			if oldest == file {
				break
			}
			select {
			case <-purgeCtx.Done():
				t.Fatalf("purge before %q left binlog %q in place", file, oldest)
			case <-time.After(25 * time.Millisecond):
			}
		}
		out := &testutil.CollectSink{}
		defer out.Release()
		if err := c.read(ctx, out, 0); err == nil || !strings.Contains(err.Error(), "Could not find GTID state") {
			t.Fatalf("error = %v, want a refusal of the purged position", err)
		}
	})
}

// The documented grants are enough.
func TestMariaDBChangeCapturePrivileges(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		statements(ctx, t, db.RootDB,
			"CREATE OR REPLACE USER 'reader'@'%' IDENTIFIED BY 'secret'",
			"GRANT SELECT, LOCK TABLES ON test.* TO 'reader'@'%'",
			"GRANT REPLICATION SLAVE ON *.* TO 'reader'@'%'")
		exec(ctx, t, db.DB, "CREATE TABLE granted (id int PRIMARY KEY); INSERT INTO granted VALUES (1)")
		c := newCapture(t, db, "granted")
		c.dsn = fmt.Sprintf("reader:secret@tcp(%s:%s)/test", db.Host, db.Port)
		if got, want := c.run(ctx), []string{"granted insert 1"}; !slices.Equal(got, want) {
			t.Fatalf("bootstrap = %v, want %v", got, want)
		}
		exec(ctx, t, db.DB, "INSERT INTO granted VALUES (2)")
		if got, want := c.run(ctx), []string{"granted insert 2"}; !slices.Equal(got, want) {
			t.Fatalf("changes = %v, want %v", got, want)
		}
	})
}

// tls=preferred is the default, and MariaDB 10.11 ships without TLS. The
// replication client must connect the way the driver did, on either server.
func TestMariaDBChangeCaptureWithPreferredTLS(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, "CREATE TABLE preferred (id int PRIMARY KEY); INSERT INTO preferred VALUES (1)")
		c := newCapture(t, db, "preferred")
		c.dsn = db.DSN + "&tls=preferred"
		if got, want := c.run(ctx), []string{"preferred insert 1"}; !slices.Equal(got, want) {
			t.Fatalf("bootstrap = %v, want %v", got, want)
		}
		exec(ctx, t, db.DB, "INSERT INTO preferred VALUES (2)")
		if got, want := c.run(ctx), []string{"preferred insert 2"}; !slices.Equal(got, want) {
			t.Fatalf("changes = %v, want %v", got, want)
		}
	})
}

// An enum's members are data, even ones that read like the attributes of a
// column that cannot be captured.
func TestMariaDBChangeCaptureReadsMembersNamingAttributes(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, "CREATE TABLE members (id int PRIMARY KEY, v enum('mariadb-5.3','current')); INSERT INTO members VALUES (1, 'mariadb-5.3')")
		c := newCapture(t, db, "members")
		if got, want := c.run(ctx), []string{"members insert 1"}; !slices.Equal(got, want) {
			t.Fatalf("bootstrap = %v, want %v", got, want)
		}
		exec(ctx, t, db.DB, "INSERT INTO members VALUES (2, 'mariadb-5.3')")
		if got, want := c.run(ctx), []string{"members insert 2"}; !slices.Equal(got, want) {
			t.Fatalf("changes = %v, want %v", got, want)
		}
	})
}

func TestMariaDBChangeCaptureWithoutSnapshot(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, "CREATE TABLE later (id int PRIMARY KEY); INSERT INTO later VALUES (1)")
		c := newCapture(t, db, "later")
		c.config = map[string]any{"snapshot_mode": "none"}
		if got := c.run(ctx); len(got) != 0 {
			t.Fatalf("first run = %v, want no baseline", got)
		}
		exec(ctx, t, db.DB, "INSERT INTO later VALUES (2)")
		if got, want := c.run(ctx), []string{"later insert 2"}; !slices.Equal(got, want) {
			t.Fatalf("changes = %v, want %v", got, want)
		}
	})
}
