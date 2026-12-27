//go:build integration

package cdc_test

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
)

// A window lands only once the session reads the change tables past the log
// end its read saw, which capture reaches behind the log. A table that never
// stops changing must still finish its baseline: in a few epochs a window when
// the worker lives, and a window per worker when every worker dies after
// landing one.
func TestSQLServerContinuousBaselineFinishesUnderWrites(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	for _, c := range []struct {
		name string
		// restart closes the session after every certified window and opens
		// the next from what was certified.
		restart bool
		// perWindow bounds the certified epochs from one landed window to the
		// next. A read that certifies nothing is not an epoch.
		perWindow int
	}{
		{"alive", false, 8},
		{"restarted", true, 8},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			const rows, windows = 20000, 20
			table := "busy_" + c.name
			seedTable(t, ctx, ms.DB, table, rows)
			src := newSource(t, ctx, ms.DSN, map[string]any{"shard_rows": rows / windows})
			opts := streamOpts(table, table)
			stop := writeSteadily(t, ctx, ms.DB, table, rows)
			defer stop()
			out := &collector{}
			defer out.Release()
			open := func() filament.StreamSession {
				t.Helper()
				opts.CommittedPositions = maps.Clone(opts.CommittedPositions)
				opts.Attempt.Token++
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
				if since >= c.perWindow {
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
				if cursor, ok := baselineCursor(t, coverage.Positions); ok {
					seq = cursor.Seq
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
			awaitSource(t, ctx, ms.DB, table, session, out)
		})
	}
}
