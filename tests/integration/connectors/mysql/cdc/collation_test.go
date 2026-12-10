//go:build integration

package cdc_test

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A baseline orders a binary-collated key by its bytes. Changing the key's
// collation mid-baseline changes the order its next windows read in, so the
// session ends there, and the next copies the table again under the new one.
// An insert that sorts before the landed keys under the new collation, and
// after them by bytes, reaches the destination.
func TestMySQLContinuousKeyCollationChange(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	const table = "collation_change"
	exec := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := db.DB.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	exec("CREATE TABLE " + table + " (id varchar(20) COLLATE utf8mb4_0900_bin PRIMARY KEY, v varchar(20) NOT NULL)")
	for i := range 300 {
		exec(fmt.Sprintf("INSERT INTO %s VALUES ('K%04d', 'seed')", table, i))
	}
	src := mysqlsource.New()
	// Windows of a hundred rows.
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "page_size": 1, "server_id": 62480})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	opts := filament.StreamOpenOpts{
		Resources:  []string{table},
		Membership: map[string]filament.ReplicationStreamResourceStatus{table: filament.ReplicationStreamResourcePending},
		Attempt:    filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: table, Generation: 1, Token: 1}, MembershipRevision: 1,
		CheckAuthority:     func(context.Context) error { return nil },
		CommittedPositions: filament.DomainPositions{},
	}
	out := &collector{}
	defer out.Release()
	session, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	for baselineSeq(t, opts.CommittedPositions) < 2 {
		coverage := readEpoch(t, ctx, session, out)
		if len(coverage.Activated) > 0 {
			t.Fatal("the baseline finished before the collation changed")
		}
		maps.Copy(opts.CommittedPositions, coverage.Positions)
	}
	exec("ALTER TABLE "+table+" MODIFY id varchar(20) COLLATE utf8mb4_0900_ai_ci", "INSERT INTO "+table+" VALUES ('a', 'after')")
	for reads := 0; ; reads++ {
		if reads > 200 {
			t.Fatal("the session read on past the collation change")
		}
		coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 5000, MaxWait: 200 * time.Millisecond, MaxAge: 500 * time.Millisecond})
		if err != nil {
			if !strings.Contains(err.Error(), "changed during the session") {
				t.Fatalf("err = %v, want the session to end at the collation change", err)
			}
			break
		}
		if len(coverage.Positions) == 0 {
			continue
		}
		if err := session.Acknowledge(ctx, coverage); err != nil {
			t.Fatal(err)
		}
		maps.Copy(opts.CommittedPositions, coverage.Positions)
	}
	_ = session.Close(context.Background())

	opts.Attempt.Token++
	opts.CommittedPositions = maps.Clone(opts.CommittedPositions)
	if session, err = src.OpenStream(ctx, opts); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	for epochs, done := 0, false; !done; epochs++ {
		if epochs > 200 {
			t.Fatal("the baseline never finished")
		}
		done = len(readEpoch(t, ctx, session, out).Activated) > 0
	}
	awaitSource(t, ctx, db.DB, table, session, out)
}
