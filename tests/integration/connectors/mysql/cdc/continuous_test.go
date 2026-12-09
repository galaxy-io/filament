//go:build integration

package cdc_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

type collector struct {
	testutil.CollectSink
	controls []filament.Control
}

func (c *collector) Control(_ context.Context, control filament.Control) error {
	c.controls = append(c.controls, control)
	return nil
}

// A stream with no baseline reads committed transactions whole, replays what
// was not certified, and refuses a position the binlog no longer holds.
func TestMySQLContinuousTransactionsAndResume(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	exec := func(conn *sql.DB, statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	exec(db.DB, `CREATE TABLE continuous_rows (id bigint PRIMARY KEY, name text NOT NULL)`, `INSERT INTO continuous_rows VALUES (1, 'baseline')`)
	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "snapshot_mode": "none"})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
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
		var coverage filament.Coverage
		for range 20 {
			var err error
			if coverage, err = session.Read(ctx, out, filament.Boundary{MaxRecords: 1, MaxWait: time.Second}); err != nil {
				t.Fatal(err)
			}
			if want == 0 || len(coverage.Positions) > 0 {
				break
			}
		}
		if records := testutil.DataRecords(out.Records[before:]); len(records) != want {
			t.Fatalf("got %d rows, want %d: %#v", len(records), want, records)
		}
		return coverage
	}
	session := open()
	// Existing rows are not read. A two-row transaction exceeds the one-record
	// target but stays in one boundary.
	exec(db.DB, `INSERT INTO continuous_rows VALUES (2, 'first'), (3, 'first')`)
	first := read(session, 2)
	if len(out.controls) < 2 || out.controls[0].Kind != filament.TxnBegin || out.controls[1].Kind != filament.TxnEnd {
		t.Fatalf("transaction controls = %#v", out.controls)
	}
	if err := session.Acknowledge(ctx, first); err != nil {
		t.Fatal(err)
	}
	exec(db.DB, `UPDATE continuous_rows SET name='second' WHERE id=2`)
	second := read(session, 1)
	// Leave this boundary uncertified, as if its destination commit failed.
	if err := session.Close(ctx); err != nil {
		t.Fatal(err)
	}
	opts.CommittedPositions = first.Positions
	opts.Attempt.Token++
	session = open()
	replay := read(session, 1)
	for domain, position := range second.Positions {
		if string(replay.Positions[domain].Value) != string(position.Value) {
			t.Fatalf("replay position %s, want %s", replay.Positions[domain].Value, position.Value)
		}
	}
	if err := session.Acknowledge(ctx, replay); err != nil {
		t.Fatal(err)
	}
	if coverage := read(session, 0); len(coverage.Positions) != 0 {
		t.Fatal("idle read advanced coverage")
	}

	// A column added under the session ends it. The next one reads the table
	// as it is now.
	exec(db.DB, `ALTER TABLE continuous_rows ADD COLUMN note text NULL`)
	if _, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 1, MaxWait: time.Second}); err == nil || !strings.Contains(err.Error(), "changed during the session") {
		t.Fatalf("read after ALTER = %v", err)
	}
	_ = session.Close(ctx)

	// A position whose transactions the binlog no longer holds is refused.
	exec(db.RootDB, `FLUSH BINARY LOGS`)
	var current string
	if err := db.RootDB.QueryRowContext(ctx, `SHOW BINARY LOG STATUS`).Scan(&current, new(any), new(any), new(any), new(any)); err != nil {
		t.Fatal(err)
	}
	exec(db.RootDB, `PURGE BINARY LOGS TO '`+current+`'`)
	opts.Attempt.Token++
	if unexpected, err := src.OpenStream(ctx, opts); err == nil || !strings.Contains(err.Error(), "no longer holds") {
		if unexpected != nil {
			_ = unexpected.Close(ctx)
		}
		t.Fatalf("open behind the purged binlog = %v", err)
	}
}
