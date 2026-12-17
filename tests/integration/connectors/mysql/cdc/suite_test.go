//go:build integration

package cdc_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/integration/cdcsuite"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// mysqlAdapter runs the shared CDC suite against the MySQL source.
type mysqlAdapter struct {
	db *testcontainers.MySQL
	// key is the id column's type, and idOf the expression that makes one
	// from an integer.
	key, idOf string
	// composite leads the key with a constant column.
	composite bool
	// pageSize sets the window size, a hundred pages of it, 1 when zero.
	pageSize  int
	windowMiB int
	// partition ends the table's definition, to partition it.
	partition string
	// wide makes value a longtext that holds 20 KB in every fourth row.
	wide bool
	// unique adds a column with a unique index of its own.
	unique bool
	// writer, when set, makes the suite's changes: a pool whose sessions log
	// their transactions differently.
	writer *sql.DB
}

func (a mysqlAdapter) writes() *sql.DB {
	if a.writer != nil {
		return a.writer
	}
	return a.db.DB
}

var (
	_ cdcsuite.Adapter = mysqlAdapter{}
	_ cdcsuite.Staller = mysqlAdapter{}
	_ cdcsuite.Evolver = mysqlAdapter{}
)

// serverIDs gives every source its own replica identity: the server drops a
// replica's connection when another connects with the same one.
var serverIDs atomic.Uint32

func init() { serverIDs.Store(1000) }

// No MySQL window owes a merge. gtid_executed, the binlog's head, admits a
// semi-synchronous commit once readers see it, so windows read on during a
// stall.
func TestMySQLContinuousCDCSuite(t *testing.T) {
	cdcsuite.Run(t, mysqlAdapter{db: suiteServer(t), key: "bigint"}, cdcsuite.Options{Rows: 600, StallUnordered: true})
}

// Three large values fit in a 64 MiB window. The fourth only overflows
// on replay, and its update belongs to the binlog.
func TestMySQLContinuousCDCWindowOverflowReplay(t *testing.T) {
	a := mysqlAdapter{db: suiteServer(t), key: "bigint", wide: true}
	cdcsuite.RunWindowOverflow(t, a, func(table string, first, last int) {
		t.Helper()
		if _, err := a.db.DB.ExecContext(t.Context(), "UPDATE "+table+" SET value = REPEAT('a', 17000000) WHERE id BETWEEN ? AND ?", first, last); err != nil {
			t.Fatal(err)
		}
	})
}

func TestMySQLContinuousCDCWindowResizeReplay(t *testing.T) {
	initial := mysqlAdapter{db: suiteServer(t), key: "bigint", pageSize: 2}
	resumed := initial
	resumed.pageSize = 1
	cdcsuite.RunWindowResize(t, initial, resumed, 200)
}

// The first 400 wide rows occupy about 2 MiB. Retrying their landed
// window with a 1 MiB cap must keep the original cut until certification.
func TestMySQLContinuousCDCWindowByteResizeReplay(t *testing.T) {
	initial := mysqlAdapter{db: suiteServer(t), key: "bigint", pageSize: 4, wide: true, windowMiB: 8}
	resumed := initial
	resumed.windowMiB = 1
	cdcsuite.RunWindowResize(t, initial, resumed, 400)
}

// emptyBinlog is a server that has logged no transaction yet, as one is just
// after GTIDs are turned on: its executed set is empty.
type emptyBinlog struct{ mysqlAdapter }

func (a emptyBinlog) CreateTable(ctx context.Context, table string, rows int) error {
	if err := a.mysqlAdapter.CreateTable(ctx, table, rows); err != nil {
		return err
	}
	_, err := a.db.RootDB.ExecContext(ctx, "RESET BINARY LOGS AND GTIDS")
	return err
}

// The initial copy plans its windows from an empty position.
func TestMySQLContinuousCDCStartsAtAnEmptyPosition(t *testing.T) {
	a := emptyBinlog{mysqlAdapter{db: suiteServer(t), key: "bigint", pageSize: 2}}
	cdcsuite.RunWindowResize(t, a, a, 200)
}

// A collated text key merges every window.
func TestMySQLContinuousCDCSuiteCollatedKey(t *testing.T) {
	cdcsuite.Run(t, mysqlAdapter{db: suiteServer(t), key: "varchar(20)", idOf: "LPAD(%s, 12, '0')"}, cdcsuite.Options{Rows: 600, StallUnordered: true})
}

// suiteServer logs column names, which a destination that keeps its rows needs
// for the deletes logged before a column was added.
func suiteServer(t *testing.T) *testcontainers.MySQL {
	t.Helper()
	db := testcontainers.SharedMySQL(t)
	if _, err := db.RootDB.ExecContext(t.Context(), "SET GLOBAL binlog_row_metadata = FULL"); err != nil {
		t.Fatal(err)
	}
	return db
}

func (a mysqlAdapter) NewSource(t *testing.T, ctx context.Context) filament.StreamSource {
	t.Helper()
	src := mysqlsource.New()
	cfg := map[string]any{
		"dsn": a.db.DSN, "replication": "cdc", "page_size": max(a.pageSize, 1), "server_id": int(serverIDs.Add(1)),
	}
	if a.windowMiB != 0 {
		cfg["window_mib"] = a.windowMiB
	}
	if err := src.Configure(ctx, filament.NewConfig(cfg)); err != nil {
		t.Fatal(err)
	}
	return src
}

func (a mysqlAdapter) id(expression string) string {
	if a.idOf == "" {
		return expression
	}
	return fmt.Sprintf(a.idOf, expression)
}

func (a mysqlAdapter) CreateTable(ctx context.Context, table string, rows int) error {
	conn, err := a.db.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	columns, key, value, seed := "", "id", "varchar(255)", "RPAD('old', 200, 'x')"
	if a.composite {
		columns, key = "region int NOT NULL DEFAULT 3, ", "region, id"
	}
	if a.wide {
		value, seed = "longtext", "IF(n % 4 = 0, RPAD('old', 20000, 'w'), RPAD('old', 200, 'x'))"
	}
	extra, into, from := "", "id, value", ""
	if a.unique {
		extra, into, from = ", code varchar(40) NULL, UNIQUE KEY (code)", "id, value, code", ", CONCAT('c', n)"
	}
	statements := []string{
		fmt.Sprintf("CREATE TABLE `%s` (%sid %s NOT NULL, value %s NOT NULL, note varchar(255) NOT NULL DEFAULT ''%s, PRIMARY KEY (%s))%s", table, columns, a.key, value, extra, key, a.partition),
	}
	if rows > 0 {
		statements = append(statements,
			"SET SESSION cte_max_recursion_depth = 1000000",
			fmt.Sprintf("INSERT INTO `%s` (%s) WITH RECURSIVE g(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM g WHERE n < %d) SELECT %s, %s%s FROM g ORDER BY n", table, into, rows-1, a.id("n"), seed, from))
	}
	for _, statement := range statements {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("%s: %w", statement, err)
		}
	}
	return nil
}

// Begin reads committed rows, which takes no gap locks. The suite holds
// transactions open beside others that insert next to their rows.
func (a mysqlAdapter) Begin(ctx context.Context) (cdcsuite.Tx, error) {
	tx, err := a.writes().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	return &mysqlTx{a: a, tx: tx}, err
}

// mysqlTx keeps its statements. A duplicate-key check still locks the next
// key, so transactions that insert beside each other can deadlock. MySQL then
// rolls the whole transaction back, and it runs again, as a client would.
type mysqlTx struct {
	a     mysqlAdapter
	tx    *sql.Tx
	table string
	ops   []cdcsuite.Op
}

func (t *mysqlTx) Apply(ctx context.Context, table string, op cdcsuite.Op) error {
	err := t.apply(ctx, table, op)
	for attempt := 0; isDeadlock(err) && attempt < 10; attempt++ {
		err = t.again(ctx)
		if err == nil {
			err = t.apply(ctx, table, op)
		}
	}
	if err == nil {
		t.table, t.ops = table, append(t.ops, op)
	}
	return err
}

// again replays the statements a deadlock rolled back.
func (t *mysqlTx) again(ctx context.Context) error {
	_ = t.tx.Rollback()
	tx, err := t.a.writes().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	t.tx = tx
	for _, op := range t.ops {
		if err := t.apply(ctx, t.table, op); err != nil {
			return err
		}
	}
	return nil
}

func isDeadlock(err error) bool {
	var my *mysqldriver.MySQLError
	return errors.As(err, &my) && my.Number == 1213
}

func (t *mysqlTx) apply(ctx context.Context, table string, op cdcsuite.Op) error {
	name, id := "`"+table+"`", t.a.id("?")
	where := " WHERE id = " + id
	if t.a.composite {
		// The whole key, or the statement scans past rows others lock.
		where = " WHERE region = 3 AND id = " + id
	}
	var statement string
	var args []any
	switch op.Kind {
	case cdcsuite.Savepoint:
		_, err := t.tx.ExecContext(ctx, "SAVEPOINT s")
		return err
	case cdcsuite.Undo:
		_, err := t.tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT s")
		return err
	case cdcsuite.Insert:
		statement, args = "INSERT INTO "+name+" (id, value) VALUES ("+id+", ?)", []any{op.ID, op.Value}
	case cdcsuite.Update:
		statement, args = "UPDATE "+name+" SET value = ?"+where, []any{op.Value, op.ID}
	case cdcsuite.Touch:
		statement, args = "UPDATE "+name+" SET note = ?"+where, []any{op.Value, op.ID}
	case cdcsuite.Delete:
		statement, args = "DELETE FROM "+name+where, []any{op.ID}
	case cdcsuite.Rekey:
		statement, args = "UPDATE "+name+" SET id = "+id+where, []any{op.To, op.ID}
	default:
		return fmt.Errorf("unknown statement %q", op.Kind)
	}
	result, err := t.tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	// A touch that sets the note it has changes nothing, and MySQL counts
	// only changed rows.
	if n, err := result.RowsAffected(); err != nil || (n != 1 && op.Kind != cdcsuite.Touch) {
		return fmt.Errorf("%d rows affected: %w", n, err)
	}
	return nil
}

func (t *mysqlTx) End(_ context.Context, commit bool) error {
	if commit {
		return t.tx.Commit()
	}
	return t.tx.Rollback()
}

func (a mysqlAdapter) Rows(ctx context.Context, table string) (map[string]string, error) {
	rows, err := a.db.DB.QueryContext(ctx, "SELECT CAST(id AS CHAR), value FROM `"+table+"`")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	got := map[string]string{}
	for rows.Next() {
		var id, value string
		if err := rows.Scan(&id, &value); err != nil {
			return nil, err
		}
		got[id] = value
	}
	return got, rows.Err()
}

// Stall makes commits wait for a semi-synchronous replica that does not
// exist. The binlog carries them by then, and no snapshot sees them until the
// wait ends.
func (a mysqlAdapter) Stall(ctx context.Context) (func() error, error) {
	set := func(ctx context.Context, statements ...string) error {
		for _, statement := range statements {
			if _, err := a.db.RootDB.ExecContext(ctx, statement); err != nil && !strings.Contains(err.Error(), "already exists") {
				return fmt.Errorf("%s: %w", statement, err)
			}
		}
		return nil
	}
	err := set(ctx,
		"INSTALL PLUGIN rpl_semi_sync_source SONAME 'semisync_source.so'",
		"SET GLOBAL rpl_semi_sync_source_wait_point = AFTER_SYNC",
		"SET GLOBAL rpl_semi_sync_source_wait_no_replica = ON",
		"SET GLOBAL rpl_semi_sync_source_timeout = 600000",
		"SET GLOBAL rpl_semi_sync_source_enabled = ON",
	)
	// The release runs in cleanup, after the test's context may be done, so it
	// keeps a deadline of its own.
	return func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return set(ctx, "SET GLOBAL rpl_semi_sync_source_enabled = OFF")
	}, err
}

// AddColumn leaves the binlog written before it with fewer columns.
func (a mysqlAdapter) AddColumn(ctx context.Context, table string) error {
	_, err := a.db.DB.ExecContext(ctx, "ALTER TABLE `"+table+"` ADD COLUMN extra int DEFAULT 7")
	return err
}

func (mysqlAdapter) BaselineCodec() string { return mysqlsource.BaselineCodec }

// Cleanup drops the stream's tables. A binlog reader leaves nothing behind.
func (a mysqlAdapter) Cleanup(ctx context.Context, table string) {
	for _, suffix := range []string{"", "_b", "_c"} {
		_, _ = a.db.DB.ExecContext(ctx, "DROP TABLE IF EXISTS `"+table+suffix+"`")
	}
}
