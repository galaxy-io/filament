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
	"github.com/galaxy-io/filament/tests/internal/testutil"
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
		// perWindow bounds the epochs a window takes.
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
			for done := false; !done; {
				if epochs > windows*c.perWindow {
					t.Fatalf("%d windows landed in %d epochs over %d sessions", landed, epochs, sessions)
				}
				coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 5000, MaxWait: 200 * time.Millisecond, MaxAge: 500 * time.Millisecond})
				if err != nil {
					t.Fatal(err)
				}
				if len(coverage.Positions) == 0 {
					continue
				}
				epochs++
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
				landed = seq
				if !c.restart {
					continue
				}
				if err := session.Close(ctx); err != nil {
					t.Fatal(err)
				}
				session, sessions = open(), sessions+1
			}
			t.Logf("%d epochs over %d sessions in %.1fs", epochs, sessions, time.Since(began).Seconds())
			// The destination holds what the source holds once the log reads
			// past the last write.
			stop()
			want := sourceIDs(t, ctx, db.DB, table)
			for range 50 {
				if got := appliedIDs(out); maps.Equal(got, want) {
					return
				}
				coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 100000, MaxWait: 200 * time.Millisecond, MaxAge: 500 * time.Millisecond})
				if err != nil {
					t.Fatal(err)
				}
				if len(coverage.Positions) > 0 {
					if err := session.Acknowledge(ctx, coverage); err != nil {
						t.Fatal(err)
					}
				}
			}
			got := appliedIDs(out)
			missing, extra := 0, 0
			for id := range want {
				if !got[id] {
					missing++
				}
			}
			for id := range got {
				if !want[id] {
					extra++
				}
			}
			t.Fatalf("destination differs from the source: %d missing, %d extra", missing, extra)
		})
	}
}

// writeSteadily changes, deletes and inserts rows across the table in small
// transactions until stopped.
func writeSteadily(t *testing.T, ctx context.Context, db *sql.DB, table string, rows int) func() {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	n := 0
	wg.Go(func() {
		for i := 0; ctx.Err() == nil; i++ {
			tx, err := db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			if err != nil {
				t.Errorf("writer: %v", err)
				return
			}
			for _, s := range []struct {
				sql  string
				args []any
			}{
				{"UPDATE " + table + " SET v = ? WHERE id = ?", []any{"u" + strconv.Itoa(i), (i*7919)%rows + 1}},
				{"DELETE FROM " + table + " WHERE id = ?", []any{(i*104729)%rows + 1}},
				{"INSERT INTO " + table + " VALUES (?, 'new')", []any{1000000 + i}},
			} {
				if _, err := tx.ExecContext(context.Background(), s.sql, s.args...); err != nil {
					_ = tx.Rollback()
					t.Errorf("writer: %v", err)
					return
				}
			}
			if err := tx.Commit(); err != nil {
				t.Errorf("writer: %v", err)
				return
			}
			n++
			time.Sleep(2 * time.Millisecond)
		}
	})
	// Stopping twice is safe, so a test defers it as well as stopping when
	// it needs the writes done.
	return sync.OnceFunc(func() { cancel(); wg.Wait(); t.Logf("writer: %d transactions", n) })
}

func sourceIDs(t *testing.T, ctx context.Context, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(ctx, "SELECT id FROM "+table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// appliedIDs replays what the stream sent: a baseline row lands, a log row
// lands or leaves.
func appliedIDs(out *collector) map[string]bool {
	ids := map[string]bool{}
	for _, record := range testutil.DataRecords(out.Records) {
		if record.Op == filament.OpDelete {
			delete(ids, record.ID)
			continue
		}
		ids[record.ID] = true
	}
	return ids
}
