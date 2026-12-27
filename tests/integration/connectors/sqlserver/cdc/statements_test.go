//go:build integration

package cdc_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	mssql "github.com/microsoft/go-mssqldb"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

// statementStream is a stream of one table with no baseline. positions is
// what it certified.
type statementStream struct {
	session   filament.StreamSession
	out       *collector
	positions filament.DomainPositions
}

// openStatements opens a stream of table from certified, or from the end of
// the log for none.
func openStatements(t *testing.T, ctx context.Context, ms *testcontainers.MSSQL, table string, certified filament.DomainPositions) *statementStream {
	t.Helper()
	src := newSource(t, ctx, ms.DSN, map[string]any{"snapshot_mode": "none"})
	opts := streamOpts("statements-"+table, table)
	opts.Membership = nil
	opts.CommittedPositions = maps.Clone(certified)
	session, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close(context.Background()) })
	s := &statementStream{session: session, out: &collector{}, positions: maps.Clone(certified)}
	if s.positions == nil {
		s.positions = filament.DomainPositions{}
	}
	t.Cleanup(s.out.Release)
	return s
}

// until reads and certifies until a read fails, which it returns, or the
// stream delivers a row with id.
func (s *statementStream) until(t *testing.T, ctx context.Context, id string) error {
	t.Helper()
	for range 120 {
		coverage, err := s.session.Read(ctx, s.out, filament.Boundary{MaxRecords: 5000, MaxWait: 500 * time.Millisecond})
		if err != nil {
			return err
		}
		if len(coverage.Positions) > 0 {
			if err := s.session.Acknowledge(ctx, coverage); err != nil {
				return err
			}
			maps.Copy(s.positions, coverage.Positions)
		}
		// The row counts once a read has seen it and a read has certified
		// it, which may be a later one.
		if len(coverage.Positions) > 0 && slices.ContainsFunc(testutil.DataRecords(s.out.Records), func(r testutil.Record) bool { return r.ID == id }) {
			return nil
		}
	}
	t.Fatalf("row %s never arrived", id)
	return nil
}

// SQL Server refuses to truncate a captured table. It switches a captured
// table's rows out, and the session stops at the statement.
// A new capture instance with the same columns is read through without a gap,
// a column change ends the session, and so does capture being disabled.
func TestSQLServerContinuousStatements(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	exec(t, ctx, ms.DB,
		`CREATE TABLE dbo.statements (id bigint PRIMARY KEY, v varchar(20) NOT NULL)`,
		`CREATE TABLE dbo.statements_out (id bigint PRIMARY KEY, v varchar(20) NOT NULL)`,
		`INSERT INTO dbo.statements VALUES (1, 'a'), (2, 'b')`)
	enableCapture(t, ctx, ms.DB, "statements")

	t.Run("truncate", func(t *testing.T) {
		var sqlErr mssql.Error
		_, err := ms.DB.ExecContext(ctx, "TRUNCATE TABLE dbo.statements")
		if !errors.As(err, &sqlErr) || sqlErr.Number != 4711 {
			t.Fatalf("TRUNCATE of a captured table = %v, want error 4711", err)
		}
	})

	t.Run("rotation", func(t *testing.T) {
		s := openStatements(t, ctx, ms, "statements", nil)
		exec(t, ctx, ms.DB, `INSERT INTO dbo.statements VALUES (3, 'before')`)
		if err := s.until(t, ctx, "3"); err != nil {
			t.Fatal(err)
		}
		// A second instance with the same columns, then the first dropped
		// once the stream has moved to it.
		exec(t, ctx, ms.DB, `EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'statements', @capture_instance = N'statements_v2', @role_name = NULL`)
		if err := awaitInstance(ctx, ms.DB, "statements"); err != nil {
			t.Fatal(err)
		}
		exec(t, ctx, ms.DB, `INSERT INTO dbo.statements VALUES (4, 'after')`)
		if err := s.until(t, ctx, "4"); err != nil {
			t.Fatal(err)
		}
		exec(t, ctx, ms.DB, `EXEC sys.sp_cdc_disable_table @source_schema = N'dbo', @source_name = N'statements', @capture_instance = N'dbo_statements'`,
			`INSERT INTO dbo.statements VALUES (5, 'dropped')`)
		if err := s.until(t, ctx, "5"); err != nil {
			t.Fatal(err)
		}
		// A worker that resumes reads from the instance left.
		exec(t, ctx, ms.DB, `INSERT INTO dbo.statements VALUES (6, 'resumed')`)
		_ = s.session.Close(ctx)
		resumed := openStatements(t, ctx, ms, "statements", s.positions)
		if err := resumed.until(t, ctx, "6"); err != nil {
			t.Fatal(err)
		}
		if n := len(testutil.DataRecords(resumed.out.Records)); n != 1 {
			t.Fatalf("the resumed stream read %d rows, want 1", n)
		}
	})

	// SQL Server switches a captured table's rows out, and records only the
	// statement.
	t.Run("switch", func(t *testing.T) {
		s := openStatements(t, ctx, ms, "statements", nil)
		exec(t, ctx, ms.DB, `INSERT INTO dbo.statements VALUES (50, 'before')`, `ALTER TABLE dbo.statements SWITCH TO dbo.statements_out`, `INSERT INTO dbo.statements VALUES (60, 'after')`)
		err := s.until(t, ctx, "60")
		if err == nil || !strings.Contains(err.Error(), "switched rows") || !strings.Contains(err.Error(), "resync") {
			t.Fatalf("read across SWITCH = %v", err)
		}
		if !slices.ContainsFunc(testutil.DataRecords(s.out.Records), func(r testutil.Record) bool { return r.ID == "50" }) {
			t.Fatal("the change before the statement was not read")
		}
	})
	// Capture logs a switch into a captured table under that table, whether
	// or not the table the rows come from is captured.
	t.Run("switch in", func(t *testing.T) {
		exec(t, ctx, ms.DB,
			`CREATE TABLE dbo.switch_target (id bigint PRIMARY KEY, v varchar(20) NOT NULL)`,
			`CREATE TABLE dbo.switch_stage (id bigint PRIMARY KEY, v varchar(20) NOT NULL)`,
			`INSERT INTO dbo.switch_stage VALUES (1, 'staged')`)
		enableCapture(t, ctx, ms.DB, "switch_target")
		s := openStatements(t, ctx, ms, "switch_target", nil)
		exec(t, ctx, ms.DB, `ALTER TABLE dbo.switch_stage SWITCH TO dbo.switch_target`, `INSERT INTO dbo.switch_target VALUES (2, 'after')`)
		if err := s.until(t, ctx, "2"); err == nil || !strings.Contains(err.Error(), "switched rows") {
			t.Fatalf("read across a switch in = %v", err)
		}
	})
	t.Run("columns", func(t *testing.T) {
		s := openStatements(t, ctx, ms, "statements", nil)
		exec(t, ctx, ms.DB, `INSERT INTO dbo.statements VALUES (7, 'before')`, `ALTER TABLE dbo.statements ALTER COLUMN v varchar(40) NOT NULL`, `INSERT INTO dbo.statements VALUES (8, 'after')`)
		err := s.until(t, ctx, "8")
		if err == nil || !strings.Contains(err.Error(), "changed the columns") {
			t.Fatalf("read across ALTER COLUMN = %v", err)
		}
		if !slices.ContainsFunc(testutil.DataRecords(s.out.Records), func(r testutil.Record) bool { return r.ID == "7" }) {
			t.Fatal("the change before the statement was not read")
		}
	})

	// A column changed while no worker runs changes the layout a resumed
	// session opens with, so the statement stops it however few rows follow.
	// A column added then is refused on open, since no instance captures it.
	t.Run("columns while stopped", func(t *testing.T) {
		s := openStatements(t, ctx, ms, "statements", nil)
		exec(t, ctx, ms.DB, `INSERT INTO dbo.statements VALUES (9, 'before')`)
		if err := s.until(t, ctx, "9"); err != nil {
			t.Fatal(err)
		}
		_ = s.session.Close(ctx)
		exec(t, ctx, ms.DB, `ALTER TABLE dbo.statements ALTER COLUMN v varchar(60) NOT NULL`)
		resumed := openStatements(t, ctx, ms, "statements", s.positions)
		if err := resumed.until(t, ctx, "never"); err == nil || !strings.Contains(err.Error(), "changed the columns") {
			t.Fatalf("read across a column changed while stopped = %v", err)
		}
	})

	t.Run("disabled", func(t *testing.T) {
		s := openStatements(t, ctx, ms, "statements", nil)
		exec(t, ctx, ms.DB, `EXEC sys.sp_cdc_disable_table @source_schema = N'dbo', @source_name = N'statements', @capture_instance = N'all'`)
		if err := s.until(t, ctx, "never"); err == nil || !strings.Contains(err.Error(), "was disabled") {
			t.Fatalf("read after capture was disabled = %v", err)
		}
	})
}
