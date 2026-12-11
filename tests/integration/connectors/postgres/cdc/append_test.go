//go:build integration

package cdc_test

import (
	"context"
	"maps"
	"strconv"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// An append destination keeps every row it is sent, so each row comes from
// the baseline or from the log, never both. A transaction open at the anchor
// sends the rows committed after it through a window's merge.
func TestPostgresContinuousAppendSendsEachRowOnce(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	exec := func(sql string) {
		t.Helper()
		if _, err := pg.Pool().Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE append_once (id bigint PRIMARY KEY, name text NOT NULL);
 INSERT INTO append_once SELECT n, repeat('x', 100) FROM generate_series(1, 3000) n;`)
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "replication": "cdc", "shard_pages": 4})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	if _, err := src.PlanReplicationStream(filament.ReplicationStreamPlanningRequest{ReplicationStreamID: "append-once"}); err != nil {
		t.Fatal(err)
	}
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
	out := &continuousCollector{}
	defer out.Release()
	committed := filament.DomainPositions{}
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
			maps.Copy(committed, coverage.Positions)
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

	open, err := pg.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open.Rollback(context.Background()) }()
	if _, err := open.Exec(ctx, "SELECT txid_current()"); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO append_once SELECT n, 'seen' FROM generate_series(100001, 100005) n`)
	for baseline, _ := sent(); len(baseline) == 0; baseline, _ = sent() {
		read()
	}
	exec(`UPDATE append_once SET name = 'changed' WHERE id = 2999; DELETE FROM append_once WHERE id = 2998`)
	if err := open.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	activated := false
	for range 200 {
		activated = activated || len(read().Activated) > 0
		if _, log := sent(); activated && log["2999"] > 0 && log["2998"] > 0 {
			break
		}
	}
	baseline, log := sent()
	for id := 1; id <= 3000; id++ {
		key := strconv.Itoa(id)
		want := 1
		if id == 2998 || id == 2999 {
			want = 0
		}
		if baseline[key] != want {
			t.Errorf("row %d sent %d times by the baseline, want %d", id, baseline[key], want)
		}
	}
	for id := 100001; id <= 100005; id++ {
		key := strconv.Itoa(id)
		if baseline[key] != 1 || log[key] != 0 {
			t.Errorf("row %d committed before the anchor: baseline %d log %d, want 1 and 0", id, baseline[key], log[key])
		}
	}
	if log["2999"] != 1 || log["2998"] != 1 || !activated {
		t.Errorf("log sent 2999 %d times and 2998 %d times, activated %v", log["2999"], log["2998"], activated)
	}
}
