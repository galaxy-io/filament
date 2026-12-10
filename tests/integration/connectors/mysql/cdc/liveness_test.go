//go:build integration

package cdc_test

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/streamkit"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A window lands only once the binlog reads past the transactions its snapshot
// saw, so a table that never stops changing must still finish its baseline:
// in a few epochs a window when the worker lives, and a window per worker
// when every worker dies after landing one.
func TestMySQLContinuousBaselineFinishesUnderWrites(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	for _, c := range []struct {
		name string
		// restart closes the session after every certified window and opens
		// the next from what was certified.
		restart bool
		// perWindow bounds the certified epochs from one landed window to the
		// next. A read that certifies nothing is not an epoch.
		perWindow int
	}{
		{"alive", false, 6},
		{"restarted", true, 6},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			const rows, windows = 20000, 20
			table := "busy_" + c.name
			seedTable(t, ctx, db.DB, table, rows)
			src := mysqlsource.New()
			// Windows of a thousand rows.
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
			stop := writeSteadily(t, ctx, db.DB, table, rows)
			defer stop()
			out := &collector{}
			defer out.Release()
			open := func() filament.StreamSession {
				t.Helper()
				opts.CommittedPositions = maps.Clone(opts.CommittedPositions)
				session, err := src.OpenStream(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				return session
			}
			session := open()
			defer func() { _ = session.Close(context.Background()) }()
			epochs, sessions, landed, began := 0, 1, 0, time.Now()
			for since, done := 0, false; !done; {
				if since > c.perWindow {
					t.Fatalf("window %d took over %d epochs; %d epochs over %d sessions", landed+1, c.perWindow, epochs, sessions)
				}
				coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 5000, MaxWait: 200 * time.Millisecond, MaxAge: 500 * time.Millisecond})
				if err != nil {
					t.Fatal(err)
				}
				if len(coverage.Positions) == 0 {
					continue
				}
				epochs++
				since++
				if err := session.Acknowledge(ctx, coverage); err != nil {
					t.Fatal(err)
				}
				maps.Copy(opts.CommittedPositions, coverage.Positions)
				done = len(coverage.Activated) > 0
				seq := landed
				for _, p := range coverage.Positions {
					if p.Codec != mysqlsource.BaselineCodec {
						continue
					}
					cursor, err := streamkit.ParseBaselineCursor(p.Codec, p)
					if err != nil {
						t.Fatal(err)
					}
					seq = int(cursor.Seq) - 1
				}
				if seq == landed || done {
					continue
				}
				landed, since = seq, 0
				if !c.restart {
					continue
				}
				if err := session.Close(ctx); err != nil {
					t.Fatal(err)
				}
				session, sessions = open(), sessions+1
			}
			t.Logf("%d epochs over %d sessions in %.1fs", epochs, sessions, time.Since(began).Seconds())
			stop()
			awaitSource(t, ctx, db.DB, table, session, out)
		})
	}
}

// seedTable creates table with rows rows of 100 bytes. The recursion limit is
// a session's, so the insert runs on the session that raised it.
func seedTable(t *testing.T, ctx context.Context, db *sql.DB, table string, rows int) {
	t.Helper()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	for _, statement := range []string{
		fmt.Sprintf("CREATE TABLE %s (id bigint PRIMARY KEY, v varchar(200) NOT NULL)", table),
		"SET SESSION cte_max_recursion_depth = 100000",
		fmt.Sprintf("INSERT INTO %s WITH RECURSIVE g(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM g WHERE n < %d) SELECT n, REPEAT('x', 100) FROM g", table, rows),
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// txnTimeout bounds one transaction of a fixture's writer.
const txnTimeout = 30 * time.Second

// writeSteadily changes, deletes and inserts rows across the table in small
// transactions until stopped.
func writeSteadily(t *testing.T, ctx context.Context, db *sql.DB, table string, rows int) func() {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	n := 0
	wg.Go(func() {
		for i := 0; ctx.Err() == nil; i++ {
			if err := writeOnce(ctx, db, table, rows, i); err != nil {
				t.Errorf("writer: %v", err)
				return
			}
			n++
			time.Sleep(2 * time.Millisecond)
		}
	})
	// Stopping twice is safe, so a test defers it as well as stopping when it
	// needs the writes done.
	return sync.OnceFunc(func() { cancel(); wg.Wait(); t.Logf("writer: %d transactions", n) })
}

// writeOnce commits one of writeSteadily's transactions. Stopping the writer
// lets the transaction finish, so it runs under a deadline of its own, which
// ends it if the server stops answering.
func writeOnce(ctx context.Context, db *sql.DB, table string, rows, i int) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), txnTimeout)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE " + table + " SET v = ? WHERE id = ?", []any{"u" + strconv.Itoa(i), (i*7919)%rows + 1}},
		{"DELETE FROM " + table + " WHERE id = ?", []any{(i*104729)%rows + 1}},
		{"INSERT INTO " + table + " VALUES (?, 'new')", []any{1000000 + i}},
	} {
		if _, err := tx.ExecContext(ctx, s.sql, s.args...); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// awaitSource reads until the destination holds what the source holds, once
// the source stops changing. It compares the rows after every read it allows.
func awaitSource(t *testing.T, ctx context.Context, db *sql.DB, table string, session filament.StreamSession, out *collector) {
	t.Helper()
	want := sourceRows(t, ctx, db, table)
	for reads := 0; ; reads++ {
		got := appliedRows(t, out, table)
		if maps.Equal(got, want) {
			return
		}
		if reads == 50 {
			t.Fatalf("destination differs from the source: %s", rowsDiff(got, want))
		}
		readEpoch(t, ctx, session, out)
	}
}

// sourceRows is each row's v by id.
func sourceRows(t *testing.T, ctx context.Context, db *sql.DB, table string) map[string]string {
	t.Helper()
	rows, err := db.QueryContext(ctx, "SELECT id, v FROM "+table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	got := map[string]string{}
	for rows.Next() {
		var id, v string
		if err := rows.Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		got[id] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// appliedRows replays what the stream sent for table, each row's v by id: a
// baseline row lands, a log row lands or leaves.
func appliedRows(t *testing.T, out *collector, table string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, batch := range out.BatchesFor(table) {
		if batch.Drained || batch.Control != nil {
			continue
		}
		rows := batch.Rows()
		id, v := rows.Schema().FieldIndices("id"), rows.Schema().FieldIndices("v")
		if len(id) != 1 || len(v) != 1 {
			t.Fatalf("a batch of %s lacks id or v: %s", table, rows.Schema())
		}
		for i := range int(rows.NumRows()) {
			key := rows.Column(id[0]).ValueStr(i)
			if batch.Op(i) == filament.OpDelete {
				delete(got, key)
				continue
			}
			got[key] = rows.Column(v[0]).ValueStr(i)
		}
	}
	return got
}

// rowsDiff counts the rows got lacks, holds without want, and holds with
// another value.
func rowsDiff(got, want map[string]string) string {
	missing, extra, stale := 0, 0, 0
	for id, v := range want {
		g, ok := got[id]
		switch {
		case !ok:
			missing++
		case g != v:
			stale++
		}
	}
	for id := range got {
		if _, ok := want[id]; !ok {
			extra++
		}
	}
	return fmt.Sprintf("%d missing, %d extra, %d stale", missing, extra, stale)
}
