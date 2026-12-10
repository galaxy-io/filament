//go:build integration

package cdc_test

import (
	"context"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/streamkit"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A destination that keeps its rows through a resync takes the deletes logged
// before a column change, by name. An update that moved a row to another key
// deletes the key it moved from, or the destination keeps the row under both.
func TestMySQLContinuousRetainedResyncAfterKeyUpdate(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	const table = "moved"
	exec := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := db.RootDB.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	qualified := "`" + db.Database + "`." + table
	exec("SET GLOBAL binlog_row_metadata = FULL", "CREATE TABLE "+qualified+" (id bigint PRIMARY KEY, v varchar(20) NOT NULL)")
	for i := 1; i <= 20; i++ {
		exec(fmt.Sprintf("INSERT INTO %s VALUES (%d, 'seed')", qualified, i))
	}
	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62495})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	opts := filament.StreamOpenOpts{
		Resources:  []string{table},
		Membership: map[string]filament.ReplicationStreamResourceStatus{table: filament.ReplicationStreamResourcePending},
		Retains:    map[string]bool{table: true},
		Attempt:    filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: table, Generation: 1, Token: 1}, MembershipRevision: 1,
		CheckAuthority:     func(context.Context) error { return nil },
		CommittedPositions: filament.DomainPositions{},
	}
	out := &collector{}
	defer out.Release()
	readBaseline := func() filament.StreamSession {
		t.Helper()
		session, err := src.OpenStream(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		for epochs, done := 0, false; !done; epochs++ {
			if epochs > 200 {
				t.Fatal("the baseline never finished")
			}
			coverage := readEpoch(t, ctx, session, out)
			maps.Copy(opts.CommittedPositions, coverage.Positions)
			done = len(coverage.Activated) > 0
		}
		return session
	}
	first := readBaseline()
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	// While no worker runs, a row moves to another key, then a column is
	// added, so the move is logged in the columns the table had before.
	exec("UPDATE "+qualified+" SET id = 1001 WHERE id = 1", "ALTER TABLE "+qualified+" ADD COLUMN extra int DEFAULT 7")
	// The resync reads the table again from a new anchor and keeps the log
	// position.
	opts.Membership = map[string]filament.ReplicationStreamResourceStatus{table: filament.ReplicationStreamResourcePending}
	opts.MembershipRevision++
	opts.Attempt.Token++
	opts.CommittedPositions = maps.Clone(opts.CommittedPositions)
	streamkit.DropBaselineCursors(opts.CommittedPositions, []string{table})
	kept := false
	for _, p := range opts.CommittedPositions {
		kept = kept || p.Codec == mysqlsource.PositionCodec
	}
	if !kept {
		t.Fatal("the resync lost the log position")
	}
	session := readBaseline()
	defer func() { _ = session.Close(context.Background()) }()
	awaitSource(t, ctx, db.DB, table, session, out)
}
