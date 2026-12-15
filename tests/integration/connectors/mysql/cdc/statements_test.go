//go:build integration

package cdc_test

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// Some statements change rows the binlog does not carry as rows. An XA
// transaction logs its changes apart from its outcome, and TRUNCATE and
// partition statements that drop, empty or swap partitions log no rows. A streamed table changed either way is refused rather than
// left out of step with the source. XA on other tables reads as before.
func TestMySQLStatementsWithoutRows(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	exec := func(t *testing.T, statements ...string) {
		t.Helper()
		conn, err := db.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		for _, statement := range statements {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	xa := func(id, statement string, onePhase bool) []string {
		if onePhase {
			return []string{"XA START '" + id + "'", statement, "XA END '" + id + "'", "XA COMMIT '" + id + "' ONE PHASE"}
		}
		return []string{"XA START '" + id + "'", statement, "XA END '" + id + "'", "XA PREPARE '" + id + "'", "XA COMMIT '" + id + "'"}
	}
	// partition splits a table in two by key, keeping its columns.
	partition := func(table string) string {
		return "ALTER TABLE " + table + " PARTITION BY RANGE (id) (PARTITION p0 VALUES LESS THAN (5), PARTITION p1 VALUES LESS THAN MAXVALUE)"
	}
	cases := []struct {
		name string
		// change runs on the streamed table t and the other table o.
		change func(n int) []string
		// refused is what the refusal says, empty for none.
		refused string
	}{
		{"spaced", func(int) []string { return []string{"TRUNCATE TABLE test . %t"} }, "truncated"},
		{"comment", func(int) []string {
			return []string{partition("%t"), "ALTER TABLE %t DROP /* maintenance */ PARTITION p0"}
		}, "partition statement"},
		{"case", func(n int) []string {
			return []string{partition("%t"), fmt.Sprintf("ALTER TABLE STMT_%d DROP PARTITION p0", n)}
		}, "partition statement"},
		{"literal", func(int) []string {
			return []string{"CREATE TABLE %o_literal (v varchar(64) DEFAULT ') START TRANSACTION')"}
		}, ""},
		{"statement", func(int) []string {
			return []string{"SET SESSION binlog_format='STATEMENT'", "INSERT INTO %t VALUES (6, 'lost')", "SET SESSION binlog_format='ROW'"}
		}, "statement"},
		{"xa elsewhere", func(n int) []string {
			return append(xa(fmt.Sprintf("o%d", n), "INSERT INTO %o VALUES (5, 'x')", false), xa(fmt.Sprintf("p%d", n), "INSERT INTO %o VALUES (6, 'x')", true)...)
		}, ""},
		{"xa prepared", func(n int) []string { return xa(fmt.Sprintf("t%d", n), "INSERT INTO %t VALUES (5, 'x')", false) }, "XA transaction"},
		{"xa one phase", func(n int) []string { return xa(fmt.Sprintf("u%d", n), "INSERT INTO %t VALUES (5, 'x')", true) }, "XA transaction"},
		{"truncate", func(int) []string { return []string{"TRUNCATE TABLE %t"} }, "truncated"},
		{"drop partition", func(int) []string { return []string{partition("%t"), "ALTER TABLE %t DROP PARTITION p0"} }, "partition statement"},
		{"truncate partition", func(int) []string { return []string{partition("%t"), "ALTER TABLE %t TRUNCATE PARTITION p0"} }, "partition statement"},
		{"exchange partition", func(int) []string {
			return []string{partition("%o"), "ALTER TABLE %o EXCHANGE PARTITION p0 WITH TABLE %t"}
		}, "partition statement"},
		{"partition elsewhere", func(int) []string { return []string{partition("%o"), "ALTER TABLE %o DROP PARTITION p0"} }, ""},
	}
	n := 0
	for _, path := range []string{"bounded", "continuous"} {
		for _, c := range cases {
			t.Run(path+"/"+c.name, func(t *testing.T) {
				n++
				table, other := fmt.Sprintf("stmt_%d", n), fmt.Sprintf("stmt_other_%d", n)
				exec(t, "CREATE TABLE "+table+" (id bigint PRIMARY KEY, v text NOT NULL)", "CREATE TABLE "+other+" (id bigint PRIMARY KEY, v text NOT NULL)",
					"INSERT INTO "+table+" VALUES (1, 'a')")
				var statements []string
				for _, s := range c.change(n) {
					statements = append(statements, strings.NewReplacer("%t", table, "%o", other).Replace(s))
				}
				// A change after the statement shows the reader went past it.
				statements = append(statements, "INSERT INTO "+table+" VALUES (7, 'after')")
				var err error
				var rows []testutil.Record
				if path == "bounded" {
					rows, err = readBounded(t, ctx, db, table, 62420+n, func() { exec(t, statements...) })
				} else {
					rows, err = readContinuous(t, ctx, db, table, 62420+n, func() { exec(t, statements...) })
				}
				if c.refused == "" {
					if err != nil {
						t.Fatal(err)
					}
					if len(rows) != 1 || rows[0].ID != "7" {
						t.Fatalf("rows = %+v, want the insert of 7", rows)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), c.refused) || !strings.Contains(err.Error(), "resync") {
					t.Fatalf("err = %v, want a refusal that says %q and asks for a resync", err, c.refused)
				}
			})
		}
	}
}

// readBounded reads the table's changes made by change, from a checkpoint
// taken before it.
func readBounded(t *testing.T, ctx context.Context, db *testcontainers.MySQL, table string, serverID int, change func()) ([]testutil.Record, error) {
	t.Helper()
	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": serverID})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	first := &testutil.CollectSink{}
	defer first.Release()
	if err := src.ExtractChanges(ctx, first, filament.ChangeExtractOpts{Resources: []string{table}}); err != nil {
		t.Fatal(err)
	}
	cp := testutil.StreamCheckpoint(t, first.Records, table)
	change()
	out := &testutil.CollectSink{}
	defer out.Release()
	err := src.ExtractChanges(ctx, out, filament.ChangeExtractOpts{Resources: []string{table}, Checkpoints: map[string]filament.Checkpoint{table: cp}})
	return testutil.DataRecords(out.Records), err
}

// readContinuous streams the table's changes made by change, certifying what
// it reads, until the read fails or delivers the insert of 7 that change ends
// with.
func readContinuous(t *testing.T, ctx context.Context, db *testcontainers.MySQL, table string, serverID int, change func()) ([]testutil.Record, error) {
	t.Helper()
	stream := openStream(t, ctx, db, table, serverID, nil)
	change()
	err := stream.until(t, ctx, "7")
	return testutil.DataRecords(stream.out.Records), err
}

// statementStream is a stream of one table with no baseline. positions is
// what it certified.
type statementStream struct {
	session   filament.StreamSession
	out       *collector
	positions filament.DomainPositions
}

// openStream opens a stream of table from certified, or from the server's
// position for none.
func openStream(t *testing.T, ctx context.Context, db *testcontainers.MySQL, table string, serverID int, certified filament.DomainPositions) *statementStream {
	t.Helper()
	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "snapshot_mode": "none", "server_id": serverID})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
		Resources:          []string{table},
		Attempt:            filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: table, Generation: 1, Token: 1},
		CheckAuthority:     func(context.Context) error { return nil },
		CommittedPositions: maps.Clone(certified),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close(context.Background()) })
	out := &collector{}
	t.Cleanup(out.Release)
	return &statementStream{session: session, out: out, positions: filament.DomainPositions{}}
}

// until reads and certifies until a read fails, which it returns, or the
// stream delivers a row with id.
func (s *statementStream) until(t *testing.T, ctx context.Context, id string) error {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		for _, row := range testutil.DataRecords(s.out.Records) {
			if row.ID == id {
				return nil
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stream never delivered row %s or failed", id)
		}
		coverage, err := s.session.Read(ctx, s.out, filament.Boundary{MaxRecords: 1000, MaxWait: 300 * time.Millisecond, MaxAge: 300 * time.Millisecond})
		if err != nil {
			return err
		}
		if len(coverage.Positions) == 0 {
			continue
		}
		if err := s.session.Acknowledge(ctx, coverage); err != nil {
			t.Fatal(err)
		}
		maps.Copy(s.positions, coverage.Positions)
	}
}

// A statement run from another default schema can still change a streamed
// table by naming its schema. Reordering two columns of one type keeps every
// change's column count, so only the layout check can tell. Statements that
// leave the streamed tables alone are read past.
func TestMySQLContinuousDDLFromAnotherSchema(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	root, err := db.RootDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	run := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := root.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	table := "`" + db.Database + "`.reordered"
	run("CREATE DATABASE elsewhere", "USE elsewhere", "CREATE TABLE "+table+" (id bigint PRIMARY KEY, a int NOT NULL, b int NOT NULL)")
	// The stream reads past a statement that leaves its table alone.
	stream := openStream(t, ctx, db, "reordered", 62440, nil)
	run("CREATE TABLE elsewhere.unrelated (id int PRIMARY KEY)", "INSERT INTO "+table+" VALUES (1, 10, 20)")
	if err := stream.until(t, ctx, "1"); err != nil {
		t.Fatalf("the stream stopped before the reorder: %v", err)
	}
	run("ALTER TABLE "+table+" MODIFY b int NOT NULL AFTER id", "INSERT INTO "+table+" VALUES (2, 30, 40)")
	if err := stream.until(t, ctx, "2"); err == nil || !strings.Contains(err.Error(), "changed during the session") {
		t.Fatalf("err = %v, want the session to end at the reorder", err)
	}
}

// A server whose table names ignore case takes a TRUNCATE that names a
// streamed table in another case, and logs it as written.
func TestMySQLContinuousTruncateInAnotherCase(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	for _, statement := range []string{"CREATE TABLE orders (id bigint PRIMARY KEY, v text NOT NULL)", "INSERT INTO orders VALUES (1, 'a')"} {
		if _, err := db.DB.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	_, err := readContinuous(t, ctx, db, "orders", 62470, func() {
		for _, statement := range []string{"TRUNCATE TABLE Orders", "INSERT INTO orders VALUES (7, 'after')"} {
			if _, err := db.DB.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	})
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("err = %v, want the truncate refused", err)
	}
}

// CREATE TABLE ... SELECT logs the new table's rows in its own transaction,
// which ends at their XID, not at the statement.
func TestMySQLContinuousCreateTableSelect(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	exec := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := db.DB.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	exec("CREATE TABLE copied (id bigint PRIMARY KEY, v text NOT NULL)", "INSERT INTO copied VALUES (1, 'a'), (2, 'b')")
	stream := openStream(t, ctx, db, "copied", 62460, nil)
	// A table's options are logged after the statement's START TRANSACTION.
	exec("CREATE TABLE copied_again SELECT * FROM copied",
		"CREATE TABLE copied_options ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 SELECT * FROM copied",
		"INSERT INTO copied VALUES (3, 'after')")
	if err := stream.until(t, ctx, "3"); err != nil {
		t.Fatalf("the stream stopped at CREATE TABLE ... SELECT: %v", err)
	}
	if err := stream.session.Close(ctx); err != nil {
		t.Fatal(err)
	}
	resumed := openStream(t, ctx, db, "copied", 62461, stream.positions)
	exec("INSERT INTO copied VALUES (4, 'resumed')")
	if err := resumed.until(t, ctx, "4"); err != nil {
		t.Fatal(err)
	}
}

// MySQL 8.4 writers can tag their transactions. A tagged transaction is read
// like any other, on a streamed table or elsewhere, and its tagged GTID is
// certified, so a restart resumes past it.
func TestMySQLContinuousTaggedTransactions(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	root := rootConn(t, ctx, db)
	defer func() { _ = root.Close() }()
	run := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := root.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	run("CREATE TABLE tagged (id bigint PRIMARY KEY, v text NOT NULL)", "CREATE TABLE tagged_other (id bigint PRIMARY KEY)")
	stream := openStream(t, ctx, db, "tagged", 62450, nil)
	run("SET gtid_next = 'AUTOMATIC:filament'",
		"INSERT INTO tagged VALUES (1, 'tagged')",
		"INSERT INTO tagged_other VALUES (1)",
		"SET gtid_next = 'AUTOMATIC'",
		"INSERT INTO tagged VALUES (2, 'after')")
	if err := stream.until(t, ctx, "2"); err != nil {
		t.Fatalf("the stream stopped at a tagged transaction: %v", err)
	}
	if got := testutil.DataRecords(stream.out.Records); len(got) != 2 || got[0].ID != "1" {
		t.Fatalf("rows = %+v, want the tagged insert of 1, then 2", got)
	}
	var position string
	for _, p := range stream.positions {
		if p.Codec == mysqlsource.PositionCodec {
			position = string(p.Value)
		}
	}
	if !strings.Contains(position, ":filament:") {
		t.Fatalf("certified position %q lacks the tagged transactions", position)
	}
	if err := stream.session.Close(ctx); err != nil {
		t.Fatal(err)
	}
	resumed := openStream(t, ctx, db, "tagged", 62451, stream.positions)
	run("INSERT INTO tagged VALUES (3, 'resumed')")
	if err := resumed.until(t, ctx, "3"); err != nil {
		t.Fatal(err)
	}
	if got := testutil.DataRecords(resumed.out.Records); len(got) != 1 {
		t.Fatalf("resumed rows = %+v, want only the insert of 3", got)
	}
}

// A session that resumes reads the binlog it had not certified with the
// columns the table has now. A change logged before a reorder of two columns
// of one type has as many columns, so only the names a binlog with
// binlog_row_metadata=FULL logs tell it was logged in the old order.
func TestMySQLContinuousResumeAcrossReorder(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	exec := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := db.RootDB.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	exec("SET GLOBAL binlog_row_metadata = FULL", "CREATE TABLE `"+db.Database+"`.resumed (id bigint PRIMARY KEY, a int NOT NULL, b int NOT NULL)")
	stream := openStream(t, ctx, db, "resumed", 62490, nil)
	exec("INSERT INTO `" + db.Database + "`.resumed VALUES (1, 10, 20)")
	if err := stream.until(t, ctx, "1"); err != nil {
		t.Fatal(err)
	}
	if err := stream.session.Close(ctx); err != nil {
		t.Fatal(err)
	}
	// While no worker runs, a change is logged in the old order, then the
	// columns swap.
	exec("INSERT INTO `"+db.Database+"`.resumed VALUES (2, 30, 40)",
		"ALTER TABLE `"+db.Database+"`.resumed MODIFY b int NOT NULL AFTER id",
		"INSERT INTO `"+db.Database+"`.resumed (id, a, b) VALUES (3, 50, 60)")
	resumed := openStream(t, ctx, db, "resumed", 62491, stream.positions)
	if err := resumed.until(t, ctx, "3"); err == nil || !strings.Contains(err.Error(), "logged with columns") || !strings.Contains(err.Error(), "resync") {
		t.Fatalf("err = %v, want the change logged in the old order refused", err)
	}
}

// Only binlog_row_metadata=FULL names a change's columns, without which a
// resumed worker cannot tell a change logged before a reorder of columns of
// one type. A stream refuses to open without it, and refuses a change logged
// after the server was set back.
func TestMySQLContinuousRequiresRowMetadata(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	exec := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := db.RootDB.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	exec("CREATE TABLE `" + db.Database + "`.named (id bigint PRIMARY KEY, a int NOT NULL, b int NOT NULL)")
	stream := openStream(t, ctx, db, "named", 62500, nil)
	exec("SET GLOBAL binlog_row_metadata = MINIMAL", "INSERT INTO `"+db.Database+"`.named VALUES (1, 10, 20)")
	t.Cleanup(func() { _, _ = db.RootDB.ExecContext(context.Background(), "SET GLOBAL binlog_row_metadata = FULL") })
	if err := stream.until(t, ctx, "1"); err == nil || !strings.Contains(err.Error(), "without column names") {
		t.Fatalf("err = %v, want a change without column names refused", err)
	}
	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "snapshot_mode": "none", "server_id": 62501})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
		Resources:      []string{"named"},
		Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "named", Generation: 1, Token: 2},
		CheckAuthority: func(context.Context) error { return nil },
	})
	if err == nil {
		_ = session.Close(ctx)
	}
	if err == nil || !strings.Contains(err.Error(), "binlog_row_metadata is MINIMAL") {
		t.Fatalf("open = %v, want a refusal without binlog_row_metadata=FULL", err)
	}
}

// A lost dump connection after an XID must end the session. Reopening from
// the certified set skips that transaction and delivers the next one.
func TestMySQLContinuousDisconnectAfterCommit(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	exec := func(query string) {
		t.Helper()
		if _, err := db.DB.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE reconnect (id bigint PRIMARY KEY, v text NOT NULL)")
	first := openStream(t, ctx, db, "reconnect", 62502, nil)
	exec("INSERT INTO reconnect VALUES (1, 'first')")
	if err := first.until(t, ctx, "1"); err != nil {
		t.Fatal(err)
	}
	var id uint64
	if err := db.RootDB.QueryRowContext(ctx, "SELECT ID FROM information_schema.PROCESSLIST WHERE COMMAND LIKE 'Binlog Dump%'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RootDB.ExecContext(ctx, fmt.Sprintf("KILL CONNECTION %d", id)); err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO reconnect VALUES (2, 'second')")
	if err := first.until(t, ctx, "2"); err == nil || ctx.Err() != nil {
		t.Fatalf("want a disconnect before row 2, got %v", err)
	}
	if len(first.positions) == 0 {
		t.Fatal("missing certified position")
	}
	next := openStream(t, ctx, db, "reconnect", 62503, first.positions)
	if err := next.until(t, ctx, "2"); err != nil {
		t.Fatal(err)
	}
	if rows := testutil.DataRecords(next.out.Records); len(rows) != 1 || rows[0].ID != "2" {
		t.Fatalf("resumed rows = %+v, want only row 2", rows)
	}
}
