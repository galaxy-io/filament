//go:build integration

package cdc_test

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A server that took over from another, or that applies another's
// transactions, logs GTIDs under more than one server UUID, with gaps. A
// stream must order such sets by containment, carry them through its cursors
// across restarts, and wait for every UUID before landing a window.
func TestMySQLContinuousGTIDsFromSeveralServers(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	const table, rows, windows = "servers_rows", 20000, 20
	const formerPrimary, otherSource = "3e11fa47-71ca-11e1-9e33-c80aa9429562", "8a94f357-aab4-11df-86ab-c80aa9429563"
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
	// History the server inherited from a former primary, with a gap.
	history := rootConn(t, ctx, db)
	for _, gno := range []int{1, 2, 3, 7, 8} {
		commitAs(t, ctx, history, formerPrimary, gno, "UPDATE "+table+" SET v = 'former' WHERE id = "+strconv.Itoa(gno))
	}
	_ = history.Close()
	var executed string
	if err := db.RootDB.QueryRowContext(ctx, "SELECT @@global.gtid_executed").Scan(&executed); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(executed, formerPrimary) {
		t.Fatalf("gtid_executed = %q, want the former primary's transactions", executed)
	}

	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "page_size": rows / windows / 100})); err != nil {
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
	stop := writeAsTwoServers(t, ctx, db, table, rows, otherSource)
	defer stop()
	out := &collector{}
	defer out.Release()
	open := func() filament.StreamSession {
		t.Helper()
		opts.Attempt.Token++
		opts.CommittedPositions = maps.Clone(opts.CommittedPositions)
		session, err := src.OpenStream(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	// The worker dies after every window, so each window's cursor is read
	// back from what was certified.
	session := open()
	defer func() { _ = session.Close(context.Background()) }()
	landed, sessions := 0, 1
	for epochs, done := 0, false; !done; epochs++ {
		if epochs > windows*6 {
			t.Fatalf("%d windows landed in %d epochs over %d sessions", landed, epochs, sessions)
		}
		coverage := readEpoch(t, ctx, session, out)
		if len(coverage.Positions) == 0 {
			continue
		}
		maps.Copy(opts.CommittedPositions, coverage.Positions)
		done = len(coverage.Activated) > 0
		seq := baselineSeq(t, opts.CommittedPositions)
		if seq <= landed || done {
			continue
		}
		landed = seq
		if err := session.Close(ctx); err != nil {
			t.Fatal(err)
		}
		session, sessions = open(), sessions+1
	}
	stop()
	// The certified position names both servers' transactions.
	var position string
	for _, p := range opts.CommittedPositions {
		if p.Codec == mysqlsource.PositionCodec {
			position = string(p.Value)
		}
	}
	if !strings.Contains(position, formerPrimary) || !strings.Contains(position, otherSource) {
		t.Fatalf("certified position %q lacks a server's transactions", position)
	}
	want := sourceIDs(t, ctx, db.DB, table)
	for range 50 {
		if maps.Equal(appliedIDs(out), want) {
			t.Logf("%d windows over %d sessions", landed, sessions)
			return
		}
		readEpoch(t, ctx, session, out)
	}
	t.Fatalf("destination holds %d rows, source %d", len(appliedIDs(out)), len(want))
}

// rootConn is a root session in the test database. Only root may name the
// GTID of the transaction it commits.
func rootConn(t *testing.T, ctx context.Context, db *testcontainers.MySQL) *sql.Conn {
	t.Helper()
	conn, err := db.RootDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "USE `"+db.Database+"`"); err != nil {
		t.Fatal(err)
	}
	return conn
}

// commitAs commits the statement as the transaction gno of the server uuid.
func commitAs(t *testing.T, ctx context.Context, conn *sql.Conn, uuid string, gno int, statement string) {
	t.Helper()
	for _, s := range []string{"SET gtid_next = '" + uuid + ":" + strconv.Itoa(gno) + "'", "BEGIN", statement, "COMMIT", "SET gtid_next = 'AUTOMATIC'"} {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// writeAsTwoServers changes the table until stopped, alternating transactions
// logged under the server's own UUID with ones logged under another server's,
// whose numbers leave gaps.
func writeAsTwoServers(t *testing.T, ctx context.Context, db *testcontainers.MySQL, table string, rows int, other string) func() {
	ctx, cancel := context.WithCancel(ctx)
	conn := rootConn(t, ctx, db)
	var wg sync.WaitGroup
	n := 0
	wg.Go(func() {
		defer func() { _ = conn.Close() }()
		for i := 0; ctx.Err() == nil; i++ {
			next := "AUTOMATIC"
			if i%2 == 1 {
				next = other + ":" + strconv.Itoa(3*i)
			}
			for _, s := range []string{
				"SET gtid_next = '" + next + "'",
				"BEGIN",
				fmt.Sprintf("UPDATE %s SET v = 'u%d' WHERE id = %d", table, i, (i*7919)%rows+1),
				fmt.Sprintf("DELETE FROM %s WHERE id = %d", table, (i*104729)%rows+1),
				fmt.Sprintf("INSERT INTO %s VALUES (%d, 'new')", table, 1000000+i),
				"COMMIT",
				"SET gtid_next = 'AUTOMATIC'",
			} {
				if _, err := conn.ExecContext(context.Background(), s); err != nil {
					t.Errorf("writer: %s: %v", s, err)
					return
				}
			}
			n++
			time.Sleep(2 * time.Millisecond)
		}
	})
	// Stopping twice is safe, so a test defers it as well as stopping when
	// it needs the writes done.
	return sync.OnceFunc(func() { cancel(); wg.Wait(); t.Logf("writer: %d transactions", n) })
}
