//go:build integration

package cdc_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	mssql "github.com/microsoft/go-mssqldb"

	"github.com/galaxy-io/filament"
	source "github.com/galaxy-io/filament/connectors/sqlserver/source"
	"github.com/galaxy-io/filament/tests/integration/cdcsuite"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

// sqlserverAdapter runs the shared CDC suite against the SQL Server source.
type sqlserverAdapter struct {
	ms *testcontainers.MSSQL
	// key is the id column's type, and idOf the expression that makes one
	// from an integer.
	key, idOf string
	// windowRows is how many rows a window reads, 100 when zero.
	windowRows int
	// extra is more source configuration.
	extra map[string]any
	// composite leads the key with a constant column.
	composite bool
}

var (
	_ cdcsuite.Adapter = sqlserverAdapter{}
	_ cdcsuite.Evolver = sqlserverAdapter{}
)

// No SQL Server window owes a merge. Each suite runs on a server of its own,
// so they run alongside each other.
func TestSQLServerContinuousCDCSuite(t *testing.T) {
	t.Parallel()
	longSuite(t)
	cdcsuite.Run(t, sqlserverAdapter{ms: cdcServer(t), key: "bigint"}, cdcsuite.Options{Rows: 600})
}

// A collated text key merges every window.
func TestSQLServerContinuousCDCSuiteCollatedKey(t *testing.T) {
	t.Parallel()
	longSuite(t)
	cdcsuite.Run(t, sqlserverAdapter{ms: cdcServer(t), key: "varchar(20)", idOf: "RIGHT(REPLICATE('0', 12) + CAST(%s AS varchar(20)), 12)"}, cdcsuite.Options{Rows: 600})
}

// longSuite skips a suite unless FILAMENT_CDC_SUITES is set. Capture copies
// the log behind the database, so each window a suite reads waits on a
// capture scan, and the suites take longer than the package's time limit.
func longSuite(t *testing.T) {
	t.Helper()
	if os.Getenv("FILAMENT_CDC_SUITES") == "" {
		t.Skip("set FILAMENT_CDC_SUITES=1 to run the SQL Server CDC suites")
	}
}

// cdcServer starts SQL Server with CDC enabled on the test database, and a
// capture job that scans the log again as soon as a scan ends, so a window
// waiting on an idle scan lands quickly.
func cdcServer(t *testing.T) *testcontainers.MSSQL {
	t.Helper()
	// Each server takes gigabytes, and too many at once time out starting
	// capture. Cleanups run last first, so the slot frees once the server
	// stops.
	servers <- struct{}{}
	t.Cleanup(func() { <-servers })
	ms := testcontainers.MSSQLContainer(t)
	// go-mssqldb's connection timeout bounds every read on a connection, not
	// only the login, and enabling capture on a busy server takes longer than
	// the container's ten seconds.
	ms.DSN = testcontainers.MSSQLDSN(ms.Host, ms.Port, ms.Database, url.Values{"connection timeout": {"60"}})
	db, err := sql.Open("sqlserver", ms.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ms.DB = db
	ctx := t.Context()
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := ms.DB.ExecContext(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	// The first capture instance creates the capture job.
	exec("EXEC sys.sp_cdc_enable_db")
	exec("CREATE TABLE dbo.cdcsuite_seed (id int PRIMARY KEY)")
	exec("EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'cdcsuite_seed', @role_name = NULL")
	exec("EXEC sys.sp_cdc_change_job @job_type = N'capture', @pollinginterval = 0")
	// The job may not have started yet, or may start between the two calls.
	_, _ = ms.DB.ExecContext(ctx, "EXEC sys.sp_cdc_stop_job @job_type = N'capture'")
	_, _ = ms.DB.ExecContext(ctx, "EXEC sys.sp_cdc_start_job @job_type = N'capture'")
	for i := 0; ; i++ {
		before := maxLSN(t, ms)
		exec("INSERT INTO dbo.cdcsuite_seed VALUES (@p1)", i)
		deadline := time.Now().Add(20 * time.Second)
		for maxLSN(t, ms) == before && time.Now().Before(deadline) {
			time.Sleep(200 * time.Millisecond)
		}
		if maxLSN(t, ms) != before {
			// Suites run side by side, each with a server that would
			// otherwise size itself to most of the machine.
			exec("EXEC sys.sp_configure N'show advanced options', 1")
			exec("RECONFIGURE")
			exec("EXEC sys.sp_configure N'max server memory (MB)', 4096")
			exec("RECONFIGURE")
			return ms
		}
		if i == 5 {
			t.Fatal("the capture job never started")
		}
		_, _ = ms.DB.ExecContext(ctx, "EXEC sys.sp_cdc_start_job @job_type = N'capture'")
	}
}

func maxLSN(t *testing.T, ms *testcontainers.MSSQL) string {
	t.Helper()
	var raw []byte
	if err := ms.DB.QueryRowContext(t.Context(), "SELECT sys.fn_cdc_get_max_lsn()").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", raw)
}

func (a sqlserverAdapter) NewSource(t *testing.T, ctx context.Context) filament.StreamSource {
	t.Helper()
	cfg := map[string]any{"connection_method": "url", "dsn": a.ms.DSN, "replication": "cdc", "shard_rows": a.rows(), "manage_capture": false}
	for k, v := range a.extra {
		cfg[k] = v
	}
	src := source.New()
	if err := src.Configure(ctx, filament.NewConfig(cfg)); err != nil {
		t.Fatal(err)
	}
	return src
}

func (a sqlserverAdapter) rows() int {
	if a.windowRows > 0 {
		return a.windowRows
	}
	return 100
}

func (a sqlserverAdapter) id(expression string) string {
	if a.idOf == "" {
		return expression
	}
	return fmt.Sprintf(a.idOf, expression)
}

// CreateTable creates the table with a capture instance, and waits until
// capture has set where the instance begins.
func (a sqlserverAdapter) CreateTable(ctx context.Context, table string, rows int) error {
	columns, key := "", "id"
	if a.composite {
		columns, key = "region int NOT NULL DEFAULT 3, ", "region, id"
	}
	statements := []string{
		fmt.Sprintf("CREATE TABLE dbo.[%s] (%sid %s NOT NULL, value varchar(255) NOT NULL, note varchar(255) NOT NULL DEFAULT '', PRIMARY KEY (%s))", table, columns, a.key, key),
	}
	if rows > 0 {
		statements = append(statements, fmt.Sprintf(`WITH n AS (SELECT TOP (%d) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) - 1 AS n FROM sys.all_columns a CROSS JOIN sys.all_columns b)
INSERT INTO dbo.[%s] (id, value) SELECT %s, 'old' + REPLICATE('x', 197) FROM n ORDER BY n`, rows, table, a.id("n")))
	}
	statements = append(statements, fmt.Sprintf("EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'%s', @role_name = NULL", table))
	for i, statement := range statements {
		if i == len(statements)-1 {
			// SQL Server fails capture enables that run at once.
			enabling.Lock()
		}
		_, err := a.ms.DB.ExecContext(ctx, statement)
		if i == len(statements)-1 {
			enabling.Unlock()
		}
		if err != nil {
			return fmt.Errorf("%s: %w", statement, err)
		}
	}
	return awaitInstance(ctx, a.ms.DB, table)
}

// servers bounds the SQL Server containers the package runs at once.
var servers = make(chan struct{}, 3)

// enabling runs one capture enable at a time.
var enabling sync.Mutex

// awaitInstance waits until every capture instance of table has a low
// endpoint, which capture sets on its next scan.
func awaitInstance(ctx context.Context, db *sql.DB, table string) error {
	deadline := time.Now().Add(time.Minute)
	for {
		var pending int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM cdc.change_tables WHERE source_object_id = OBJECT_ID(@p1) AND start_lsn IS NULL", "dbo."+table).Scan(&pending); err != nil {
			return err
		}
		if pending == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("capture never started %s", table)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (a sqlserverAdapter) Begin(ctx context.Context) (cdcsuite.Tx, error) {
	tx, err := a.ms.DB.BeginTx(ctx, nil)
	return &sqlserverTx{a: a, tx: tx}, err
}

// sqlserverTx keeps its statements. Transactions that change rows beside each
// other can deadlock, and SQL Server then rolls the loser back. It runs again,
// as a client would.
type sqlserverTx struct {
	a    sqlserverAdapter
	tx   *sql.Tx
	done []appliedOp
}

// appliedOp is a statement a transaction ran, on its table.
type appliedOp struct {
	table string
	op    cdcsuite.Op
}

func (t *sqlserverTx) Apply(ctx context.Context, table string, op cdcsuite.Op) error {
	err := t.apply(ctx, table, op)
	for attempt := 0; isDeadlock(err) && attempt < 10; attempt++ {
		err = t.again(ctx)
		if err == nil {
			err = t.apply(ctx, table, op)
		}
	}
	if err == nil {
		t.done = append(t.done, appliedOp{table, op})
	}
	return err
}

// again replays the statements a deadlock rolled back.
func (t *sqlserverTx) again(ctx context.Context) error {
	_ = t.tx.Rollback()
	tx, err := t.a.ms.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	t.tx = tx
	for _, d := range t.done {
		if err := t.apply(ctx, d.table, d.op); err != nil {
			return err
		}
	}
	return nil
}

func isDeadlock(err error) bool {
	var ms mssql.Error
	return errors.As(err, &ms) && ms.Number == 1205
}

func (t *sqlserverTx) apply(ctx context.Context, table string, op cdcsuite.Op) error {
	name, id := "dbo.["+table+"]", t.a.id("@p2")
	where := " WHERE id = " + id
	if t.a.composite {
		// The whole key, or the statement scans past rows others lock.
		where = " WHERE region = 3 AND id = " + id
	}
	var statement string
	var args []any
	switch op.Kind {
	case cdcsuite.Savepoint:
		_, err := t.tx.ExecContext(ctx, "SAVE TRANSACTION s")
		return err
	case cdcsuite.Undo:
		_, err := t.tx.ExecContext(ctx, "ROLLBACK TRANSACTION s")
		return err
	case cdcsuite.Insert:
		statement, args = "INSERT INTO "+name+" (id, value) VALUES ("+id+", @p1)", []any{op.Value, op.ID}
	case cdcsuite.Update:
		statement, args = "UPDATE "+name+" SET value = @p1"+where, []any{op.Value, op.ID}
	case cdcsuite.Touch:
		statement, args = "UPDATE "+name+" SET note = @p1"+where, []any{op.Value, op.ID}
	case cdcsuite.Delete:
		statement, args = "DELETE FROM "+name+strings.Replace(where, "@p2", "@p1", 1), []any{op.ID}
	case cdcsuite.Rekey:
		statement, args = "UPDATE "+name+" SET id = "+t.a.id("@p1")+where, []any{op.To, op.ID}
	default:
		return fmt.Errorf("unknown statement %q", op.Kind)
	}
	result, err := t.tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("%d rows affected: %w", n, err)
	}
	return nil
}

func (t *sqlserverTx) End(_ context.Context, commit bool) error {
	if commit {
		return t.tx.Commit()
	}
	return t.tx.Rollback()
}

// Rows reads ids as the source emits them: an integer as its digits, text as
// it is.
func (a sqlserverAdapter) Rows(ctx context.Context, table string) (map[string]string, error) {
	rows, err := a.ms.DB.QueryContext(ctx, "SELECT CAST(id AS varchar(40)), value FROM dbo.["+table+"]")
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

// AddColumn adds a column and a second capture instance that captures it, as
// an administrator must. The first instance keeps the changes made before it.
func (a sqlserverAdapter) AddColumn(ctx context.Context, table string) error {
	for _, statement := range []string{
		"ALTER TABLE dbo.[" + table + "] ADD extra int NULL DEFAULT 7",
		fmt.Sprintf("EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'%s', @capture_instance = N'%s_v2', @role_name = NULL", table, table),
	} {
		if _, err := a.ms.DB.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("%s: %w", statement, err)
		}
	}
	return awaitInstance(ctx, a.ms.DB, table)
}

func (sqlserverAdapter) BaselineCodec() string { return source.BaselineCodec }

// Cleanup drops the stream's tables, and their capture instances with them.
func (a sqlserverAdapter) Cleanup(ctx context.Context, table string) {
	for _, suffix := range []string{"", "_b", "_c"} {
		_, _ = a.ms.DB.ExecContext(ctx, "EXEC sys.sp_cdc_disable_table @source_schema = N'dbo', @source_name = @p1, @capture_instance = N'all'", table+suffix)
		_, _ = a.ms.DB.ExecContext(ctx, "DROP TABLE IF EXISTS dbo.["+table+suffix+"]")
	}
}
