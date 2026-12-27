//go:build integration

package cdc_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	source "github.com/galaxy-io/filament/connectors/sqlserver/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
)

// A stream with no baseline reads committed transactions whole, replays what
// was not certified, ends at a statement that changed its table's columns,
// and refuses a position cleanup removed.
func TestSQLServerContinuousTransactionsAndResume(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	exec(t, ctx, ms.DB, `CREATE TABLE dbo.continuous_rows (id bigint PRIMARY KEY, name nvarchar(100) NOT NULL)`, `INSERT INTO dbo.continuous_rows VALUES (1, N'baseline')`)
	enableCapture(t, ctx, ms.DB, "continuous_rows")
	src := newSource(t, ctx, ms.DSN, map[string]any{"snapshot_mode": "none"})
	opts := filament.StreamOpenOpts{
		Resources:      []string{"continuous_rows"},
		Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "continuous-test", Generation: 1, Token: 1},
		CheckAuthority: func(context.Context) error { return nil },
	}
	var out *collector
	open := func() filament.StreamSession {
		t.Helper()
		out = &collector{}
		t.Cleanup(out.Release)
		session, err := src.OpenStream(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close(context.Background()) })
		return session
	}
	read := func(session filament.StreamSession, want int) filament.Coverage {
		t.Helper()
		before := len(out.Records)
		out.controls = nil
		// A read can end between transactions before the epoch does, and
		// the epoch's position comes with a later read.
		var coverage filament.Coverage
		for range 30 {
			var err error
			if coverage, err = session.Read(ctx, out, filament.Boundary{MaxRecords: 1, MaxWait: time.Second}); err != nil {
				t.Fatal(err)
			}
			if len(coverage.Positions) == 0 {
				continue
			}
			if want == 0 || len(testutil.DataRecords(out.Records[before:])) >= want {
				break
			}
			if err := session.Acknowledge(ctx, coverage); err != nil {
				t.Fatal(err)
			}
		}
		if len(coverage.Positions) == 0 {
			t.Fatal("no read reported a position")
		}
		if records := testutil.DataRecords(out.Records[before:]); len(records) != want {
			t.Fatalf("got %d rows, want %d: %#v", len(records), want, records)
		}
		return coverage
	}
	session := open()
	// Existing rows are not read. A two-row transaction exceeds the one-record
	// target but stays in one boundary.
	exec(t, ctx, ms.DB, `INSERT INTO dbo.continuous_rows VALUES (2, N'first'), (3, N'first')`)
	first := read(session, 2)
	var txn []filament.ControlKind
	for _, c := range out.controls {
		if c.Kind == filament.TxnBegin || c.Kind == filament.TxnEnd {
			txn = append(txn, c.Kind)
		}
	}
	if len(txn) != 2 || txn[0] != filament.TxnBegin || txn[1] != filament.TxnEnd {
		t.Fatalf("transaction controls = %#v", out.controls)
	}
	if err := session.Acknowledge(ctx, first); err != nil {
		t.Fatal(err)
	}
	exec(t, ctx, ms.DB, `UPDATE dbo.continuous_rows SET name = N'second' WHERE id = 2`)
	second := read(session, 1)
	// Leave this boundary uncertified, as if its destination commit failed.
	if err := session.Close(ctx); err != nil {
		t.Fatal(err)
	}
	opts.CommittedPositions = first.Positions
	opts.Attempt.Token++
	session = open()
	replay := read(session, 1)
	// The replay delivers the same transaction. Its poll may read further
	// through an idle log before the boundary ends, so its position is at or
	// after the first one's. Positions are fixed-width hex LSNs.
	for domain, position := range second.Positions {
		if string(replay.Positions[domain].Value) < string(position.Value) {
			t.Fatalf("replay position %s, want at or after %s", replay.Positions[domain].Value, position.Value)
		}
	}
	if got := columnValue(t, out, "continuous_rows", "2", "name"); got != "second" {
		t.Fatalf("replayed name of 2 = %q, want second", got)
	}
	if err := session.Acknowledge(ctx, replay); err != nil {
		t.Fatal(err)
	}
	opts.CommittedPositions = replay.Positions

	// A statement that leaves the columns alone is read past.
	exec(t, ctx, ms.DB, `CREATE INDEX continuous_rows_name ON dbo.continuous_rows (name)`, `UPDATE dbo.continuous_rows SET name = N'third' WHERE id = 3`)
	if err := session.Acknowledge(ctx, read(session, 1)); err != nil {
		t.Fatal(err)
	}

	// A column added under the session ends it once the changes before it
	// are read.
	before := len(testutil.DataRecords(out.Records))
	exec(t, ctx, ms.DB, `UPDATE dbo.continuous_rows SET name = N'fourth' WHERE id = 3`, `ALTER TABLE dbo.continuous_rows ADD note nvarchar(20) NULL`)
	err := readUntilFailure(t, ctx, session, out)
	if err == nil || !strings.Contains(err.Error(), "changed the columns") || !strings.Contains(err.Error(), "resync") {
		t.Fatalf("read after ALTER = %v", err)
	}
	// The update to third was read before, so an update to 3 after it is the
	// one to fourth.
	fourth := false
	for _, r := range testutil.DataRecords(out.Records)[before:] {
		fourth = fourth || r.Op == filament.OpUpdate && r.ID == "3"
	}
	if !fourth {
		t.Fatal("the update before the statement was not read")
	}
	_ = session.Close(ctx)

	// A position whose changes cleanup removed is refused.
	exec(t, ctx, ms.DB, `INSERT INTO dbo.continuous_rows (id, name) VALUES (9, N'late')`)
	awaitCaptured(t, ctx, ms.DB)
	exec(t, ctx, ms.DB, `DECLARE @lsn binary(10) = sys.fn_cdc_get_max_lsn();
EXEC sys.sp_cdc_cleanup_change_table @capture_instance = N'dbo_continuous_rows', @low_water_mark = @lsn, @threshold = 5000`)
	opts.Attempt.Token++
	if unexpected, err := src.OpenStream(ctx, opts); err == nil || !strings.Contains(err.Error(), "no longer in capture instance") {
		if unexpected != nil {
			_ = unexpected.Close(ctx)
		}
		t.Fatalf("open behind cleanup = %v", err)
	}
}

// readUntilFailure reads and certifies until a read fails, and returns the
// read's failure. A failed acknowledgement fails the test.
func readUntilFailure(t *testing.T, ctx context.Context, session filament.StreamSession, out *collector) error {
	t.Helper()
	for range 60 {
		coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 5000, MaxWait: 500 * time.Millisecond})
		if err != nil {
			return err
		}
		if len(coverage.Positions) > 0 {
			if err := session.Acknowledge(ctx, coverage); err != nil {
				t.Fatal(err)
			}
		}
	}
	return nil
}

// awaitCaptured waits until capture has copied every transaction committed
// so far: it commits a marker on the seed table and waits for capture to copy
// the marker's own commit. Capture reads the log in order.
func awaitCaptured(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	var id int
	if err := db.QueryRowContext(ctx, "INSERT INTO dbo.cdcsuite_seed OUTPUT inserted.id SELECT COALESCE(MAX(id), 0) + 1 FROM dbo.cdcsuite_seed").Scan(&id); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); ; {
		var captured bool
		if err := db.QueryRowContext(ctx, "SELECT CASE WHEN EXISTS (SELECT 1 FROM cdc.dbo_cdcsuite_seed_CT WHERE id = @p1 AND __$start_lsn <= sys.fn_cdc_get_max_lsn()) THEN 1 ELSE 0 END", id).Scan(&captured); err != nil {
			t.Fatal(err)
		}
		if captured {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("capture did not reach the marker")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// A transaction larger than the boundary lands in one epoch, whole, however
// many capture scans it takes.
func TestSQLServerContinuousLargeTransaction(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	exec(t, ctx, ms.DB, `CREATE TABLE dbo.large_txn (id bigint PRIMARY KEY, v varchar(200) NOT NULL)`)
	enableCapture(t, ctx, ms.DB, "large_txn")
	src := newSource(t, ctx, ms.DSN, map[string]any{"snapshot_mode": "none"})
	session, err := src.OpenStream(ctx, streamOpts("large-txn", "large_txn"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	const rows = 60000
	exec(t, ctx, ms.DB, `WITH n AS (SELECT TOP (60000) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS n FROM sys.all_columns a CROSS JOIN sys.all_columns b)
INSERT INTO dbo.large_txn SELECT n, REPLICATE('x', 100) FROM n`)
	out := &collector{}
	defer out.Release()
	// A read can end between transactions before the epoch does: the
	// epoch's rows are those since the last read that reported a position.
	for reads, before := 0, 0; ; reads++ {
		if reads > 200 {
			t.Fatal("the transaction never arrived")
		}
		coverage := readEpoch(t, ctx, session, out)
		if len(coverage.Positions) == 0 {
			continue
		}
		got := len(testutil.DataRecords(out.Records)) - before
		if got == 0 {
			continue
		}
		if got != rows {
			t.Fatalf("an epoch carried %d of the transaction's %d rows", got, rows)
		}
		return
	}
}

// A stream checks what it needs at open and says how to provide it.
func TestSQLServerContinuousOpenChecks(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	exec(t, ctx, ms.DB,
		`CREATE TABLE dbo.no_key (id bigint NOT NULL, v int)`,
		`CREATE TABLE dbo.unique_only (id bigint NOT NULL UNIQUE, v int)`,
		`CREATE TABLE dbo.not_captured (id bigint PRIMARY KEY, v int)`,
		`CREATE TABLE dbo.captured (id bigint PRIMARY KEY, v int)`,
	)
	for _, table := range []string{"no_key", "unique_only", "captured"} {
		enableCapture(t, ctx, ms.DB, table)
	}
	open := func(src filament.StreamSource, table string) error {
		session, err := src.OpenStream(ctx, streamOpts("checks-"+table, table))
		if err == nil {
			_ = session.Close(ctx)
		}
		return err
	}
	src := newSource(t, ctx, ms.DSN, nil)
	for table, want := range map[string]string{
		"no_key":       "no primary key",
		"unique_only":  "no primary key",
		"not_captured": "has no capture instance",
	} {
		if err := open(src, table); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("open %s = %v, want %q", table, err, want)
		}
	}
	if err := open(src, "captured"); err != nil {
		t.Fatal(err)
	}

	// A login that may not read the log end cannot land windows, and can
	// stream changes.
	exec(t, ctx, ms.DB,
		`CREATE LOGIN reader WITH PASSWORD = 'Filament_Reader1!', CHECK_POLICY = OFF`,
		`CREATE USER reader FOR LOGIN reader`,
		`GRANT SELECT ON SCHEMA::dbo TO reader`,
		`GRANT SELECT ON SCHEMA::cdc TO reader`,
	)
	limited := loginDSN(t, ms, "reader", "Filament_Reader1!")
	if err := open(newSource(t, ctx, limited, nil), "captured"); err == nil || !strings.Contains(err.Error(), "VIEW DATABASE STATE") {
		t.Fatalf("open without VIEW DATABASE STATE = %v", err)
	}
	if err := open(newSource(t, ctx, limited, map[string]any{"snapshot_mode": "none"}), "captured"); err != nil {
		t.Fatalf("open without VIEW DATABASE STATE and no baseline = %v", err)
	}

	// A bounded run plans no stream.
	if _, err := source.New().PlanReplicationStream(filament.ReplicationStreamPlanningRequest{Execution: filament.ExecutionBounded}); !errors.Is(err, filament.ErrUnsupported) {
		t.Fatalf("bounded plan = %v", err)
	}
}
