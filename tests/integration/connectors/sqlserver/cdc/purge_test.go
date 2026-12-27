//go:build integration

package cdc_test

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	source "github.com/galaxy-io/filament/connectors/sqlserver/source"
)

// A worker that dies with a window planned leaves the changes the window must
// learn in the change tables, from the LSN the window was planned at, which
// is older than the certified position. If cleanup removes them before the
// next worker starts, that worker must refuse the stream rather than land a
// window it cannot correct, and a resync must copy the table whole again.
func TestSQLServerContinuousBaselineCleanedWhileDown(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	const table, rows = "purged_rows", 20000
	seedTable(t, ctx, ms.DB, table, rows)
	// Windows of a thousand rows, so the baseline is far from done when the
	// worker dies.
	src := newSource(t, ctx, ms.DSN, map[string]any{"shard_rows": 1000})
	opts := streamOpts(table, table)
	stop := writeSteadily(t, ctx, ms.DB, table, rows)
	defer stop()

	// Read until a window has landed and the next is planned at an LSN older
	// than the certified position, so a worker must read the change tables
	// from before it, then die.
	out := &collector{}
	defer out.Release()
	first, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	closeFirst := sync.OnceValue(func() error { return first.Close(context.Background()) })
	defer func() { _ = closeFirst() }()
	var since string
	for since == "" {
		coverage := readEpoch(t, ctx, first, out)
		if len(coverage.Positions) == 0 {
			continue
		}
		maps.Copy(opts.CommittedPositions, coverage.Positions)
		if len(coverage.Activated) > 0 {
			t.Fatal("the baseline finished before the worker died")
		}
		since = plannedSince(t, opts.CommittedPositions)
	}
	if err := closeFirst(); err != nil {
		t.Fatal(err)
	}

	// While no worker runs, writes go on and cleanup removes what capture
	// copied.
	time.Sleep(time.Second)
	stop()
	awaitCaptured(t, ctx, ms.DB)
	exec(t, ctx, ms.DB, `DECLARE @lsn binary(10) = sys.fn_cdc_get_max_lsn();
EXEC sys.sp_cdc_cleanup_change_table @capture_instance = N'dbo_purged_rows', @low_water_mark = @lsn, @threshold = 100000`)

	opts.Attempt.Token++
	opts.CommittedPositions = maps.Clone(opts.CommittedPositions)
	// The change tables are read from the window's LSN, so that is what they
	// lack.
	if unexpected, err := src.OpenStream(ctx, opts); err == nil || !strings.Contains(err.Error(), "after "+since+" are no longer in capture instance") {
		if unexpected != nil {
			_ = unexpected.Close(ctx)
		}
		t.Fatalf("open behind cleanup = %v, want a refusal after the window's LSN %s", err, since)
	}

	// A resync starts a new generation from nothing and copies what the table
	// holds now.
	opts.Attempt.Generation++
	opts.Attempt.Token++
	opts.CommittedPositions = filament.DomainPositions{}
	opts.MembershipRevision++
	resynced := &collector{}
	defer resynced.Release()
	session, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	readBaseline(t, ctx, session, resynced, filament.DomainPositions{})
	if got, want := appliedRows(t, resynced, table), sourceRows(t, ctx, ms.DB, table); !maps.Equal(got, want) {
		t.Fatalf("resynced destination differs from the source: %s", rowsDiff(got, want))
	}
}

// plannedSince is the LSN the certified baseline cursor's next window was
// planned at, when that is older than the certified log position, and empty
// otherwise.
func plannedSince(t *testing.T, positions filament.DomainPositions) string {
	t.Helper()
	var since, at string
	for _, p := range positions {
		switch p.Codec {
		case source.PositionCodec:
			at = string(p.Value)
		case source.BaselineCodec:
			cursor, ok := baselineCursor(t, filament.DomainPositions{{}: p})
			if !ok {
				continue
			}
			var progress struct {
				Hi    []string `json:"hi"`
				Since string   `json:"since"`
			}
			if len(cursor.Token) > 0 {
				if err := json.Unmarshal(cursor.Token, &progress); err != nil {
					t.Fatal(err)
				}
			}
			if cursor.Seq >= 2 && len(progress.Hi) > 0 {
				since = progress.Since
			}
		}
	}
	if since == "" || since == at {
		return ""
	}
	return since
}
