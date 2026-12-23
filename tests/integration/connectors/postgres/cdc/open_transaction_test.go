//go:build integration

package cdc_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

var errCyclePaused = errors.New("cycle paused")

// pausingWriter stops the cycle once `after` change rows have reached the
// sink, as a pause does.
type pausingWriter struct {
	filament.RowWriter
	rows  *int
	after int
}

func (w pausingWriter) EndRow(meta filament.RowMeta) error {
	if err := w.RowWriter.EndRow(meta); err != nil {
		return err
	}
	*w.rows++
	if *w.rows == w.after {
		return errCyclePaused
	}
	return nil
}

// boundedCycles runs one table's bounded CDC cycles the way the runner does.
type boundedCycles struct {
	t        *testing.T
	ctx      context.Context
	src      *pgsource.Source
	resource string
	cursor   filament.DomainPositions
}

func newBoundedCycles(t *testing.T, ctx context.Context, pg *testcontainers.PG, resource string) *boundedCycles {
	t.Helper()
	if _, err := pg.Pool().Exec(ctx, `CREATE TABLE `+resource+` (id bigint PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{
		"dsn": pg.DSN(), "slot_name": "filament_" + resource,
	})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	c := &boundedCycles{t: t, ctx: ctx, src: src, resource: resource}
	c.run(0)
	return c
}

// run extracts one cycle, paused after pauseAfter rows when pauseAfter > 0,
// and returns the ids it delivered.
func (c *boundedCycles) run(pauseAfter int) (ids []string, paused bool) {
	c.t.Helper()
	out := &testutil.CollectSink{}
	defer out.Release()
	if pauseAfter > 0 {
		rows := 0
		out.SetWriterWrapper(func(w filament.RowWriter) filament.RowWriter {
			return pausingWriter{RowWriter: w, rows: &rows, after: pauseAfter}
		})
	}
	opts := testutil.DrainOptions{StreamID: c.resource, Resources: []string{c.resource}}
	if c.cursor != nil {
		opts.Positions = c.cursor
	}
	err := testutil.Drain(c.ctx, c.src, out, opts)
	if paused = errors.Is(err, errCyclePaused); err != nil && !paused {
		c.t.Fatal(err)
	}
	rows := testutil.DataRecords(out.Records)
	for _, rec := range rows {
		ids = append(ids, rec.ID)
	}
	c.cursor = out.Positions
	return ids, paused
}

// A transaction that writes before a bounded cycle's final position and
// commits after it must reach the next cycle whole.
func TestBoundedCDCDeliversTransactionOpenAcrossCycles(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cycles := newBoundedCycles(t, ctx, pg, "open_txn")

	open, err := pg.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open.Rollback(context.Background()) }()
	if _, err := open.Exec(ctx, `INSERT INTO open_txn VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Pool().Exec(ctx, `INSERT INTO open_txn VALUES (2)`); err != nil {
		t.Fatal(err)
	}
	if ids, _ := cycles.run(0); !slices.Equal(ids, []string{"2"}) {
		t.Fatalf("cycle with an open transaction delivered %v, want [2]", ids)
	}

	if err := open.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if ids, _ := cycles.run(0); !slices.Equal(ids, []string{"1"}) {
		t.Fatalf("cycle after the commit delivered %v, want [1]", ids)
	}
}

// A run paused on a row that such a transaction wrote before the previous
// cycle's final position must resume from it, and deliver the rest.
func TestBoundedCDCResumesPauseInsideTransactionOpenAcrossCycles(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cycles := newBoundedCycles(t, ctx, pg, "open_txn_pause")

	open, err := pg.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open.Rollback(context.Background()) }()
	if _, err := open.Exec(ctx, `INSERT INTO open_txn_pause VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Pool().Exec(ctx, `INSERT INTO open_txn_pause VALUES (2)`); err != nil {
		t.Fatal(err)
	}
	if ids, _ := cycles.run(0); !slices.Equal(ids, []string{"2"}) {
		t.Fatalf("cycle with an open transaction delivered %v, want [2]", ids)
	}
	if _, err := open.Exec(ctx, `INSERT INTO open_txn_pause VALUES (3)`); err != nil {
		t.Fatal(err)
	}
	if err := open.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if ids, paused := cycles.run(1); !paused || !slices.Equal(ids, []string{"1"}) {
		t.Fatalf("paused cycle delivered %v (paused %v), want [1] then a pause", ids, paused)
	}
	// The row the pause stopped on is delivered again, as after any resume.
	if ids, _ := cycles.run(0); !slices.Equal(ids, []string{"1", "3"}) {
		t.Fatalf("resumed cycle delivered %v, want [1 3]", ids)
	}
}

func TestBoundedCDCPauseReplaysWholeTransaction(t *testing.T) {
	const rows, pauseAfter = 3000, 1000
	pg := testcontainers.SharedPostgresCDC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cycles := newBoundedCycles(t, ctx, pg, "large_txn")
	if _, err := pg.Pool().Exec(ctx, `INSERT INTO large_txn SELECT generate_series(1, $1)`, rows); err != nil {
		t.Fatal(err)
	}

	if ids, paused := cycles.run(pauseAfter); !paused || len(ids) != pauseAfter {
		t.Fatalf("pause delivered %d rows", len(ids))
	}
	ids, paused := cycles.run(0)
	if paused || len(ids) != rows {
		t.Fatalf("resume delivered %d rows", len(ids))
	}
	for id := 1; id <= rows; id++ {
		if ids[id-1] != strconv.Itoa(id) {
			t.Fatalf("row %d was never delivered", id)
		}
	}
}
