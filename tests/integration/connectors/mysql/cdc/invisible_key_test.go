//go:build integration

package cdc_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A table created without a primary key while sql_generate_invisible_primary_key
// is on gets an invisible my_row_id key, which a run reads and keys on. A
// stream refuses a table with no primary key, visible or not.
func TestMySQLInvisiblePrimaryKey(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := db.DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	// exec fails the test it is given, so a subtest's failure stops only that
	// subtest.
	exec := func(t *testing.T, statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	exec(t, "SET SESSION sql_generate_invisible_primary_key = ON",
		"CREATE TABLE invisible_bounded (name varchar(40) NOT NULL, v int)",
		"CREATE TABLE invisible_continuous (name varchar(40) NOT NULL, v int)",
		"INSERT INTO invisible_bounded (name, v) VALUES ('a', 1), ('b', 2), ('c', 3)",
		"INSERT INTO invisible_continuous (name, v) VALUES ('a', 1), ('b', 2), ('c', 3)")
	changes := func(records []testutil.Record) []string {
		var got []string
		for _, row := range testutil.DataRecords(records) {
			got = append(got, fmt.Sprintf("%s:%s", filament.OperationName(row.Op), row.ID))
		}
		return got
	}
	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62411})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()

	t.Run("bounded", func(t *testing.T) {
		initial := &testutil.CollectSink{}
		defer initial.Release()
		if err := src.ExtractChanges(ctx, initial, filament.ChangeExtractOpts{Resources: []string{"invisible_bounded"}}); err != nil {
			t.Fatal(err)
		}
		if got := changes(initial.Records); !slices.Equal(got, []string{"insert:1", "insert:2", "insert:3"}) {
			t.Fatalf("snapshot = %v", got)
		}
		exec(t, "UPDATE invisible_bounded SET v = 9 WHERE name = 'b'", "DELETE FROM invisible_bounded WHERE name = 'c'")
		out := &testutil.CollectSink{}
		defer out.Release()
		if err := src.ExtractChanges(ctx, out, filament.ChangeExtractOpts{
			Resources:   []string{"invisible_bounded"},
			Checkpoints: map[string]filament.Checkpoint{"invisible_bounded": testutil.StreamCheckpoint(t, initial.Records, "invisible_bounded")},
		}); err != nil {
			t.Fatal(err)
		}
		if got := changes(out.Records); !slices.Equal(got, []string{"update:2", "delete:3"}) {
			t.Fatalf("changes = %v", got)
		}
	})

	t.Run("continuous", func(t *testing.T) {
		session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
			Resources:  []string{"invisible_continuous"},
			Membership: map[string]filament.ReplicationStreamResourceStatus{"invisible_continuous": filament.ReplicationStreamResourcePending}, MembershipRevision: 1,
			Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "invisible", Generation: 1, Token: 1},
			CheckAuthority: func(context.Context) error { return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = session.Close(context.Background()) }()
		out := &collector{}
		defer out.Release()
		exec(t, "UPDATE invisible_continuous SET v = 9 WHERE name = 'b'")
		for activated := false; !activated; {
			coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 1000, MaxWait: 300 * time.Millisecond, MaxAge: 300 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			if len(coverage.Positions) == 0 {
				continue
			}
			if err := session.Acknowledge(ctx, coverage); err != nil {
				t.Fatal(err)
			}
			activated = len(coverage.Activated) > 0
		}
		got := changes(out.Records)
		slices.Sort(got)
		// The log sends the row it changed, and the copy the others.
		if !slices.Equal(got, []string{"insert:1", "insert:3", "update:2"}) {
			t.Fatalf("records = %v", got)
		}
	})

	// A unique key is not a primary key, though InnoDB clusters on it.
	t.Run("unique key", func(t *testing.T) {
		exec(t, "SET SESSION sql_generate_invisible_primary_key = OFF",
			"CREATE TABLE unique_only (code varchar(20) NOT NULL, v int, UNIQUE KEY (code))")
		_, err := src.OpenStream(ctx, filament.StreamOpenOpts{
			Resources:      []string{"unique_only"},
			Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "unique-only", Generation: 1, Token: 1},
			CheckAuthority: func(context.Context) error { return nil },
		})
		if err == nil || !strings.Contains(err.Error(), "requires a primary key") {
			t.Fatalf("open: err = %v, want a refusal", err)
		}
	})
}
