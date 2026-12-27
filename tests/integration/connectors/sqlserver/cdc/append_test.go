//go:build integration

package cdc_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/tests/internal/testutil"
)

// An append destination keeps every row it is sent, so each row comes from
// the baseline or from the change tables, never both, whichever window holds
// it when it changes.
func TestSQLServerContinuousAppendSendsEachRowOnce(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	seedTable(t, ctx, ms.DB, "append_once", 3000)
	// Windows of a thousand rows.
	src := newSource(t, ctx, ms.DSN, map[string]any{"shard_rows": 1000})
	opts := streamOpts("append-once", "append_once")
	opts.Appends = map[string]bool{"append_once": true}
	session, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	out := &collector{}
	defer out.Release()
	read := func() filament.Coverage { return readEpoch(t, ctx, session, out) }
	sent := func() (baseline, log map[string]int) {
		baseline, log = map[string]int{}, map[string]int{}
		for _, record := range testutil.DataRecords(out.Records) {
			if record.LSN == "" {
				baseline[record.ID]++
			} else {
				log[record.ID]++
			}
		}
		return baseline, log
	}

	// Changes to rows landed, in the window being read, and past it.
	landed, _ := sent()
	for ; len(landed) == 0; landed, _ = sent() {
		read()
	}
	exec(t, ctx, ms.DB, `UPDATE dbo.append_once SET v = 'changed' WHERE id IN (10, 1500, 2999)`,
		`DELETE FROM dbo.append_once WHERE id IN (20, 1600, 2998)`,
		`INSERT INTO dbo.append_once VALUES (4000, 'new'), (5000, 'new')`,
		`UPDATE dbo.append_once SET id = 6000 WHERE id = 1700`)
	activated := false
	for range 300 {
		if activated = activated || len(read().Activated) > 0; activated {
			break
		}
	}
	if !activated {
		t.Fatal("the baseline never finished")
	}
	exec(t, ctx, ms.DB, `UPDATE dbo.append_once SET v = 'after' WHERE id = 3000`)
	for _, log := sent(); log["3000"] == 0; _, log = sent() {
		read()
	}
	baseline, log := sent()
	for id := 1; id <= 6000; id++ {
		key := strconv.Itoa(id)
		deleted := id == 20 || id == 1600 || id == 2998 || id == 1700
		changed := deleted || id == 10 || id == 1500 || id == 2999
		exists := id <= 3000 || id == 4000 || id == 5000 || id == 6000
		switch {
		case landed[key] > 0 && (baseline[key] != 1 || (log[key] == 1) != changed || log[key] > 1):
			t.Errorf("landed row %d sent %d times by the baseline and %d by the log", id, baseline[key], log[key])
		case landed[key] > 0:
		case (id == 1600 || id == 1700) && (baseline[key] != 0 || log[key] != 1):
			// Deleted in the window being read: the change tables send it.
			t.Errorf("row %d deleted in the window being read: baseline %d log %d, want 0 and 1", id, baseline[key], log[key])
		case id == 2998 && (baseline[key] != 0 || log[key] != 0):
			// Deleted past it: no window reads it, and the stream drops it.
			t.Errorf("row 2998 deleted past the window being read: baseline %d log %d, want 0 and 0", baseline[key], log[key])
		case deleted && baseline[key] != 0:
			t.Errorf("deleted row %d sent by the baseline", id)
		case id == 3000 && (baseline[key] != 1 || log[key] != 1):
			t.Errorf("row 3000 baseline %d log %d, want 1 and 1", baseline[key], log[key])
		case id != 3000 && !deleted && exists && baseline[key]+log[key] != 1:
			t.Errorf("row %d sent %d times by the baseline and %d by the log, want once", id, baseline[key], log[key])
		case !exists && baseline[key]+log[key] != 0:
			t.Errorf("row %d never existed and was sent", id)
		}
	}
}

// A key Go cannot order makes the baseline merge its rows, so a row it lands
// may also come from the change tables. An append destination would keep
// both, so such a table is refused before anything is sent.
func TestSQLServerContinuousAppendRefusesMergedBaselines(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	exec(t, ctx, ms.DB, "CREATE TABLE dbo.append_collated (id varchar(20) PRIMARY KEY, v nvarchar(100) NOT NULL)",
		"INSERT INTO dbo.append_collated VALUES ('a', N'x'), ('B', N'y')")
	enableCapture(t, ctx, ms.DB, "append_collated")
	src := newSource(t, ctx, ms.DSN, nil)
	opts := streamOpts("append-collated", "append_collated")
	opts.Appends = map[string]bool{"append_collated": true}
	if session, err := src.OpenStream(ctx, opts); err == nil || !strings.Contains(err.Error(), "cannot order") {
		if session != nil {
			_ = session.Close(context.Background())
		}
		t.Fatalf("open = %v, want a refusal of the collated key", err)
	}
	// A destination that merges takes the same table.
	opts.Appends = nil
	session, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	_ = session.Close(context.Background())
}
