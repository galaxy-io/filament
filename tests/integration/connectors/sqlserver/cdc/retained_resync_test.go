//go:build integration

package cdc_test

import (
	"context"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	source "github.com/galaxy-io/filament/connectors/sqlserver/source"
	"github.com/galaxy-io/filament/streamkit"
)

// A destination that keeps its rows through a resync takes the deletes
// captured before its new anchor, by key, even from a capture instance that
// lacks a column the table has now. An update that moved a row to another key
// deletes the key it moved from, or the destination keeps the row under both.
func TestSQLServerContinuousRetainedResyncAfterKeyUpdate(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	const table = "moved"
	exec(t, ctx, ms.DB, "CREATE TABLE dbo."+table+" (id bigint PRIMARY KEY, v varchar(20) NOT NULL)")
	for i := 1; i <= 20; i++ {
		exec(t, ctx, ms.DB, fmt.Sprintf("INSERT INTO dbo.%s VALUES (%d, 'seed')", table, i))
	}
	enableCapture(t, ctx, ms.DB, table)
	src := newSource(t, ctx, ms.DSN, nil)
	opts := streamOpts(table, table)
	opts.Retains = map[string]bool{table: true}
	out := &collector{}
	defer out.Release()
	first, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	readBaseline(t, ctx, first, out, opts.CommittedPositions)
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	// While no worker runs, a row moves to another key, then a column is
	// added with a capture instance that captures it, so the move is captured
	// in the columns the table had before.
	exec(t, ctx, ms.DB, "UPDATE dbo."+table+" SET id = 1001 WHERE id = 1",
		"ALTER TABLE dbo."+table+" ADD extra int NOT NULL DEFAULT 7",
		"EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'"+table+"', @capture_instance = N'"+table+"_v2', @role_name = NULL")
	if err := awaitInstance(ctx, ms.DB, table); err != nil {
		t.Fatal(err)
	}
	// The resync reads the table again from a new anchor and keeps the log
	// position.
	opts.Membership = map[string]filament.ReplicationStreamResourceStatus{table: filament.ReplicationStreamResourcePending}
	opts.MembershipRevision++
	opts.Attempt.Token++
	opts.CommittedPositions = maps.Clone(opts.CommittedPositions)
	streamkit.DropBaselineCursors(opts.CommittedPositions, []string{table})
	kept := false
	for _, p := range opts.CommittedPositions {
		kept = kept || p.Codec == source.PositionCodec
	}
	if !kept {
		t.Fatal("the resync lost the log position")
	}
	session, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	readBaseline(t, ctx, session, out, opts.CommittedPositions)
	awaitSource(t, ctx, ms.DB, table, session, out)
	// The resync copies the row in the columns the table has now.
	if got := columnValue(t, out, table, "1001", "extra"); got != "7" {
		t.Fatalf("resynced extra of 1001 = %q, want 7", got)
	}
}
