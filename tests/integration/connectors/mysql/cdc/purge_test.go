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
	"github.com/galaxy-io/filament/streamkit"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A worker that dies while a window is held leaves the window's changes in the
// binlog. If the server purges them before the next worker starts, that worker
// must refuse the stream rather than land a window it cannot correct, and a
// resync must copy the table whole again.
func TestMySQLContinuousBaselinePurgedWhileDown(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	const table, rows = "purged_rows", 20000
	for _, statement := range []string{
		fmt.Sprintf("CREATE TABLE %s (id bigint PRIMARY KEY, v varchar(200) NOT NULL)", table),
		"SET SESSION cte_max_recursion_depth = 100000",
		fmt.Sprintf("INSERT INTO %s WITH RECURSIVE g(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM g WHERE n < %d) SELECT n, REPEAT('x', 100) FROM g", table, rows),
	} {
		conn, err := db.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
		_ = conn.Close()
	}
	src := mysqlsource.New()
	// Windows of a thousand rows, so the baseline is far from done when the
	// worker dies.
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "page_size": 10})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	opts := filament.StreamOpenOpts{
		Resources:  []string{table},
		Membership: map[string]filament.ReplicationStreamResourceStatus{table: filament.ReplicationStreamResourcePending},
		Attempt:    filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: table, Generation: 1, Token: 1}, MembershipRevision: 1,
		CheckAuthority:     func(context.Context) error { return nil },
		CommittedPositions: filament.DomainPositions{},
	}
	stop := writeSteadily(t, ctx, db.DB, table, rows)
	defer stop()

	// Read until a window has landed and the next is held, then die.
	out := &collector{}
	defer out.Release()
	session, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	for held := false; !held; {
		coverage := readEpoch(t, ctx, session, out)
		if len(coverage.Positions) == 0 {
			continue
		}
		maps.Copy(opts.CommittedPositions, coverage.Positions)
		if len(coverage.Activated) > 0 {
			t.Fatal("the baseline finished before the worker died")
		}
		held = baselineSeq(t, opts.CommittedPositions) >= 2
	}
	if err := session.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// While no worker runs, writes go on and the server purges its binlog.
	time.Sleep(time.Second)
	stop()
	if _, err := db.RootDB.ExecContext(ctx, "FLUSH BINARY LOGS"); err != nil {
		t.Fatal(err)
	}
	var current string
	if err := db.RootDB.QueryRowContext(ctx, "SHOW BINARY LOG STATUS").Scan(&current, new(any), new(any), new(any), new(any)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RootDB.ExecContext(ctx, "PURGE BINARY LOGS TO '"+current+"'"); err != nil {
		t.Fatal(err)
	}

	opts.Attempt.Token++
	opts.CommittedPositions = maps.Clone(opts.CommittedPositions)
	if unexpected, err := src.OpenStream(ctx, opts); err == nil || !strings.Contains(err.Error(), "no longer holds") || !strings.Contains(err.Error(), "resync") {
		if unexpected != nil {
			_ = unexpected.Close(ctx)
		}
		t.Fatalf("open behind the purged binlog = %v, want a refusal that asks for a resync", err)
	}

	// A resync starts a new generation from nothing and copies what the table
	// holds now.
	opts.Attempt.Generation++
	opts.Attempt.Token++
	opts.CommittedPositions = filament.DomainPositions{}
	opts.MembershipRevision++
	resynced := &collector{}
	defer resynced.Release()
	if session, err = src.OpenStream(ctx, opts); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	for epochs, done := 0, false; !done; epochs++ {
		if epochs > 500 {
			t.Fatal("the resynced baseline never finished")
		}
		coverage := readEpoch(t, ctx, session, resynced)
		done = len(coverage.Activated) > 0
	}
	if got, want := appliedIDs(resynced), sourceIDs(t, ctx, db.DB, table); !maps.Equal(got, want) {
		t.Fatalf("resynced destination holds %d rows, source %d", len(got), len(want))
	}
}

// readEpoch reads one boundary and certifies what it covers.
func readEpoch(t *testing.T, ctx context.Context, session filament.StreamSession, out *collector) filament.Coverage {
	t.Helper()
	coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 5000, MaxWait: 200 * time.Millisecond, MaxAge: 500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if len(coverage.Positions) == 0 {
		return coverage
	}
	if err := session.Acknowledge(ctx, coverage); err != nil {
		t.Fatal(err)
	}
	return coverage
}

// baselineSeq is the sequence of the baseline cursor among the positions, or
// zero without one.
func baselineSeq(t *testing.T, positions filament.DomainPositions) int {
	t.Helper()
	for _, p := range positions {
		if p.Codec != mysqlsource.BaselineCodec {
			continue
		}
		cursor, err := streamkit.ParseBaselineCursor(p.Codec, p)
		if err != nil {
			t.Fatal(err)
		}
		return int(cursor.Seq)
	}
	return 0
}
