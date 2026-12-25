//go:build integration

package snapshot_test

import (
	"context"
	"slices"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// Checkpoints planned by earlier versions count the INCLUDE columns of the
// primary key's index as key columns. Reading on from one must neither read
// delivered rows again nor key rows by those columns.

func extractIDs(t *testing.T, src *pgsource.Source, table string, plan map[string]filament.Checkpoint) []string {
	t.Helper()
	out := &testutil.CollectSink{}
	defer out.Release()
	if err := src.ExtractFrom(context.Background(), out, filament.ExtractOpts{Resources: []string{table}}, plan); err != nil {
		t.Fatal(err)
	}
	// A record's ID joins the columns its batch schema names as the key.
	var ids []string
	for _, record := range testutil.DataRecords(out.Records) {
		ids = append(ids, record.ID)
	}
	slices.Sort(ids)
	return ids
}

func TestPostgresIncrementalKeepsCheckpointWithIncludeColumns(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)
	const table = "legacy_key_incremental"
	// The cursor is an INCLUDE column too, as in a covering index.
	if _, err := pg.Pool().Exec(ctx, `
		CREATE TABLE legacy_key_incremental (id bigint NOT NULL, payload text, region text NOT NULL, version bigint NOT NULL,
			PRIMARY KEY (id) INCLUDE (payload, version));
		INSERT INTO legacy_key_incremental VALUES (1, 'p1', 'eu', 1), (2, 'p2', 'eu', 2), (3, 'p3', 'eu', 3);
	`); err != nil {
		t.Fatal(err)
	}
	src := pgsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN()})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(ctx) }()

	cols, types := []string{"version", "id", "payload", "version"}, []string{"bigint", "bigint", "text", "bigint"}
	at := []string{"2", "2", "p2", "2"}
	watermark := checkpoint.KeysetCheckpoint{Mode: checkpoint.ModeIncremental, Cols: cols, Types: types, Shards: []checkpoint.KeysetShard{{Key: at}}}
	started := watermark
	started.Meta = map[string]string{"cursor_start": "0"}
	backfill := checkpoint.AsIncrementalBackfill(checkpoint.KeysetCheckpoint{
		Cols: cols[1:], Types: types[1:],
		Shards: []checkpoint.KeysetShard{{Hi: []string{"3"}, Key: []string{"1", "p1", "1"}}, {Lo: []string{"3"}}},
	}, cols, types, at, 0)
	// region is no INCLUDE column, so this table's key itself has changed.
	rekeyed := watermark
	rekeyed.Cols, rekeyed.Types = []string{"version", "id", "region"}, []string{"bigint", "bigint", "text"}
	rekeyed.Shards = []checkpoint.KeysetShard{{Key: []string{"2", "2", "eu"}}}

	for _, tc := range []struct {
		name, start, mode string
		prev              checkpoint.KeysetCheckpoint
		want              []string
	}{
		{"watermark", "", checkpoint.ModeIncremental, watermark, []string{"3"}},
		{"configured start", "0", checkpoint.ModeIncremental, started, []string{"3"}},
		{"backfill in progress", "", checkpoint.ModeIncrementalBackfill, backfill, []string{"2", "3"}},
		{"changed key", "", checkpoint.ModeIncrementalBackfill, rekeyed, []string{"1", "2", "3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := src.PlanIncremental(ctx, []string{table}, map[string]filament.Checkpoint{table: tc.prev.ToCheckpoint(table)},
				map[string]filament.ResourceCursorConfig{table: {Field: "version", Start: tc.start}})
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := checkpoint.ParseKeyset(plan[table]); got.Mode != tc.mode {
				t.Errorf("planned %s, want %s", got.Mode, tc.mode)
			}
			if ids := extractIDs(t, src, table, plan); !slices.Equal(ids, tc.want) {
				t.Errorf("read %q, want %q", ids, tc.want)
			}
			// What the next run continues from, once this one has finished.
			next := plan[table]
			if promoted, ok := checkpoint.PromoteIncrementalBackfill(next); ok {
				next = promoted
			}
			if ks, _ := checkpoint.ParseKeyset(next); !slices.Equal(ks.Cols, []string{"version", "id"}) || !slices.Equal(ks.Types, []string{"bigint", "bigint"}) {
				t.Errorf("watermark columns = %v %v, want version and id", ks.Cols, ks.Types)
			}
		})
	}
}

func TestPostgresResumeDropsIncludeColumnsFromKey(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)
	for _, tc := range []struct {
		strategy string
		// shards is the saved progress. A ctid plan's own shard is marked done.
		shards []checkpoint.KeysetShard
		want   []string
	}{
		// The second cursor is one a resumed run wrote into the old layout,
		// which the tracker may still hold.
		{"keyset", []checkpoint.KeysetShard{{Hi: []string{"3"}, Key: []string{"1", "p1"}}, {Lo: []string{"3"}, Key: []string{"3"}}}, []string{"2", "4", "5"}},
		{"bitmap", []checkpoint.KeysetShard{{Hi: []string{"3"}, Done: true}, {Lo: []string{"3"}}}, []string{"3", "4", "5"}},
		// Only what changed since the plan is read again.
		{"ctid", nil, []string{"5"}},
	} {
		t.Run(tc.strategy, func(t *testing.T) {
			table := "legacy_key_" + tc.strategy
			if _, err := pg.Pool().Exec(ctx, `CREATE TABLE `+table+` (id bigint NOT NULL, payload text, PRIMARY KEY (id) INCLUDE (payload));
				INSERT INTO `+table+` SELECT g, 'p' || g FROM generate_series(1, 4) g;`); err != nil {
				t.Fatal(err)
			}
			src := pgsource.New()
			if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "scan_strategy": tc.strategy})); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = src.Teardown(ctx) }()
			fresh, err := src.PlanResume(ctx, []string{table}, nil)
			if err != nil {
				t.Fatal(err)
			}
			saved, ok := checkpoint.ParseKeyset(fresh[table])
			if !ok || saved.Mode != tc.strategy {
				t.Fatalf("fresh plan = %+v, want a %s plan", saved, tc.strategy)
			}
			saved.Cols, saved.Types = []string{"id", "payload"}, []string{"bigint", "text"}
			if tc.shards != nil {
				saved.Shards = tc.shards
			} else {
				saved.Shards[0].Done = true
			}
			if _, err := pg.Pool().Exec(ctx, `INSERT INTO `+table+` VALUES (5, 'p5')`); err != nil {
				t.Fatal(err)
			}
			plan, err := src.PlanResume(ctx, []string{table}, map[string]filament.Checkpoint{table: saved.ToCheckpoint(table)})
			if err != nil {
				t.Fatal(err)
			}
			if ks, _ := checkpoint.ParseKeyset(plan[table]); !slices.Equal(ks.Cols, []string{"id"}) || !slices.Equal(ks.Types, []string{"bigint"}) {
				t.Errorf("resumed key = %v %v, want id", ks.Cols, ks.Types)
			}
			if ids := extractIDs(t, src, table, plan); !slices.Equal(ids, tc.want) {
				t.Errorf("read %q, want %q", ids, tc.want)
			}
		})
	}
}
