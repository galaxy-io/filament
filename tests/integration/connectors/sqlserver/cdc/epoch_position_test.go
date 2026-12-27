//go:build integration

package cdc_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/tests/internal/testutil"
)

// A poll can read many transactions while a boundary asks for one record. An
// epoch still ends where the stream reports a position, so it never holds a
// change past the position it certifies, which a restart would send again.
func TestSQLServerContinuousEpochHoldsNoChangePastItsPosition(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	exec(t, ctx, ms.DB, `CREATE TABLE dbo.epoch_position (id bigint PRIMARY KEY, v varchar(20) NOT NULL)`)
	enableCapture(t, ctx, ms.DB, "epoch_position")
	src := newSource(t, ctx, ms.DSN, map[string]any{"snapshot_mode": "none"})
	opts := streamOpts("epoch-position", "epoch_position")
	opts.Membership = nil
	opts.Appends = map[string]bool{"epoch_position": true}
	session, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	// Five transactions that one poll reads together.
	for id := 1; id <= 5; id++ {
		exec(t, ctx, ms.DB, fmt.Sprintf(`INSERT INTO dbo.epoch_position VALUES (%d, 'row')`, id))
	}
	awaitCaptured(t, ctx, ms.DB)

	out := &collector{}
	defer out.Release()
	for range 60 {
		before := len(out.Records)
		coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 1, MaxWait: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		records := testutil.DataRecords(out.Records[before:])
		if len(coverage.Positions) == 0 {
			if len(records) > 0 {
				t.Fatalf("an epoch with no position holds %d rows", len(records))
			}
			continue
		}
		var at string
		for _, p := range coverage.Positions {
			at = string(p.Value)
		}
		for _, r := range records {
			if r.LSN > at {
				t.Fatalf("an epoch certified at %s holds row %s of %s", at, r.ID, r.LSN)
			}
		}
		if err := session.Acknowledge(ctx, coverage); err != nil {
			t.Fatal(err)
		}
		if len(testutil.DataRecords(out.Records)) == 5 {
			return
		}
	}
	t.Fatalf("read %d of 5 rows", len(testutil.DataRecords(out.Records)))
}
