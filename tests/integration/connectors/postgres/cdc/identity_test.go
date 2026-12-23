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
	"github.com/galaxy-io/filament/checkpoint"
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
	tableSetup, tableIdentity := identityTable("cdc_identity_nokey", false)
	partsSetup, partsIdentity := identityTable("cdc_identity_nokey_parts", true)
	nothingSetup, _ := identityTable("cdc_identity_nothing", false)
	nothingPartsSetup, _ := identityTable("cdc_identity_nothing_parts", true)
	droppedSetup, droppedIdentity := identityTable("cdc_identity_dropped", false)
	droppedPartsSetup, droppedPartsIdentity := identityTable("cdc_identity_dropped_parts", true)
	for _, tc := range []struct{ name, table, setup, want string }{
		{"table", "cdc_identity_nokey", tableSetup + tableIdentity, `replica identity index "cdc_identity_nokey_code" of public.cdc_identity_nokey leaves out primary-key column "id"`},
		{"partition", "cdc_identity_nokey_parts", partsSetup + partsIdentity, `replica identity index "cdc_identity_nokey_parts_eu_code" of partition public.cdc_identity_nokey_parts_eu of public.cdc_identity_nokey_parts leaves out primary-key column "id"`},
		// Postgres logs an identity index's key columns, not its INCLUDE columns.
		{"key only in INCLUDE", "cdc_identity_include_id", `
			CREATE TABLE cdc_identity_include_id (id bigint PRIMARY KEY, code text NOT NULL);
			CREATE UNIQUE INDEX cdc_identity_include_id_code ON cdc_identity_include_id (code) INCLUDE (id);
			ALTER TABLE cdc_identity_include_id REPLICA IDENTITY USING INDEX cdc_identity_include_id_code;
		`, `replica identity index "cdc_identity_include_id_code" of public.cdc_identity_include_id leaves out primary-key column "id"`},
		// Publishing either would make Postgres reject the application's writes.
		{
			"nothing", "cdc_identity_nothing", nothingSetup + `ALTER TABLE cdc_identity_nothing REPLICA IDENTITY NOTHING;`,
			`public.cdc_identity_nothing has REPLICA IDENTITY NOTHING`,
		},
		{
			"partition with nothing", "cdc_identity_nothing_parts", nothingPartsSetup + `ALTER TABLE cdc_identity_nothing_parts_eu REPLICA IDENTITY NOTHING;`,
			`partition public.cdc_identity_nothing_parts_eu of public.cdc_identity_nothing_parts has REPLICA IDENTITY NOTHING`,
		},
		// The table still says USING INDEX, but no index is left to name.
		{
			"dropped index", "cdc_identity_dropped", droppedSetup + droppedIdentity + `DROP INDEX cdc_identity_dropped_code;`,
			`replica identity index of public.cdc_identity_dropped was dropped`,
		},
		{
			"dropped partition index", "cdc_identity_dropped_parts", droppedPartsSetup + droppedPartsIdentity + `DROP INDEX cdc_identity_dropped_parts_eu_code;`,
			`replica identity index of partition public.cdc_identity_dropped_parts_eu of public.cdc_identity_dropped_parts was dropped`,
		},
		// The leaf shares its root's name, so only its schema tells them apart.
		{"partition in another schema", "cdc_identity_orders", `
			CREATE SCHEMA cdc_identity_archive;
			CREATE TABLE cdc_identity_orders (region text NOT NULL, id bigint NOT NULL, code text NOT NULL, PRIMARY KEY (region, id)) PARTITION BY LIST (region);
			CREATE TABLE cdc_identity_archive.cdc_identity_orders PARTITION OF cdc_identity_orders FOR VALUES IN ('eu');
			CREATE UNIQUE INDEX cdc_identity_orders_code ON cdc_identity_archive.cdc_identity_orders (region, code);
			ALTER TABLE cdc_identity_archive.cdc_identity_orders REPLICA IDENTITY USING INDEX cdc_identity_orders_code;
		`, `replica identity index "cdc_identity_orders_code" of partition cdc_identity_archive.cdc_identity_orders of public.cdc_identity_orders leaves out primary-key column "id"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pg.Pool().Exec(ctx, tc.setup); err != nil {
				t.Fatal(err)
			}
			refused := func(t *testing.T, slot string, err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("start = %v, want %s", err, tc.want)
				}
				var published, slotted bool
				if err := pg.Pool().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_publication WHERE pubname = $1),
					EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = $1)`, slot).Scan(&published, &slotted); err != nil {
					t.Fatal(err)
				}
				if published || slotted {
					t.Errorf("a refused table left publication=%v slot=%v, want neither", published, slotted)
				}
			}
			t.Run("bounded", func(t *testing.T) {
				slot := "filament_test_" + tc.table
				src := pgsource.New()
				if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "slot_name": slot})); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = src.Teardown(context.Background()) }()
				refused(t, slot, src.ExtractChanges(ctx, &testutil.CollectSink{}, filament.ChangeExtractOpts{Resources: []string{tc.table}}))
			})
			t.Run("continuous", func(t *testing.T) {
				src := pgsource.New()
				if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "replication": "cdc"})); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = src.Teardown(context.Background()) }()
				plan, err := src.PlanReplicationStream(filament.ReplicationStreamPlanningRequest{ReplicationStreamID: tc.table, Config: filament.NewConfig(nil)})
				if err != nil {
					t.Fatal(err)
				}
				session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
					Resources:      []string{tc.table},
					Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: tc.table, Generation: 1, Token: 1},
					CheckAuthority: func(context.Context) error { return nil },
				})
				if session != nil {
					defer func() { _ = session.Close(context.Background()) }()
				}
				refused(t, plan.ConsumerName, err)
			})
		})
	}
}

// A partitioned table's own REPLICA IDENTITY NOTHING does not matter while its
// leaves log their keys, so it is not refused.
func TestPostgresCDCStreamsPartitionedTableWithIdentityNothing(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgresCDC(t)
	const table = "cdc_identity_nothing_root"
	create, _ := identityTable(table, true)
	if _, err := pg.Pool().Exec(ctx, create+`ALTER TABLE cdc_identity_nothing_root REPLICA IDENTITY NOTHING;`); err != nil {
		t.Fatal(err)
	}
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "slot_name": "filament_test_identity_nothing_root"})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	initial := &testutil.CollectSink{}
	defer initial.Release()
	if err := src.ExtractChanges(ctx, initial, filament.ChangeExtractOpts{Resources: []string{table}}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Pool().Exec(ctx, `UPDATE cdc_identity_nothing_root SET id = 3 WHERE id = 1; DELETE FROM cdc_identity_nothing_root WHERE id = 2;`); err != nil {
		t.Fatal(err)
	}
	changes := &testutil.CollectSink{}
	defer changes.Release()
	if err := src.ExtractChanges(ctx, changes, filament.ChangeExtractOpts{
		Resources:   []string{table},
		Checkpoints: map[string]filament.Checkpoint{table: testutil.StreamCheckpoint(t, initial.Records, table)},
	}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range testutil.DataRecords(changes.Records) {
		got = append(got, fmt.Sprintf("%d %s", r.Op, r.ID))
	}
	want := []string{
		fmt.Sprintf("%d eu\x1f1", filament.OpDelete), fmt.Sprintf("%d eu\x1f3", filament.OpInsert), fmt.Sprintf("%d eu\x1f2", filament.OpDelete),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("replayed changes = %q, want %q", got, want)
	}
}

// An INCLUDE column of the primary key's index is no part of the key, so an
// identity without it is complete and rows are keyed without it.
func TestPostgresCDCKeyExcludesPrimaryKeyIncludeColumns(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgresCDC(t)
	const table, slot = "cdc_identity_pk_include", "filament_test_identity_pk_include"
	if _, err := pg.Pool().Exec(ctx, `
		CREATE TABLE cdc_identity_pk_include (id bigint NOT NULL, payload text, PRIMARY KEY (id) INCLUDE (payload));
		CREATE UNIQUE INDEX cdc_identity_pk_include_id ON cdc_identity_pk_include (id);
		ALTER TABLE cdc_identity_pk_include REPLICA IDENTITY USING INDEX cdc_identity_pk_include_id;
		INSERT INTO cdc_identity_pk_include VALUES (1, 'a'), (2, 'b');
	`); err != nil {
		t.Fatal(err)
	}
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "slot_name": slot})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	schema, err := src.Schema(ctx, table)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(schema.PrimaryKey, []string{"id"}) {
		t.Errorf("schema key = %v, want id alone", schema.PrimaryKey)
	}
	initial := &testutil.CollectSink{}
	defer initial.Release()
	if err := src.ExtractChanges(ctx, initial, filament.ChangeExtractOpts{Resources: []string{table}}); err != nil {
		t.Fatalf("bootstrap = %v", err)
	}
	if rows := testutil.DataRecords(initial.Records); len(rows) != 2 {
		t.Fatalf("bootstrap rows = %#v, want 2", rows)
	}
	if _, err := pg.Pool().Exec(ctx, `DELETE FROM cdc_identity_pk_include WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	changes := &testutil.CollectSink{}
	defer changes.Release()
	if err := src.ExtractChanges(ctx, changes, filament.ChangeExtractOpts{
		Resources:   []string{table},
		Checkpoints: map[string]filament.Checkpoint{table: testutil.StreamCheckpoint(t, initial.Records, table)},
	}); err != nil {
		t.Fatalf("replay = %v", err)
	}
	// The record's ID is its key columns, which the batch schema names.
	rows := testutil.DataRecords(changes.Records)
	if len(rows) != 1 || rows[0].Op != filament.OpDelete || rows[0].ID != "1" {
		t.Fatalf("replayed changes = %#v, want the delete of 1", rows)
	}
}

// A composite key keeps its declared order and native types, whatever order
// the table's columns and the INCLUDE list are in.
func TestPostgresSchemaKeepsCompositeKeyOrder(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgresCDC(t)
	const table = "cdc_identity_composite"
	if _, err := pg.Pool().Exec(ctx, `
		CREATE TABLE cdc_identity_composite (
			note text, id bigint NOT NULL, region varchar(8) NOT NULL, seq integer NOT NULL,
			PRIMARY KEY (seq, region, id) INCLUDE (note));
	`); err != nil {
		t.Fatal(err)
	}
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN()})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	schema, err := src.Schema(ctx, table)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"seq", "region", "id"}
	if !slices.Equal(schema.PrimaryKey, want) {
		t.Errorf("schema key = %v, want %v", schema.PrimaryKey, want)
	}
	discovered, err := src.Discover(ctx, filament.DiscoverOpts{})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(discovered.Resources, func(r filament.Resource) bool { return r.Name == table })
	if i < 0 || !slices.Equal(discovered.Resources[i].PrimaryKey, want) {
		t.Errorf("discovered resource %d of %+v, want %s keyed on %v", i, discovered.Resources, table, want)
	}
	plan, err := src.PlanResume(ctx, []string{table}, nil)
	if err != nil {
		t.Fatal(err)
	}
	keyset, ok := checkpoint.ParseKeyset(plan[table])
	if !ok || !slices.Equal(keyset.Cols, want) || !slices.Equal(keyset.Types, []string{"integer", "character varying(8)", "bigint"}) {
		t.Errorf("planned key = %v %v, want %v in their native types", keyset.Cols, keyset.Types, want)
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
		// warm streams one change before the identity changes, so the
		// relation was already sent.
		warm string
	}{
		{"delete", "continuous_identity_delete", false, `DELETE FROM continuous_identity_delete WHERE id = 1`, ""},
		{"identity change", "continuous_identity_update", false, `UPDATE continuous_identity_update SET code = 'z' WHERE id = 1`, ""},
		{"key change", "continuous_identity_rekey", false, `UPDATE continuous_identity_rekey SET id = 3 WHERE id = 1`, ""},
		// The partitioned table's own identity is still its key, so only the
		// old row tells.
		{"partition delete", "continuous_identity_parts", true, `DELETE FROM continuous_identity_parts WHERE id = 1`, ""},
		// An update that changes only the key leaves the identity columns as
		// they were, so it logs no old row, and only the catalog tells.
		{"partition key change", "continuous_identity_parts_rekey", true, `UPDATE continuous_identity_parts_rekey SET id = 3 WHERE id = 1`, `UPDATE continuous_identity_parts_rekey SET code = 'c' WHERE id = 2`},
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
			if tc.warm != "" {
				if _, err := pg.Pool().Exec(ctx, tc.warm); err != nil {
					t.Fatal(err)
				}
				coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 1, MaxWait: 5 * time.Second})
				if err != nil {
					t.Fatalf("Read before the identity change = %v", err)
				}
				if got := testutil.DataRecords(out.Records); len(got) != 1 {
					t.Fatalf("read %d changes before the identity change, want 1", len(got))
				}
				if err := session.Acknowledge(ctx, coverage); err != nil {
					t.Fatal(err)
				}
			}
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

// A leaf partition that loses its replica identity while a stream runs, set to
// NOTHING or with its identity index dropped, logs its inserts still. Postgres
// rejects its updates and deletes, so the stream has nothing to refuse and
// keeps applying the inserts.
func TestPostgresContinuousKeepsInsertsWhenLeafLosesIdentity(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	for _, tc := range []struct {
		name, table, setup, change string
	}{
		{"nothing", "continuous_leaf_nothing", "", `ALTER TABLE continuous_leaf_nothing_eu REPLICA IDENTITY NOTHING;`},
		{
			"dropped index", "continuous_leaf_dropped",
			`CREATE UNIQUE INDEX continuous_leaf_dropped_eu_key ON continuous_leaf_dropped_eu (region, id, code);
				ALTER TABLE continuous_leaf_dropped_eu REPLICA IDENTITY USING INDEX continuous_leaf_dropped_eu_key;`,
			`DROP INDEX continuous_leaf_dropped_eu_key;`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			create, _ := identityTable(tc.table, true)
			if _, err := pg.Pool().Exec(ctx, create+tc.setup); err != nil {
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
			// The first change sends the relation, so the identity change
			// makes Postgres send it again.
			if _, err := pg.Pool().Exec(ctx, `UPDATE `+tc.table+` SET code = 'c' WHERE id = 2`); err != nil {
				t.Fatal(err)
			}
			coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 1, MaxWait: 5 * time.Second})
			if err != nil {
				t.Fatalf("Read before the identity change = %v", err)
			}
			if err := session.Acknowledge(ctx, coverage); err != nil {
				t.Fatal(err)
			}
			if _, err := pg.Pool().Exec(ctx, tc.change+`INSERT INTO `+tc.table+` VALUES ('eu', 3, 'd')`); err != nil {
				t.Fatal(err)
			}
			if _, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 2, MaxWait: 5 * time.Second}); err != nil {
				t.Fatalf("Read after the identity change = %v", err)
			}
			if got := testutil.DataRecords(out.Records); len(got) != 2 {
				t.Fatalf("read %d changes, want the update and the insert: %#v", len(got), got)
			}
		})
	}
}
