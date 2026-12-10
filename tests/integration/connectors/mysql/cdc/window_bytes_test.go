//go:build integration

package cdc_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/streamkit"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A window holds its rows until the binlog reaches it, so wide rows make
// windows of fewer rows: 300 rows of half a MiB do not fit one window of a
// thousand.
func TestMySQLContinuousWideRowsMakeSmallerWindows(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, statement := range []string{
		"CREATE TABLE wide_rows (id bigint PRIMARY KEY, body longtext NOT NULL)",
		"INSERT INTO wide_rows WITH RECURSIVE g(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM g WHERE n < 300) SELECT n, REPEAT('w', 512 * 1024) FROM g",
		"ANALYZE TABLE wide_rows",
	} {
		if _, err := db.DB.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "page_size": 10})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
		Resources:  []string{"wide_rows"},
		Membership: map[string]filament.ReplicationStreamResourceStatus{"wide_rows": filament.ReplicationStreamResourcePending}, MembershipRevision: 1,
		Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "wide-rows", Generation: 1, Token: 1},
		CheckAuthority: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	out := &collector{}
	defer out.Release()
	windows := 0
	for done := false; !done; {
		coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 100000, MaxWait: 200 * time.Millisecond, MaxAge: 500 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		if len(coverage.Positions) == 0 {
			continue
		}
		if err := session.Acknowledge(ctx, coverage); err != nil {
			t.Fatal(err)
		}
		for _, p := range coverage.Positions {
			if p.Codec != mysqlsource.BaselineCodec {
				continue
			}
			cursor, err := streamkit.ParseBaselineCursor(p.Codec, p)
			if err != nil {
				t.Fatal(err)
			}
			windows = max(windows, int(cursor.Seq))
			done = cursor.Done
		}
	}
	// Every seeded row arrives once, and nothing else does.
	seen := map[string]int{}
	for _, record := range testutil.DataRecords(out.Records) {
		seen[record.ID]++
	}
	for id := 1; id <= 300; id++ {
		if n := seen[strconv.Itoa(id)]; n != 1 {
			t.Errorf("row %d arrived %d times, want once", id, n)
		}
		delete(seen, strconv.Itoa(id))
	}
	if len(seen) > 0 {
		t.Errorf("rows the table never held arrived: %v", seen)
	}
	// The anchor, then windows of about 128 rows: 64 MiB of half-MiB rows.
	if windows < 4 {
		t.Fatalf("baseline took %d epochs, want the anchor and at least three windows", windows)
	}
	t.Logf("%d baseline epochs", windows)
}
