//go:build integration

package cdc_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A replica identity index that leaves out the primary key makes Postgres log
// the old row of an update or delete as the index columns alone. A delete
// decoded from it has no key to delete by, an update that changes the index has
// no old key, and a key change that keeps the index logs no old row at all.

// identityTable makes a table keyed on id whose identity, once identity runs,
// is a unique index without id. Partitioned, the index is on its leaf.
func identityTable(name string, partitioned bool) (create, identity string) {
	if partitioned {
		return `CREATE TABLE ` + name + ` (region text NOT NULL, id bigint NOT NULL, code text NOT NULL, PRIMARY KEY (region, id)) PARTITION BY LIST (region);
				CREATE TABLE ` + name + `_eu PARTITION OF ` + name + ` FOR VALUES IN ('eu');
				INSERT INTO ` + name + ` VALUES ('eu', 1, 'a'), ('eu', 2, 'b');`,
			`CREATE UNIQUE INDEX ` + name + `_eu_code ON ` + name + `_eu (region, code);
				ALTER TABLE ` + name + `_eu REPLICA IDENTITY USING INDEX ` + name + `_eu_code;`
	}
	return `CREATE TABLE ` + name + ` (id bigint PRIMARY KEY, code text NOT NULL);
			INSERT INTO ` + name + ` VALUES (1, 'a'), (2, 'b');`,
		`CREATE UNIQUE INDEX ` + name + `_code ON ` + name + ` (code);
			ALTER TABLE ` + name + ` REPLICA IDENTITY USING INDEX ` + name + `_code;`
}

func TestPostgresCDCRefusesIdentityIndexWithoutKey(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgresCDC(t)
	for _, tc := range []struct{ name, table, want string }{
		{"table", "cdc_identity_nokey", `replica identity index "cdc_identity_nokey_code" of public.cdc_identity_nokey leaves out primary-key column "id"`},
		{"partition", "cdc_identity_nokey_parts", `replica identity index "cdc_identity_nokey_parts_eu_code" of partition public.cdc_identity_nokey_parts_eu of public.cdc_identity_nokey_parts leaves out primary-key column "id"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			create, identity := identityTable(tc.table, tc.name == "partition")
			if _, err := pg.Pool().Exec(ctx, create+identity); err != nil {
				t.Fatal(err)
			}
			slot := "filament_test_" + tc.table
			src := pgsource.New()
			if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "slot_name": slot})); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = src.Teardown(context.Background()) }()
			err := src.ExtractChanges(ctx, &testutil.CollectSink{}, filament.ChangeExtractOpts{Resources: []string{tc.table}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ExtractChanges = %v, want %s", err, tc.want)
			}
			var published bool
			if err := pg.Pool().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_publication WHERE pubname = $1)`, slot).Scan(&published); err != nil {
				t.Fatal(err)
			}
			if published {
				t.Fatal("a refused table created its publication")
			}
		})
	}
}

// A table given such an identity after a scheduled run is refused by the next,
// before it reads a delete it would lose.
func TestPostgresCDCRefusesIdentityIndexWithoutKeyOnResume(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgresCDC(t)
	create, identity := identityTable("cdc_identity_nokey_resume", false)
	if _, err := pg.Pool().Exec(ctx, create); err != nil {
		t.Fatal(err)
	}
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "slot_name": "filament_test_identity_nokey_resume"})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	resources := []string{"cdc_identity_nokey_resume"}
	initial := &testutil.CollectSink{}
	if err := src.ExtractChanges(ctx, initial, filament.ChangeExtractOpts{Resources: resources}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Pool().Exec(ctx, identity+`DELETE FROM cdc_identity_nokey_resume WHERE id = 1;`); err != nil {
		t.Fatal(err)
	}
	changes := &testutil.CollectSink{}
	err := src.ExtractChanges(ctx, changes, filament.ChangeExtractOpts{
		Resources:   resources,
		Checkpoints: map[string]filament.Checkpoint{resources[0]: testutil.StreamCheckpoint(t, initial.Records, resources[0])},
	})
	if err == nil || !strings.Contains(err.Error(), `leaves out primary-key column "id"`) {
		t.Fatalf("ExtractChanges = %v with changes %#v, want the identity refused", err, testutil.DataRecords(changes.Records))
	}
}

// A continuous stream that is open when the identity changes stops on the next
// change it would apply wrongly.
func TestPostgresContinuousStopsOnIdentityIndexWithoutKey(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	for _, tc := range []struct {
		name, table string
		partitioned bool
		change      string
	}{
		{"delete", "continuous_identity_delete", false, `DELETE FROM continuous_identity_delete WHERE id = 1`},
		{"identity change", "continuous_identity_update", false, `UPDATE continuous_identity_update SET code = 'z' WHERE id = 1`},
		{"key change", "continuous_identity_rekey", false, `UPDATE continuous_identity_rekey SET id = 3 WHERE id = 1`},
		// The partitioned table's own identity is still its key, so only the
		// old row tells.
		{"partition delete", "continuous_identity_parts", true, `DELETE FROM continuous_identity_parts WHERE id = 1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			create, identity := identityTable(tc.table, tc.partitioned)
			if _, err := pg.Pool().Exec(ctx, create); err != nil {
				t.Fatal(err)
			}
			src := pgsource.New()
			if err := src.Configure(ctx, filament.NewConfig(map[string]any{
				"dsn": pg.DSN(), "replication": "cdc", "snapshot_mode": "none",
			})); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = src.Teardown(context.Background()) }()
			session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
				Resources:      []string{tc.table},
				Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: tc.table, Generation: 1, Token: 1},
				CheckAuthority: func(context.Context) error { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = session.Close(context.Background()) }()
			out := &continuousCollector{}
			defer out.Release()
			if _, err := pg.Pool().Exec(ctx, identity+tc.change); err != nil {
				t.Fatal(err)
			}
			_, err = session.Read(ctx, out, filament.Boundary{MaxRecords: 10, MaxWait: 2 * time.Second})
			if err == nil || !strings.Contains(err.Error(), "replica identity") || !strings.Contains(err.Error(), `primary-key column "id"`) {
				t.Fatalf("Read = %v with changes %#v, want the identity refused", err, testutil.DataRecords(out.Records))
			}
		})
	}
}
