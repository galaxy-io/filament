//go:build integration

package cdc_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/galaxy-io/filament/tests/internal/testutil"
)

// A window holds its rows until the session reads the change tables past it,
// so wide rows make windows of fewer rows: 300 rows of half a MiB do not fit
// one window of a thousand. A larger window_mib makes fewer windows.
func TestSQLServerContinuousWideRowsMakeSmallerWindows(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	exec(t, ctx, ms.DB, "CREATE TABLE dbo.wide_rows (id bigint PRIMARY KEY, body varchar(max) NOT NULL)",
		`WITH n AS (SELECT TOP (300) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS n FROM sys.all_columns)
INSERT INTO dbo.wide_rows SELECT n, REPLICATE(CAST('w' AS varchar(max)), 512 * 1024) FROM n`)
	enableCapture(t, ctx, ms.DB, "wide_rows")
	windows, out := copyWideRows(t, ctx, ms.DSN, "wide-rows", map[string]any{"shard_rows": 1000})
	defer out.Release()
	// Every seeded row arrives once, and nothing else does.
	seen := map[string]int{}
	for _, record := range testutil.DataRecords(out.Records) {
		seen[record.ID]++
	}
	for id := 1; id <= 300; id++ {
		if n := seen[strconv.Itoa(id)]; n != 1 {
			t.Errorf("row %d arrived %d times, want once", id, n)
		}
		delete(seen, strconv.Itoa(id))
	}
	if len(seen) > 0 {
		t.Errorf("rows the table never held arrived: %v", seen)
	}
	// The anchor, then windows of about 128 rows: 64 MiB of half-MiB rows.
	if windows < 4 {
		t.Fatalf("baseline took %d epochs, want the anchor and at least three windows", windows)
	}
	t.Logf("%d baseline epochs", windows)

	// window_mib of 256 holds every row in one window.
	bigger, again := copyWideRows(t, ctx, ms.DSN, "wide-rows-256", map[string]any{"shard_rows": 1000, "window_mib": 256})
	defer again.Release()
	if bigger >= windows {
		t.Fatalf("256 MiB windows took %d epochs, the default %d", bigger, windows)
	}
}

// copyWideRows copies wide_rows on a new stream and returns the last baseline
// epoch's sequence with what it delivered.
func copyWideRows(t *testing.T, ctx context.Context, dsn, stream string, config map[string]any) (int, *collector) {
	t.Helper()
	src := newSource(t, ctx, dsn, config)
	session, err := src.OpenStream(ctx, streamOpts(stream, "wide_rows"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	out := &collector{}
	windows := 0
	for done := false; !done; {
		coverage := readEpoch(t, ctx, session, out)
		if cursor, ok := baselineCursor(t, coverage.Positions); ok && !cursor.Planned() {
			windows = max(windows, cursor.Seq)
			done = cursor.Done
		}
	}
	return windows, out
}
