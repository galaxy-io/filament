//go:build integration

package cdc_test

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A session that logs statements leaves no row events. A LOAD DATA is logged as
// an event of its own, and a stored function that writes as the SELECT that
// called it, so both must be refused rather than read past.
func TestMySQLStatementFormatChangesAreRefused(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	mysqldriver.RegisterReaderHandler("statement_rows", func() io.Reader { return strings.NewReader("2\n") })
	t.Cleanup(func() { mysqldriver.DeregisterReaderHandler("statement_rows") })
	exec := func(t *testing.T, statements ...string) {
		t.Helper()
		conn, err := db.RootDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		for _, statement := range append([]string{"USE test"}, statements...) {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	exec(t, "SET GLOBAL log_bin_trust_function_creators = 1", "SET GLOBAL local_infile = 1")

	for i, tc := range []struct{ name, change string }{
		{"load", "LOAD DATA LOCAL INFILE 'Reader::statement_rows' INTO TABLE stated_load"},
		{"function", "SELECT stated_function_add()"},
	} {
		table := "stated_" + tc.name
		exec(t, "CREATE TABLE "+table+" (id bigint PRIMARY KEY)", "INSERT INTO "+table+" VALUES (1)")
		if tc.name == "function" {
			exec(t, "CREATE FUNCTION stated_function_add() RETURNS int DETERMINISTIC MODIFIES SQL DATA BEGIN INSERT INTO stated_function VALUES (2); RETURN 1; END")
		}

		t.Run(tc.name+"/bounded", func(t *testing.T) {
			src := mysqlsource.New()
			if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62500 + 2*i})); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = src.Teardown(context.Background()) }()
			out := &testutil.CollectSink{}
			defer out.Release()
			if err := src.ExtractChanges(ctx, out, filament.ChangeExtractOpts{Resources: []string{table}}); err != nil {
				t.Fatal(err)
			}
			cp := testutil.StreamCheckpoint(t, out.Records, table)
			exec(t, "SET SESSION binlog_format = 'STATEMENT'", tc.change, "SET SESSION binlog_format = 'ROW'", "DELETE FROM "+table+" WHERE id = 2")
			next := &testutil.CollectSink{}
			defer next.Release()
			err := src.ExtractChanges(ctx, next, filament.ChangeExtractOpts{Resources: []string{table}, Checkpoints: map[string]filament.Checkpoint{table: cp}})
			if err == nil || !strings.Contains(err.Error(), "statement-based change") {
				t.Fatalf("err = %v, want a refusal of the statement", err)
			}
		})

		t.Run(tc.name+"/continuous", func(t *testing.T) {
			src := mysqlsource.New()
			if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "snapshot_mode": "none", "server_id": 62501 + 2*i})); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = src.Teardown(context.Background()) }()
			session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
				Resources:      []string{table},
				Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "stated-" + tc.name, Generation: 1, Token: 1},
				CheckAuthority: func(context.Context) error { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = session.Close(context.Background()) }()
			exec(t, "SET SESSION binlog_format = 'STATEMENT'", tc.change, "SET SESSION binlog_format = 'ROW'", "DELETE FROM "+table+" WHERE id = 2")
			out := &collector{}
			defer out.Release()
			for range 20 {
				coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 1000, MaxWait: 300 * time.Millisecond, MaxAge: 300 * time.Millisecond})
				if err == nil && len(coverage.Positions) > 0 {
					t.Fatalf("the statement was read past, to %v", coverage.Positions)
				}
				if err != nil {
					if !strings.Contains(err.Error(), "statement-based change") {
						t.Fatalf("err = %v, want a refusal of the statement", err)
					}
					return
				}
			}
			t.Fatal("the statement was never refused")
		})
	}
}
