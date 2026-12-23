//go:build integration

package cdc_test

import (
	"context"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

func TestBoundedResumeAfterMultirowCommit(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const resource = "repro_tie"
	if _, err := pg.Pool().Exec(ctx, `CREATE TABLE repro_tie (id bigint PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{
		"dsn": pg.DSN(), "slot_name": "filament_seq_tie",
	})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	initial := &testutil.CollectSink{}
	defer initial.Release()
	if err := testutil.Drain(ctx, src, initial, testutil.DrainOptions{StreamID: "seq_tie", Resources: []string{resource}}); err != nil {
		t.Fatal(err)
	}
	start := initial.Positions
	if _, err := pg.Pool().Exec(ctx, `INSERT INTO repro_tie VALUES (1), (2), (3)`); err != nil {
		t.Fatal(err)
	}
	changes := &testutil.CollectSink{}
	defer changes.Release()
	if err := testutil.Drain(ctx, src, changes, testutil.DrainOptions{
		StreamID:  "seq_tie",
		Resources: []string{resource}, Positions: start,
	}); err != nil {
		t.Fatal(err)
	}
	if rows := testutil.DataRecords(changes.Records); len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}
	mark := changes.Positions
	idle := &testutil.CollectSink{}
	defer idle.Release()
	if err := testutil.Drain(ctx, src, idle, testutil.DrainOptions{
		StreamID:  "seq_tie",
		Resources: []string{resource}, Positions: mark,
	}); err != nil {
		t.Fatal(err)
	}
	if rows := testutil.DataRecords(idle.Records); len(rows) != 0 {
		t.Fatalf("resuming replayed previous cycle's rows: %#v", rows)
	}
}
