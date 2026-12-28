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

// forEachVersion runs test against every supported MariaDB version.
func forEachVersion(t *testing.T, test func(*testing.T, *testcontainers.MariaDB)) {
	t.Helper()
	for _, version := range testcontainers.MariaDBVersions {
		t.Run(version.Name, func(t *testing.T) { test(t, testcontainers.SharedMariaDB(t, version)) })
	}
}

// mariadbAdapter runs the shared CDC suite against the MariaDB source.
type mariadbAdapter struct {
	db *testcontainers.MariaDB
	// key is the id column's type, and idOf the expression that makes one
	// from an integer.
	key, idOf string
	// pageSize sets the window size, a hundred pages of it, 1 when zero.
	pageSize  int
	windowMiB int
	// wide makes value a longtext that holds 20 KB in every fourth row.
	wide bool
}

var (
	_ cdcsuite.Adapter = mariadbAdapter{}
	_ cdcsuite.Staller = mariadbAdapter{}
	_ cdcsuite.Evolver = mariadbAdapter{}
)

// serverIDs gives every source its own replica identity: the server drops a
// replica's connection when another connects with the same one.
var serverIDs atomic.Uint32

func init() { serverIDs.Store(1000) }

// As for MySQL, the binlog's head admits a commit that waits for a
// semi-synchronous replica, and windows wait for readers to see it.
func TestMariaDBContinuousCDCSuite(t *testing.T) {
	// The versions have a server each, so their suites run side by side, which
	// keeps the package well inside its time limit.
	for _, version := range testcontainers.MariaDBVersions {
		t.Run(version.Name, func(t *testing.T) {
			t.Parallel()
			db := testcontainers.SharedMariaDB(t, version)
			cdcsuite.Run(t, mariadbAdapter{db: db, key: "bigint"}, cdcsuite.Options{Rows: 600, StallUnordered: true})
		})
	}
}

// A text key MariaDB orders by its collation merges every window.
func TestMariaDBContinuousCDCSuiteCollatedKey(t *testing.T) {
	db := testcontainers.SharedMariaDB(t, testcontainers.MariaDBVersions[0])
	cdcsuite.Run(t, mariadbAdapter{db: db, key: "varchar(20)", idOf: "LPAD(%s, 12, '0')"}, cdcsuite.Options{Rows: 600, StallUnordered: true})
}

// Three large values fit in a 64 MiB window. The fourth only overflows on
// replay, and its update belongs to the binlog.
func TestMariaDBContinuousCDCWindowOverflowReplay(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		a := mariadbAdapter{db: db, key: "bigint", wide: true}
		cdcsuite.RunWindowOverflow(t, a, func(table string, first, last int) {
			t.Helper()
			if _, err := a.db.DB.ExecContext(t.Context(), "UPDATE "+table+" SET value = REPEAT('a', 15000000) WHERE id BETWEEN ? AND ?", first, last); err != nil {
				t.Fatal(err)
			}
		})
	})
}

func TestMariaDBContinuousCDCWindowResizeReplay(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		initial := mariadbAdapter{db: db, key: "bigint", pageSize: 2}
		resumed := initial
		resumed.pageSize = 1
		cdcsuite.RunWindowResize(t, initial, resumed, 200)
	})
}

// emptyBinlog is a server whose binlog records nothing yet, as one is just
// after binary logging is turned on: its GTID position is empty.
type emptyBinlog struct{ mariadbAdapter }

func (a emptyBinlog) CreateTable(ctx context.Context, table string, rows int) error {
	if err := a.mariadbAdapter.CreateTable(ctx, table, rows); err != nil {
		return err
	}
	_, err := a.db.RootDB.ExecContext(ctx, "RESET MASTER")
	return err
}

// The initial copy plans its windows from an empty position.
func TestMariaDBContinuousCDCStartsAtAnEmptyPosition(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		a := emptyBinlog{mariadbAdapter{db: db, key: "bigint", pageSize: 2}}
		cdcsuite.RunWindowResize(t, a, a, 200)
	})
}

// The first 400 wide rows occupy about 2 MiB. Retrying their landed window with
// a 1 MiB cap must keep the original cut until certification.
func TestMariaDBContinuousCDCWindowByteResizeReplay(t *testing.T) {
	forEachVersion(t, func(t *testing.T, db *testcontainers.MariaDB) {
		initial := mariadbAdapter{db: db, key: "bigint", pageSize: 4, wide: true, windowMiB: 8}
		resumed := initial
		resumed.windowMiB = 1
		cdcsuite.RunWindowResize(t, initial, resumed, 400)
	})
}

func (a mariadbAdapter) NewSource(t *testing.T, ctx context.Context) filament.StreamSource {
	t.Helper()
	src := mysqlsource.NewMariaDB()
	// A window reads a hundred pages of a row each.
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

func (a mariadbAdapter) id(expression string) string {
	if a.idOf == "" {
		return expression
	}
	return fmt.Sprintf(a.idOf, expression)
}

func (a mariadbAdapter) CreateTable(ctx context.Context, table string, rows int) error {
	value, seed := "varchar(255)", "RPAD('old', 200, 'x')"
	if a.wide {
		value, seed = "longtext", "IF(seq % 4 = 0, RPAD('old', 20000, 'w'), RPAD('old', 200, 'x'))"
	}
	statements := []string{fmt.Sprintf("CREATE TABLE `%s` (id %s NOT NULL, value %s NOT NULL, note varchar(255) NOT NULL DEFAULT '', PRIMARY KEY (id))", table, a.key, value)}
	if rows > 0 {
		// The sequence engine names a table for the numbers it holds.
		statements = append(statements, fmt.Sprintf("INSERT INTO `%s` (id, value) SELECT %s, %s FROM seq_0_to_%d ORDER BY seq", table, a.id("seq"), seed, rows-1))
	}
	for _, statement := range statements {
		if _, err := a.db.DB.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("%s: %w", statement, err)
		}
	}
	return nil
}

// Begin reads committed rows, which takes no gap locks. The suite holds
// transactions open beside others that insert next to their rows.
func (a mariadbAdapter) Begin(ctx context.Context) (cdcsuite.Tx, error) {
	tx, err := a.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	return &mariadbTx{a: a, tx: tx}, err
}

// mariadbTx keeps its statements. A duplicate-key check still locks the next
// key, so transactions that insert beside each other can deadlock. MariaDB then
// rolls the whole transaction back, and it runs again, as a client would.
type mariadbTx struct {
	a     mariadbAdapter
	tx    *sql.Tx
	table string
	ops   []cdcsuite.Op
}

func (t *mariadbTx) Apply(ctx context.Context, table string, op cdcsuite.Op) error {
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
func (t *mariadbTx) again(ctx context.Context) error {
	_ = t.tx.Rollback()
	tx, err := t.a.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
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

func (t *mariadbTx) apply(ctx context.Context, table string, op cdcsuite.Op) error {
	name, id := "`"+table+"`", t.a.id("?")
	where := " WHERE id = " + id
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
	// A touch that sets the note it has changes nothing, and MariaDB counts
	// only changed rows.
	if n, err := result.RowsAffected(); err != nil || (n != 1 && op.Kind != cdcsuite.Touch) {
		return fmt.Errorf("%d rows affected: %w", n, err)
	}
	return nil
}

func (t *mariadbTx) End(_ context.Context, commit bool) error {
	if commit {
		return t.tx.Commit()
	}
	return t.tx.Rollback()
}

func (a mariadbAdapter) Rows(ctx context.Context, table string) (map[string]string, error) {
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
func (a mariadbAdapter) Stall(ctx context.Context) (func() error, error) {
	set := func(ctx context.Context, statements ...string) error {
		for _, statement := range statements {
			if _, err := a.db.RootDB.ExecContext(ctx, statement); err != nil && !strings.Contains(err.Error(), "already exists") {
				return fmt.Errorf("%s: %w", statement, err)
			}
		}
		return nil
	}
	err := set(ctx,
		"SET GLOBAL rpl_semi_sync_master_wait_point = AFTER_SYNC",
		"SET GLOBAL rpl_semi_sync_master_wait_no_slave = ON",
		"SET GLOBAL rpl_semi_sync_master_timeout = 600000",
		"SET GLOBAL rpl_semi_sync_master_enabled = ON",
	)
	// The release runs in cleanup, after the test's context may be done, so it
	// keeps a deadline of its own.
	return func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return set(ctx, "SET GLOBAL rpl_semi_sync_master_enabled = OFF", "SET GLOBAL rpl_semi_sync_master_timeout = 10000")
	}, err
}

// AddColumn leaves the binlog written before it with fewer columns.
func (a mariadbAdapter) AddColumn(ctx context.Context, table string) error {
	_, err := a.db.DB.ExecContext(ctx, "ALTER TABLE `"+table+"` ADD COLUMN extra int DEFAULT 7")
	return err
}

func (mariadbAdapter) BaselineCodec() string { return mysqlsource.MariaDBBaselineCodec }

// Cleanup drops the stream's tables. A binlog reader leaves nothing behind.
func (a mariadbAdapter) Cleanup(ctx context.Context, table string) {
	for _, suffix := range []string{"", "_b", "_c"} {
		_, _ = a.db.DB.ExecContext(ctx, "DROP TABLE IF EXISTS `"+table+suffix+"`")
	}
}
