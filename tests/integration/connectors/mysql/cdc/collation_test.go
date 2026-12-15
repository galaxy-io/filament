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
	db := testcontainers.SharedMySQL(t)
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

// A key MySQL orders by a collation reads in merged windows, each after the
// last key landed in that order. Changing the collation mid-baseline, while a
// session runs or while none does, moves keys behind the last one landed, so
// the table is copied again under the new order. Keys a0000 on sort after
// every K key by bytes and before them case-insensitively.
func TestMySQLContinuousMergedKeyCollationChange(t *testing.T) {
	for _, c := range []struct {
		name string
		down bool
	}{{"running", false}, {"down", true}} {
		t.Run(c.name, func(t *testing.T) {
			db := testcontainers.SharedMySQL(t)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			const table = "merged_collation"
			exec := func(statements ...string) {
				t.Helper()
				for _, statement := range statements {
					if _, err := db.DB.ExecContext(ctx, statement); err != nil {
						t.Fatalf("%s: %v", statement, err)
					}
				}
			}
			exec("CREATE TABLE " + table + " (id varchar(20) COLLATE utf8mb4_bin PRIMARY KEY, v varchar(20) NOT NULL)")
			for i := range 300 {
				exec(fmt.Sprintf("INSERT INTO %s VALUES ('K%04d', 'seed')", table, i))
			}
			for i := range 50 {
				exec(fmt.Sprintf("INSERT INTO %s VALUES ('a%04d', 'seed')", table, i))
			}
			src := mysqlsource.New()
			if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "page_size": 1, "server_id": 62485})); err != nil {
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
			if c.down {
				_ = session.Close(context.Background())
			}
			exec("ALTER TABLE " + table + " MODIFY id varchar(20) COLLATE utf8mb4_0900_ai_ci")
			for reads := 0; !c.down; reads++ {
				if reads > 200 {
					t.Fatal("the session read on past the collation change")
				}
				coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 5000, MaxWait: 200 * time.Millisecond, MaxAge: 500 * time.Millisecond})
				if err != nil {
					if !strings.Contains(err.Error(), "changed during the session") {
						t.Fatalf("err = %v, want the session to end at the collation change", err)
					}
					_ = session.Close(context.Background())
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
		})
	}
}

func TestMySQLContinuousTextKeyRequiresUTF8(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	const table = "text_key"
	if _, err := db.DB.ExecContext(ctx, "CREATE TABLE text_key (id varchar(20) COLLATE utf8mb4_0900_bin PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN + "&charset=latin1", "replication": "cdc"})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
		Resources: []string{table}, Membership: map[string]filament.ReplicationStreamResourceStatus{table: filament.ReplicationStreamResourcePending}, MembershipRevision: 1,
		Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: table, Generation: 1, Token: 1},
		CheckAuthority: func(context.Context) error { return nil },
	})
	if err == nil {
		_ = session.Close(ctx)
		t.Fatal("accepted latin1 for a utf8mb4 text key")
	}
	if !strings.Contains(err.Error(), "charset=utf8mb4") {
		t.Fatal(err)
	}
}
