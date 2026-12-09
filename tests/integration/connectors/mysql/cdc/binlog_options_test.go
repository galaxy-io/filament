//go:build integration

package cdc_test

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// Writers choose how their transactions are logged, per session: compressed,
// or with JSON updates as diffs. Compressed transactions are read like any
// other. A JSON diff is refused, because the binlog library decodes only its
// first change.
func TestMySQLBinlogSessionOptions(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	writer := func(t *testing.T, options ...string) *sql.Conn {
		t.Helper()
		conn, err := db.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		// A pooled connection keeps the options its last user set.
		options = append([]string{"binlog_transaction_compression = OFF", "binlog_row_value_options = ''"}, options...)
		for _, option := range options {
			if _, err := conn.ExecContext(ctx, "SET SESSION "+option); err != nil {
				t.Fatal(err)
			}
		}
		return conn
	}
	run := func(t *testing.T, conn *sql.Conn, statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	changes := func(records []testutil.Record) []string {
		var got []string
		for _, row := range testutil.DataRecords(records) {
			got = append(got, fmt.Sprintf("%s:%s", filament.OperationName(row.Op), row.ID))
		}
		return got
	}
	want := []string{"insert:2", "update:1", "delete:2", "insert:3"}
	compressed := []string{
		"BEGIN",
		"INSERT INTO %s VALUES (2, '{\"a\": 1}')",
		"UPDATE %s SET doc = JSON_SET(doc, '$.a', 2, '$.b', 3) WHERE id = 1",
		"DELETE FROM %s WHERE id = 2",
		"COMMIT",
		"INSERT INTO %s VALUES (3, '{}')",
	}
	partial := "UPDATE %s SET doc = JSON_SET(doc, '$.a', 9, '$.b', 9) WHERE id = 1"
	create := func(t *testing.T, table string) {
		t.Helper()
		run(t, writer(t), fmt.Sprintf("CREATE TABLE %s (id bigint PRIMARY KEY, doc json NOT NULL)", table),
			fmt.Sprintf("INSERT INTO %s VALUES (1, '{\"a\": 0, \"b\": 0, \"c\": \"%s\"}')", table, strings.Repeat("x", 300)))
	}
	statements := func(table string, list ...string) []string {
		out := make([]string, len(list))
		for i, s := range list {
			out[i] = strings.ReplaceAll(s, "%s", table)
		}
		return out
	}

	t.Run("bounded", func(t *testing.T) {
		const table = "options_bounded"
		create(t, table)
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62401})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()
		extract := func(cp filament.Checkpoint) (*testutil.CollectSink, error) {
			out := &testutil.CollectSink{}
			t.Cleanup(out.Release)
			opts := filament.ChangeExtractOpts{Resources: []string{table}}
			if cp != nil {
				opts.Checkpoints = map[string]filament.Checkpoint{table: cp}
			}
			return out, src.ExtractChanges(ctx, out, opts)
		}
		initial, err := extract(nil)
		if err != nil {
			t.Fatal(err)
		}
		first := testutil.StreamCheckpoint(t, initial.Records, table)
		run(t, writer(t, "binlog_transaction_compression = ON"), statements(table, compressed...)...)
		out, err := extract(first)
		if err != nil {
			t.Fatal(err)
		}
		if got := changes(out.Records); !slices.Equal(got, want) {
			t.Fatalf("compressed changes = %v, want %v", got, want)
		}
		next := testutil.StreamCheckpoint(t, out.Records, table)
		run(t, writer(t, "binlog_row_value_options = 'PARTIAL_JSON'"), statements(table, partial)...)
		if _, err := extract(next); err == nil || !strings.Contains(err.Error(), "binlog_row_value_options") {
			t.Fatalf("partial JSON update: err = %v, want a refusal", err)
		}
	})

	t.Run("continuous", func(t *testing.T) {
		const table = "options_continuous"
		create(t, table)
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62402})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(context.Background()) }()
		session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
			Resources:      []string{table},
			Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "options", Generation: 1, Token: 1},
			CheckAuthority: func(context.Context) error { return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = session.Close(context.Background()) }()
		out := &collector{}
		defer out.Release()
		read := func() error {
			for range 20 {
				coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 1000, MaxWait: 300 * time.Millisecond, MaxAge: 300 * time.Millisecond})
				if err != nil || len(coverage.Positions) == 0 {
					return err
				}
				if err := session.Acknowledge(ctx, coverage); err != nil {
					return err
				}
			}
			return nil
		}
		run(t, writer(t, "binlog_transaction_compression = ON"), statements(table, compressed...)...)
		if err := read(); err != nil {
			t.Fatal(err)
		}
		if got := changes(out.Records); !slices.Equal(got, want) {
			t.Fatalf("compressed changes = %v, want %v", got, want)
		}
		run(t, writer(t, "binlog_row_value_options = 'PARTIAL_JSON'"), statements(table, partial)...)
		if err := read(); err == nil || !strings.Contains(err.Error(), "binlog_row_value_options") {
			t.Fatalf("partial JSON update: err = %v, want a refusal", err)
		}
	})

	t.Run("server", func(t *testing.T) {
		run(t, writer(t), "SET GLOBAL binlog_row_value_options = 'PARTIAL_JSON'")
		t.Cleanup(func() { _, _ = db.DB.ExecContext(context.Background(), "SET GLOBAL binlog_row_value_options = ''") })
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62403})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(context.Background()) }()
		out := &testutil.CollectSink{}
		defer out.Release()
		if err := src.ExtractChanges(ctx, out, filament.ChangeExtractOpts{Resources: []string{"options_bounded"}}); err == nil || !strings.Contains(err.Error(), "PARTIAL_JSON") {
			t.Fatalf("bounded run: err = %v, want a refusal", err)
		}
		_, err := src.OpenStream(ctx, filament.StreamOpenOpts{
			Resources:      []string{"options_continuous"},
			Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "options-server", Generation: 1, Token: 1},
			CheckAuthority: func(context.Context) error { return nil },
		})
		if err == nil || !strings.Contains(err.Error(), "PARTIAL_JSON") {
			t.Fatalf("stream: err = %v, want a refusal", err)
		}
	})
}
