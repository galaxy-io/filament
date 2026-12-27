//go:build integration

package cdc_test

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
)

// A window that landed but was not certified is read again after a restart,
// and lands under the same name, so the destination skips it. Rows loaded into
// its range in between do not change the name, however many there are.
func TestSQLServerContinuousRetriedWindowLandsUnderItsName(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// Keys 10 apart leave room for rows inside every window.
	exec(t, ctx, ms.DB, "CREATE TABLE dbo.retry_landing (id bigint PRIMARY KEY, v varchar(200) NOT NULL)",
		`WITH n AS (SELECT TOP (300) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS n FROM sys.all_columns)
INSERT INTO dbo.retry_landing SELECT n * 10, 'seed' FROM n`)
	enableCapture(t, ctx, ms.DB, "retry_landing")
	src := newSource(t, ctx, ms.DSN, map[string]any{"shard_rows": 100})
	opts := streamOpts("retry-landing", "retry_landing")
	opts.Appends = map[string]bool{"retry_landing": true}
	open := func() filament.StreamSession {
		session, err := src.OpenStream(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	// landing reads until an epoch lands a window, certifying the epochs
	// before it, and returns the window's landing name.
	landing := func(session filament.StreamSession, out *collector) string {
		for range 300 {
			seen := len(out.controls)
			coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 5000, MaxWait: 200 * time.Millisecond, MaxAge: 500 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			for _, control := range out.controls[seen:] {
				if control.Kind == filament.KnownNewKeys {
					return control.Landing
				}
			}
			if len(coverage.Positions) == 0 {
				continue
			}
			if err := session.Acknowledge(ctx, coverage); err != nil {
				t.Fatal(err)
			}
			maps.Copy(opts.CommittedPositions, coverage.Positions)
		}
		t.Fatal("no window landed")
		return ""
	}

	first := &collector{}
	defer first.Release()
	session := open()
	landed := landing(session, first)
	// The destination committed the window, and the worker stopped before
	// certifying it.
	if err := session.Close(ctx); err != nil {
		t.Fatal(err)
	}
	// Twice the rows a window plans, inside every window's range.
	exec(t, ctx, ms.DB, `WITH n AS (SELECT TOP (600) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS n FROM sys.all_columns)
INSERT INTO dbo.retry_landing SELECT n * 5 - 4, 'loaded' FROM n`)

	second := &collector{}
	defer second.Release()
	opts.Attempt.Token++
	session = open()
	defer func() { _ = session.Close(context.Background()) }()
	if again := landing(session, second); again != landed {
		t.Fatalf("the window read again landed as %q, first as %q", again, landed)
	}
}
