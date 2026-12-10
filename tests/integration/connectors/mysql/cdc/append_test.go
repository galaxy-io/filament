//go:build integration

package cdc_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// An append destination keeps every row it is sent, so each row comes from
// the baseline or from the log, never both, whichever window holds it when it
// changes.
func TestMySQLContinuousAppendSendsEachRowOnce(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	exec := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := db.DB.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	exec(`CREATE TABLE append_once (id bigint PRIMARY KEY, name varchar(200) NOT NULL)`,
		`SET SESSION cte_max_recursion_depth = 10000`,
		`INSERT INTO append_once WITH RECURSIVE g(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM g WHERE n < 3000) SELECT n, REPEAT('x', 100) FROM g`)
	src := mysqlsource.New()
	// Windows of a thousand rows.
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "page_size": 10})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
		Resources:  []string{"append_once"},
		Membership: map[string]filament.ReplicationStreamResourceStatus{"append_once": filament.ReplicationStreamResourcePending},
		Attempt:    filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "append-once", Generation: 1, Token: 1}, MembershipRevision: 1,
		CheckAuthority: func(context.Context) error { return nil },
		Appends:        map[string]bool{"append_once": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	out := &collector{}
	defer out.Release()
	read := func() filament.Coverage {
		t.Helper()
		coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 100000, MaxWait: time.Second, MaxAge: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if len(coverage.Positions) > 0 {
			if err := session.Acknowledge(ctx, coverage); err != nil {
				t.Fatal(err)
			}
		}
		return coverage
	}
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
	exec(`UPDATE append_once SET name = 'changed' WHERE id IN (10, 1500, 2999)`,
		`DELETE FROM append_once WHERE id IN (20, 1600, 2998)`,
		`INSERT INTO append_once VALUES (4000, 'new'), (5000, 'new')`)
	activated := false
	for range 200 {
		if activated = activated || len(read().Activated) > 0; activated {
			break
		}
	}
	if !activated {
		t.Fatal("the baseline never finished")
	}
	exec(`UPDATE append_once SET name = 'after' WHERE id = 3000`)
	for _, log := sent(); log["3000"] == 0; _, log = sent() {
		read()
	}
	baseline, log := sent()
	for id := 1; id <= 5000; id++ {
		key := strconv.Itoa(id)
		deleted := id == 20 || id == 1600 || id == 2998
		changed := deleted || id == 10 || id == 1500 || id == 2999
		exists := id <= 3000 || id == 4000 || id == 5000
		switch {
		case landed[key] > 0 && (baseline[key] != 1 || (log[key] == 1) != changed || log[key] > 1):
			t.Errorf("landed row %d sent %d times by the baseline and %d by the log", id, baseline[key], log[key])
		case landed[key] > 0:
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
// may also come from the binlog. An append destination would keep both, so
// such a table is refused before anything is sent.
func TestMySQLContinuousAppendRefusesMergedBaselines(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for _, statement := range []string{
		"CREATE TABLE append_collated (id varchar(20) PRIMARY KEY, name text NOT NULL)",
		"INSERT INTO append_collated VALUES ('a', 'x'), ('B', 'y')",
	} {
		if _, err := db.DB.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc"})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	opts := filament.StreamOpenOpts{
		Resources:  []string{"append_collated"},
		Membership: map[string]filament.ReplicationStreamResourceStatus{"append_collated": filament.ReplicationStreamResourcePending},
		Attempt:    filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "append-collated", Generation: 1, Token: 1}, MembershipRevision: 1,
		CheckAuthority: func(context.Context) error { return nil },
		Appends:        map[string]bool{"append_collated": true},
	}
	if session, err := src.OpenStream(ctx, opts); err == nil || !strings.Contains(err.Error(), "collation") {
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
