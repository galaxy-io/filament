//go:build integration

package mysql_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	mysqlsink "github.com/galaxy-io/filament/connectors/mysql/sink"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

func TestMySQLConnectorLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := testcontainers.SharedMySQL(t)

	t.Run("typed snapshot to sink", func(t *testing.T) {
		if _, err := db.DB.ExecContext(ctx, `
			CREATE TABLE accounts (
				id bigint unsigned PRIMARY KEY,
				code varbinary(8) NOT NULL,
				name varchar(80) NOT NULL,
				amount decimal(20,4) NOT NULL,
				active boolean NOT NULL,
				updated_at datetime(6) NOT NULL,
				metadata json NOT NULL,
				note text NULL
			);
			INSERT INTO accounts VALUES
				(1, X'00FF10', 'Ada', 1234567890123456.1250, TRUE, '2026-08-01 12:34:56.123456', JSON_OBJECT('tier', 'gold'), NULL),
				(18446744073709551614, X'414243', 'Grace', -42.5000, FALSE, '2026-08-02 01:02:03.000004', JSON_OBJECT('tier', 'silver'), 'present');
		`); err != nil {
			t.Fatal(err)
		}

		src := mysqlsource.New()
		cfg := filament.NewConfig(map[string]any{"dsn": db.DSN, "page_size": 1})
		if err := src.TestConnection(ctx, cfg); err != nil {
			t.Fatalf("source connection: %v", err)
		}
		if err := src.Configure(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()
		schema, err := src.Schema(ctx, "accounts")
		if err != nil {
			t.Fatal(err)
		}
		if len(schema.Fields) != 8 || !slices.Equal(schema.PrimaryKey, []string{"id"}) {
			t.Fatalf("accounts schema = %#v", schema)
		}
		plan, err := src.PlanResume(ctx, []string{"accounts"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		rows := &testutil.CollectSink{}
		defer rows.Release()
		if err := src.ExtractFrom(ctx, rows, filament.ExtractOpts{Resources: []string{"accounts"}, Parallelism: 2}, plan); err != nil {
			t.Fatal(err)
		}
		gotIDs := make([]string, 0, 2)
		for _, row := range testutil.DataRecords(rows.Records) {
			gotIDs = append(gotIDs, row.ID)
		}
		if want := []string{"1", "18446744073709551614"}; !slices.Equal(gotIDs, want) {
			t.Fatalf("snapshot ids = %v, want %v", gotIDs, want)
		}

		policy := filament.WritePolicyForIngestion(filament.IngestionFullReplace)
		policy.Resource, policy.Keys = "accounts", []string{"id"}
		dst := mysqlsink.New()
		run := filament.RunSpec{
			Run:           "mysql-typed-snapshot",
			Resources:     []string{"accounts"},
			Sink:          filament.Ref{Config: map[string]any{"dsn": db.DSN, "database": "sinkdb"}},
			WritePolicies: map[string]filament.WritePolicy{"accounts": policy},
		}
		if err := dst.TestConnection(ctx, filament.NewConfig(run.Sink.Config)); err != nil {
			t.Fatalf("sink connection: %v", err)
		}
		if err := dst.Open(ctx, run); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dst.Abort(ctx) }()
		if err := dst.EnsureSchema(ctx, "accounts", schema); err != nil {
			t.Fatal(err)
		}
		if err := testutil.ApplyAll(ctx, dst, rows.BatchesFor("accounts"), policy); err != nil {
			t.Fatal(err)
		}
		if err := dst.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		query := `SELECT CAST(id AS CHAR), HEX(code), name, CAST(amount AS CHAR), active,
			DATE_FORMAT(updated_at, '%Y-%m-%d %H:%i:%s.%f'), JSON_UNQUOTE(JSON_EXTRACT(metadata, '$.tier')), note IS NULL
			FROM sinkdb.accounts ORDER BY id`
		result, err := db.RootDB.QueryContext(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		var got []string
		for result.Next() {
			var id, code, name, amount, stamp, tier string
			var active, noteNull bool
			if err := result.Scan(&id, &code, &name, &amount, &active, &stamp, &tier, &noteNull); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("%s|%s|%s|%s|%t|%s|%s|%t", id, code, name, amount, active, stamp, tier, noteNull))
		}
		if err := result.Err(); err != nil {
			t.Fatal(err)
		}
		want := []string{
			"1|00FF10|Ada|1234567890123456.1250|true|2026-08-01 12:34:56.123456|gold|true",
			"18446744073709551614|414243|Grace|-42.5000|false|2026-08-02 01:02:03.000004|silver|false",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("destination rows = %#v, want %#v", got, want)
		}
	})

	t.Run("parallel keyset has no gaps or duplicates", func(t *testing.T) {
		if _, err := db.DB.ExecContext(ctx, `
			CREATE TABLE sharded_rows (id bigint PRIMARY KEY, payload varchar(512) NOT NULL);
			INSERT INTO sharded_rows
			SELECT n, REPEAT(CONCAT('payload-', n), 32)
			FROM JSON_TABLE(CONCAT('[', REPEAT('0,', 3999), '0]'), '$[*]' COLUMNS(n FOR ORDINALITY)) AS seq;
			ANALYZE TABLE sharded_rows;
		`); err != nil {
			t.Fatal(err)
		}
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "page_size": 97, "shard_pages": 1, "max_conns": 8})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()
		plan, err := src.PlanResume(ctx, []string{"sharded_rows"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ks, ok := checkpoint.ParseKeyset(plan["sharded_rows"])
		if !ok || len(ks.Shards) < 2 {
			t.Fatalf("expected multiple keyset shards, got %#v", plan["sharded_rows"])
		}
		out := &testutil.CollectSink{}
		defer out.Release()
		if err := src.ExtractFrom(ctx, out, filament.ExtractOpts{Resources: []string{"sharded_rows"}, Parallelism: 8}, plan); err != nil {
			t.Fatal(err)
		}
		seen := make(map[string]struct{}, 4000)
		for _, row := range testutil.DataRecords(out.Records) {
			if _, duplicate := seen[row.ID]; duplicate {
				t.Fatalf("duplicate key %s across shards", row.ID)
			}
			seen[row.ID] = struct{}{}
		}
		if len(seen) != 4000 {
			t.Fatalf("distinct rows = %d, want 4000", len(seen))
		}
		for _, id := range []string{"1", "2000", "4000"} {
			if _, ok := seen[id]; !ok {
				t.Fatalf("boundary id %s was not extracted", id)
			}
		}
	})

	t.Run("incremental cursor with start", func(t *testing.T) {
		if _, err := db.DB.ExecContext(ctx, `
			CREATE TABLE start_cursor_rows (id bigint unsigned PRIMARY KEY, name varchar(80) NOT NULL, changed_at datetime(6) NOT NULL);
			INSERT INTO start_cursor_rows (id, name, changed_at)
			SELECT n, CONCAT('row-', n), TIMESTAMP('2026-08-01 00:00:00') + INTERVAL n SECOND
			FROM JSON_TABLE('[0,0,0,0,0,0,0,0,0,0]', '$[*]' COLUMNS(n FOR ORDINALITY)) AS seq;
		`); err != nil {
			t.Fatal(err)
		}
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "page_size": 2})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()

		const table = "start_cursor_rows"
		cursors := map[string]filament.ResourceCursorConfig{
			table: {Field: "changed_at", Start: "2026-08-01 00:00:05"},
		}
		run := func(prev filament.Checkpoint) (filament.Checkpoint, []string) {
			t.Helper()
			plan, err := src.PlanIncremental(ctx, []string{table}, map[string]filament.Checkpoint{table: prev}, cursors)
			if err != nil {
				t.Fatal(err)
			}
			sink := &testutil.CollectSink{}
			defer sink.Release()
			if err := src.ExtractFrom(ctx, sink, filament.ExtractOpts{Resources: []string{table}}, plan); err != nil {
				t.Fatal(err)
			}
			next := plan[table]
			var ids []string
			for seq, record := range testutil.DataRecords(sink.Records) {
				ids = append(ids, record.ID)
				next = checkpoint.MergeShardDelta(next, checkpoint.NewShardDelta(table, 0, record.Key, uint64(seq)))
			}
			return next, ids
		}

		cp, ids := run(nil)
		if want := []string{"6", "7", "8", "9", "10"}; !slices.Equal(ids, want) {
			t.Fatalf("first run ids = %v, want %v", ids, want)
		}
		if _, err := db.DB.ExecContext(ctx, `
			UPDATE start_cursor_rows SET changed_at = '2026-08-02 00:00:00' WHERE id = 2;
			INSERT INTO start_cursor_rows (id, name, changed_at) VALUES (11, 'new', '2026-08-02 00:00:01');
		`); err != nil {
			t.Fatal(err)
		}
		cp, ids = run(cp)
		if want := []string{"2", "11"}; !slices.Equal(ids, want) {
			t.Fatalf("second run ids = %v, want %v", ids, want)
		}

		cursors[table] = filament.ResourceCursorConfig{Field: "changed_at", Start: "2026-08-01 00:00:09"}
		if _, ids = run(cp); !slices.Equal(ids, []string{"10", "2", "11"}) {
			t.Fatalf("restarted ids = %v, want [10 2 11]", ids)
		}

		// An integer cursor with a start value.
		cursors[table] = filament.ResourceCursorConfig{Field: "id", Start: "9"}
		if _, ids = run(nil); !slices.Equal(ids, []string{"10", "11"}) {
			t.Fatalf("integer cursor ids = %v, want [10 11]", ids)
		}

		cursors[table] = filament.ResourceCursorConfig{Field: "changed_at", Start: "not a time"}
		if _, err := src.PlanIncremental(ctx, []string{table}, nil, cursors); err == nil {
			t.Fatal("a start value that is not a datetime should be rejected")
		}
	})

	t.Run("incremental backfill and delta", func(t *testing.T) {
		if _, err := db.DB.ExecContext(ctx, `
			CREATE TABLE incremental_rows (id bigint PRIMARY KEY, name varchar(80) NOT NULL, updated_at datetime(6) NOT NULL);
			INSERT INTO incremental_rows
			SELECT n, CONCAT('row-', n), TIMESTAMP('2026-08-01 00:00:00') + INTERVAL n SECOND
			FROM JSON_TABLE(CONCAT('[', REPEAT('0,', 999), '0]'), '$[*]' COLUMNS(n FOR ORDINALITY)) AS seq;
		`); err != nil {
			t.Fatal(err)
		}
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "page_size": 101, "shard_pages": 1})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()
		cursors := map[string]filament.ResourceCursorConfig{"incremental_rows": {Field: "updated_at"}}
		plan, err := src.PlanIncremental(ctx, []string{"incremental_rows"}, nil, cursors)
		if err != nil {
			t.Fatal(err)
		}
		initial := &testutil.CollectSink{}
		defer initial.Release()
		if err := src.ExtractFrom(ctx, initial, filament.ExtractOpts{Resources: []string{"incremental_rows"}, Parallelism: 4}, plan); err != nil {
			t.Fatal(err)
		}
		if got := len(testutil.DataRecords(initial.Records)); got != 1000 {
			t.Fatalf("incremental backfill rows = %d, want 1000", got)
		}
		promoted, ok := checkpoint.PromoteIncrementalBackfill(plan["incremental_rows"])
		if !ok {
			t.Fatal("incremental backfill checkpoint did not promote")
		}
		if _, err := db.DB.ExecContext(ctx, `
			UPDATE incremental_rows SET name='changed', updated_at='2026-08-03 00:00:00.000001' WHERE id=1;
			INSERT INTO incremental_rows VALUES (1001, 'new', '2026-08-03 00:00:00.000002');
		`); err != nil {
			t.Fatal(err)
		}
		next, err := src.PlanIncremental(ctx, []string{"incremental_rows"}, map[string]filament.Checkpoint{"incremental_rows": promoted}, cursors)
		if err != nil {
			t.Fatal(err)
		}
		delta := &testutil.CollectSink{}
		defer delta.Release()
		if err := src.ExtractFrom(ctx, delta, filament.ExtractOpts{Resources: []string{"incremental_rows"}, Parallelism: 2}, next); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, row := range testutil.DataRecords(delta.Records) {
			ids = append(ids, row.ID)
		}
		if want := []string{"1", "1001"}; !slices.Equal(ids, want) {
			t.Fatalf("incremental ids = %v, want %v", ids, want)
		}
	})

	t.Run("GTID CDC preserves operation order", func(t *testing.T) {
		if _, err := db.DB.ExecContext(ctx, `CREATE TABLE cdc_rows (id bigint PRIMARY KEY, name varchar(80) NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62348})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()
		initial := &testutil.CollectSink{}
		defer initial.Release()
		if err := src.ExtractChanges(ctx, initial, filament.ChangeExtractOpts{Resources: []string{"cdc_rows"}}); err != nil {
			t.Fatal(err)
		}
		first := testutil.StreamCheckpoint(t, initial.Records, "cdc_rows")
		lsn, _, ok := checkpoint.ParseStream(first)
		if !ok || !strings.HasPrefix(lsn, "gtid:") {
			t.Fatalf("initial cursor = %q, want GTID checkpoint", lsn)
		}
		for _, statement := range []string{
			"INSERT INTO cdc_rows VALUES (2, 'Ada')",
			"UPDATE cdc_rows SET name='Grace' WHERE id=2",
			"UPDATE cdc_rows SET id=3 WHERE id=2",
			"DELETE FROM cdc_rows WHERE id=3",
		} {
			if _, err := db.DB.ExecContext(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
		changes := &testutil.CollectSink{}
		defer changes.Release()
		if err := src.ExtractChanges(ctx, changes, filament.ChangeExtractOpts{
			Resources: []string{"cdc_rows"}, Checkpoints: map[string]filament.Checkpoint{"cdc_rows": first},
		}); err != nil {
			t.Fatal(err)
		}
		data := testutil.DataRecords(changes.Records)
		var got []string
		for _, row := range data {
			got = append(got, fmt.Sprintf("%s:%s", filament.OperationName(row.Op), row.ID))
			if !strings.HasPrefix(row.LSN, "gtid:") {
				t.Fatalf("row cursor %q is not GTID", row.LSN)
			}
		}
		want := []string{"insert:2", "update:2", "delete:2", "insert:3", "delete:3"}
		if !slices.Equal(got, want) {
			t.Fatalf("CDC records = %v, want %v", got, want)
		}
		next := testutil.StreamCheckpoint(t, changes.Records, "cdc_rows")
		nextLSN, _, ok := checkpoint.ParseStream(next)
		if !ok || nextLSN == lsn {
			t.Fatalf("CDC checkpoint did not advance: before=%q after=%q", lsn, nextLSN)
		}
	})

	t.Run("CDC bootstraps tables without a checkpoint", func(t *testing.T) {
		if _, err := db.DB.ExecContext(ctx, `
			CREATE TABLE cdc_seeded (id bigint PRIMARY KEY, name varchar(80) NOT NULL);
			INSERT INTO cdc_seeded VALUES (1, 'one'), (2, 'two'), (3, 'three');
		`); err != nil {
			t.Fatal(err)
		}
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62349, "page_size": 2})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()

		ops := func(records []testutil.Record, resource string) []string {
			var out []string
			for _, row := range testutil.DataRecords(records) {
				if row.Resource == resource {
					out = append(out, fmt.Sprintf("%s:%s", filament.OperationName(row.Op), row.ID))
				}
			}
			return out
		}

		// First run: the pre-existing rows arrive as the baseline.
		first := &testutil.CollectSink{}
		defer first.Release()
		if err := src.ExtractChanges(ctx, first, filament.ChangeExtractOpts{Resources: []string{"cdc_seeded"}}); err != nil {
			t.Fatal(err)
		}
		if got, want := ops(first.Records, "cdc_seeded"), []string{"insert:1", "insert:2", "insert:3"}; !slices.Equal(got, want) {
			t.Fatalf("bootstrap records = %v, want %v", got, want)
		}
		for _, row := range testutil.DataRecords(first.Records) {
			if row.Key != nil {
				t.Fatalf("bootstrap row %s carries a keyset cursor %v", row.ID, row.Key)
			}
		}
		seededCP := testutil.StreamCheckpoint(t, first.Records, "cdc_seeded")

		// Second run: only changes after the baseline, no replay.
		if _, err := db.DB.ExecContext(ctx, `
			INSERT INTO cdc_seeded VALUES (4, 'four');
			UPDATE cdc_seeded SET name='uno' WHERE id=1;
		`); err != nil {
			t.Fatal(err)
		}
		second := &testutil.CollectSink{}
		defer second.Release()
		if err := src.ExtractChanges(ctx, second, filament.ChangeExtractOpts{
			Resources: []string{"cdc_seeded"}, Checkpoints: map[string]filament.Checkpoint{"cdc_seeded": seededCP},
		}); err != nil {
			t.Fatal(err)
		}
		if got, want := ops(second.Records, "cdc_seeded"), []string{"insert:4", "update:1"}; !slices.Equal(got, want) {
			t.Fatalf("post-bootstrap records = %v, want %v", got, want)
		}
		seededCP = testutil.StreamCheckpoint(t, second.Records, "cdc_seeded")

		// Third run: a table added later is bootstrapped while the stream resumes
		// from the older checkpoint. The late table's inserts sit between that
		// checkpoint and its own floor, so the stream must skip them.
		if _, err := db.DB.ExecContext(ctx, `
			CREATE TABLE cdc_late (id bigint PRIMARY KEY, name varchar(80) NOT NULL);
			INSERT INTO cdc_late VALUES (10, 'ten'), (11, 'eleven');
			INSERT INTO cdc_seeded VALUES (5, 'five');
		`); err != nil {
			t.Fatal(err)
		}
		third := &testutil.CollectSink{}
		defer third.Release()
		if err := src.ExtractChanges(ctx, third, filament.ChangeExtractOpts{
			Resources: []string{"cdc_seeded", "cdc_late"}, Checkpoints: map[string]filament.Checkpoint{"cdc_seeded": seededCP},
		}); err != nil {
			t.Fatal(err)
		}
		if got, want := ops(third.Records, "cdc_late"), []string{"insert:10", "insert:11"}; !slices.Equal(got, want) {
			t.Fatalf("late bootstrap records = %v, want %v", got, want)
		}
		if got, want := ops(third.Records, "cdc_seeded"), []string{"insert:5"}; !slices.Equal(got, want) {
			t.Fatalf("resumed records = %v, want %v", got, want)
		}
		lateCP := testutil.StreamCheckpoint(t, third.Records, "cdc_late")
		if lateCursor, _, ok := checkpoint.ParseStream(lateCP); !ok || !strings.HasPrefix(lateCursor, "gtid:") {
			t.Fatalf("late table cursor = %q, want GTID checkpoint", lateCursor)
		}
		seededCP = testutil.StreamCheckpoint(t, third.Records, "cdc_seeded")

		// Fourth run: truncated by a row limit before the stream reaches a third
		// table's snapshot floor. That table's mark must stay at its floor, or
		// the next run would replay changes its snapshot already included.
		if _, err := db.DB.ExecContext(ctx, `
			INSERT INTO cdc_seeded VALUES (6, 'six');
			INSERT INTO cdc_seeded VALUES (7, 'seven');
			CREATE TABLE cdc_third (id bigint PRIMARY KEY, name varchar(80) NOT NULL);
			INSERT INTO cdc_third VALUES (20, 'twenty'), (21, 'twenty-one');
		`); err != nil {
			t.Fatal(err)
		}
		all := []string{"cdc_seeded", "cdc_late", "cdc_third"}
		fourth := &testutil.CollectSink{}
		defer fourth.Release()
		if err := src.ExtractChanges(ctx, fourth, filament.ChangeExtractOpts{
			Resources: all, Limit: 1,
			Checkpoints: map[string]filament.Checkpoint{"cdc_seeded": seededCP, "cdc_late": lateCP},
		}); err != nil {
			t.Fatal(err)
		}
		if got, want := ops(fourth.Records, "cdc_third"), []string{"insert:20", "insert:21"}; !slices.Equal(got, want) {
			t.Fatalf("third bootstrap records = %v, want %v", got, want)
		}
		if got, want := ops(fourth.Records, "cdc_seeded"), []string{"insert:6"}; !slices.Equal(got, want) {
			t.Fatalf("truncated records = %v, want %v", got, want)
		}
		checkpoints := make(map[string]filament.Checkpoint, len(all))
		for _, resource := range all {
			checkpoints[resource] = testutil.StreamCheckpoint(t, fourth.Records, resource)
		}

		// Fifth run: the truncated transaction replays (GTID cursors advance per
		// committed transaction) and the remaining insert arrives; the third
		// table sees neither a second bootstrap nor its pre-floor inserts.
		fifth := &testutil.CollectSink{}
		defer fifth.Release()
		if err := src.ExtractChanges(ctx, fifth, filament.ChangeExtractOpts{Resources: all, Checkpoints: checkpoints}); err != nil {
			t.Fatal(err)
		}
		if got, want := ops(fifth.Records, "cdc_seeded"), []string{"insert:6", "insert:7"}; !slices.Equal(got, want) {
			t.Fatalf("post-truncation records = %v, want %v", got, want)
		}
		if got := ops(fifth.Records, "cdc_third"); len(got) != 0 {
			t.Fatalf("third table replayed %v after truncation, want nothing", got)
		}
		if got := ops(fifth.Records, "cdc_late"); len(got) != 0 {
			t.Fatalf("late table emitted %v, want nothing", got)
		}
	})

	t.Run("CDC bootstrap rejects non-InnoDB tables", func(t *testing.T) {
		if _, err := db.DB.ExecContext(ctx, `CREATE TABLE cdc_myisam (id bigint PRIMARY KEY, name varchar(80) NOT NULL) ENGINE=MyISAM`); err != nil {
			t.Fatal(err)
		}
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62350})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()
		out := &testutil.CollectSink{}
		defer out.Release()
		err := src.ExtractChanges(ctx, out, filament.ChangeExtractOpts{Resources: []string{"cdc_myisam"}})
		if err == nil || !strings.Contains(err.Error(), "MyISAM") || !strings.Contains(err.Error(), "InnoDB") {
			t.Fatalf("bootstrap of a MyISAM table returned %v, want an InnoDB requirement error", err)
		}
	})

	t.Run("CDC snapshot_mode none streams from the current position", func(t *testing.T) {
		if _, err := db.DB.ExecContext(ctx, `
			CREATE TABLE cdc_nosnap (id bigint PRIMARY KEY, name varchar(80) NOT NULL);
			INSERT INTO cdc_nosnap VALUES (1, 'one'), (2, 'two');
		`); err != nil {
			t.Fatal(err)
		}
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62352, "snapshot_mode": "none"})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()

		// First run: no baseline, only a stream mark at the current position.
		first := &testutil.CollectSink{}
		defer first.Release()
		if err := src.ExtractChanges(ctx, first, filament.ChangeExtractOpts{Resources: []string{"cdc_nosnap"}}); err != nil {
			t.Fatal(err)
		}
		if got := testutil.DataRecords(first.Records); len(got) != 0 {
			t.Fatalf("snapshot_mode none emitted %d baseline rows, want 0", len(got))
		}
		cp := testutil.StreamCheckpoint(t, first.Records, "cdc_nosnap")

		// Second run: only changes after that position, still no baseline.
		if _, err := db.DB.ExecContext(ctx, `
			INSERT INTO cdc_nosnap VALUES (3, 'three');
			UPDATE cdc_nosnap SET name='uno' WHERE id=1;
		`); err != nil {
			t.Fatal(err)
		}
		second := &testutil.CollectSink{}
		defer second.Release()
		if err := src.ExtractChanges(ctx, second, filament.ChangeExtractOpts{
			Resources: []string{"cdc_nosnap"}, Checkpoints: map[string]filament.Checkpoint{"cdc_nosnap": cp},
		}); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, row := range testutil.DataRecords(second.Records) {
			got = append(got, fmt.Sprintf("%s:%s", filament.OperationName(row.Op), row.ID))
		}
		if want := []string{"insert:3", "update:1"}; !slices.Equal(got, want) {
			t.Fatalf("post-start records = %v, want %v", got, want)
		}
	})

	t.Run("CDC bootstrap delivers a write during the snapshot exactly once", func(t *testing.T) {
		if _, err := db.DB.ExecContext(ctx, `
			CREATE TABLE cdc_handoff (id bigint PRIMARY KEY, name varchar(80) NOT NULL);
			INSERT INTO cdc_handoff VALUES (1, 'before'), (2, 'before');
		`); err != nil {
			t.Fatal(err)
		}
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62351, "max_conns": 1})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()

		// Block the source at its first snapshot row. The snapshot is open and the
		// table locks are released by then, so a commit here is visible to
		// neither the baseline nor the floor and must arrive from the stream.
		sink := newSnapshotBarrierSink()
		defer sink.Release()
		errCh := make(chan error, 1)
		go func() {
			errCh <- src.ExtractChanges(ctx, sink, filament.ChangeExtractOpts{Resources: []string{"cdc_handoff"}})
		}()
		select {
		case <-sink.reached:
		case err := <-errCh:
			t.Fatalf("bootstrap ended before the snapshot barrier: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if _, err := db.DB.ExecContext(ctx, `
			UPDATE cdc_handoff SET name = 'during' WHERE id = 1;
			INSERT INTO cdc_handoff VALUES (3, 'during');
		`); err != nil {
			close(sink.release)
			t.Fatal(err)
		}
		close(sink.release)
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}

		var got []string
		for _, row := range testutil.DataRecords(sink.Records) {
			from := "stream"
			if row.LSN == "" {
				from = "snapshot"
			}
			got = append(got, fmt.Sprintf("%s:%s:%s", from, filament.OperationName(row.Op), row.ID))
		}
		want := []string{"snapshot:insert:1", "snapshot:insert:2", "stream:update:1", "stream:insert:3"}
		if !slices.Equal(got, want) {
			t.Fatalf("records = %v, want %v", got, want)
		}
	})

	t.Run("CDC decodes text stored in a non-UTF-8 character set", func(t *testing.T) {
		cases := []struct {
			table, charset, value string
		}{
			{"cdc_latin1", "latin1", "café “quoted” €5"},
			{"cdc_gbk", "gbk", "你好 café"},
		}
		for i, tc := range cases {
			t.Run(tc.charset, func(t *testing.T) {
				if _, err := db.DB.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (id int PRIMARY KEY, name varchar(40), note text) CHARSET=%s`, tc.table, tc.charset)); err != nil {
					t.Fatal(err)
				}
				if _, err := db.DB.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s VALUES (1, 'plain', NULL), (2, ?, ?)`, tc.table), tc.value, tc.value); err != nil {
					t.Fatal(err)
				}
				src := mysqlsource.New()
				if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62360 + i})); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = src.Teardown(ctx) }()

				// values returns the name and note columns of the row with the id.
				values := func(sink *testutil.CollectSink, id string) (string, string) {
					t.Helper()
					for _, batch := range sink.BatchesFor(tc.table) {
						rows := batch.Rows()
						for r := range int(rows.NumRows()) {
							if rows.Column(0).ValueStr(r) == id {
								return rows.Column(1).ValueStr(r), rows.Column(2).ValueStr(r)
							}
						}
					}
					t.Fatalf("no %s row %s", tc.table, id)
					return "", ""
				}

				snapshot := &testutil.CollectSink{}
				defer snapshot.Release()
				if err := src.ExtractChanges(ctx, snapshot, filament.ChangeExtractOpts{Resources: []string{tc.table}}); err != nil {
					t.Fatal(err)
				}
				name, note := values(snapshot, "2")
				if name != tc.value || note != tc.value {
					t.Fatalf("snapshot = %q, %q, want %q", name, note, tc.value)
				}

				if _, err := db.DB.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s VALUES (3, ?, ?)`, tc.table), tc.value, tc.value); err != nil {
					t.Fatal(err)
				}
				if _, err := db.DB.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET name = ? WHERE id = 1`, tc.table), tc.value); err != nil {
					t.Fatal(err)
				}
				changes := &testutil.CollectSink{}
				defer changes.Release()
				if err := src.ExtractChanges(ctx, changes, filament.ChangeExtractOpts{
					Resources: []string{tc.table}, Checkpoints: map[string]filament.Checkpoint{tc.table: testutil.StreamCheckpoint(t, snapshot.Records, tc.table)},
				}); err != nil {
					t.Fatalf("CDC failed on %s text: %v", tc.charset, err)
				}
				// The stream emits the same UTF-8 the snapshot did.
				if name, note := values(changes, "3"); name != tc.value || note != tc.value {
					t.Errorf("inserted row = %q, %q, want %q", name, note, tc.value)
				}
				if name, _ := values(changes, "1"); name != tc.value {
					t.Errorf("updated row name = %q, want %q", name, tc.value)
				}
			})
		}
	})
	// Each probe holds bytes the server converts differently from a naive
	// decoder: undefined bytes it maps to C1 controls, and characters where its
	// tables depart from the Unicode ones. The stream must emit what the
	// snapshot's SELECT converts them to.
	t.Run("CDC decodes every supported character set like the snapshot", func(t *testing.T) {
		probes := []struct{ charset, hex string }{
			{"latin1", "636166e9818d8f909d809394"},
			{"latin2", "b1e680"},
			{"latin5", "fdf0"},
			{"latin7", "e09f"},
			{"greek", "e1a1a290"},
			{"hebrew", "f9af"},
			{"cp850", "82"},
			{"cp852", "d8"},
			{"cp866", "affcfd"},
			{"cp1250", "e8"},
			{"cp1251", "cff0e8e2e5f2"},
			{"cp1256", "c7"},
			{"cp1257", "e0"},
			{"koi8r", "f0d2c9d7c5d4"},
			{"koi8u", "95aebea4"},
			{"macroman", "8e"},
			{"tis620", "a1df85"},
			{"gbk", "c4e3bac3a1a4a1aa"},
			{"gb2312", "c4e3bac3a1a4a1aa"},
			{"euckr", "c7d1b1db"},
			{"utf16", "006300e9"},
			{"utf16le", "6300e900"},
			{"ucs2", "4f60597d"},
			{"utf32", "00000063000000e9"},
		}
		for i, p := range probes {
			t.Run(p.charset, func(t *testing.T) {
				table := "cdc_cs_" + p.charset
				if _, err := db.DB.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (id int PRIMARY KEY, v varchar(40)) CHARSET=%s`, table, p.charset)); err != nil {
					t.Fatal(err)
				}
				insert := func(id int) {
					t.Helper()
					if _, err := db.DB.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s VALUES (?, CAST(UNHEX(?) AS CHAR CHARACTER SET %s))`, table, p.charset), id, p.hex); err != nil {
						t.Fatal(err)
					}
				}
				insert(1)
				src := mysqlsource.New()
				if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62400 + i})); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = src.Teardown(ctx) }()
				snapshot := &testutil.CollectSink{}
				defer snapshot.Release()
				if err := src.ExtractChanges(ctx, snapshot, filament.ChangeExtractOpts{Resources: []string{table}}); err != nil {
					t.Fatal(err)
				}
				insert(2)
				changes := &testutil.CollectSink{}
				defer changes.Release()
				if err := src.ExtractChanges(ctx, changes, filament.ChangeExtractOpts{
					Resources: []string{table}, Checkpoints: map[string]filament.Checkpoint{table: testutil.StreamCheckpoint(t, snapshot.Records, table)},
				}); err != nil {
					t.Fatalf("CDC failed on a %s value: %v", p.charset, err)
				}
				value := func(sink *testutil.CollectSink, id string) string {
					t.Helper()
					for _, batch := range sink.BatchesFor(table) {
						rows := batch.Rows()
						for r := range int(rows.NumRows()) {
							if rows.Column(0).ValueStr(r) == id {
								return rows.Column(1).ValueStr(r)
							}
						}
					}
					t.Fatalf("no %s row %s", table, id)
					return ""
				}
				want, got := value(snapshot, "1"), value(changes, "2")
				if want == "" || !utf8.ValidString(want) {
					t.Fatalf("snapshot value %q is empty or not UTF-8", want)
				}
				if got != want {
					t.Errorf("CDC value = %q (%U), snapshot value = %q (%U)", got, []rune(got), want, []rune(want))
				}
			})
		}
	})

	t.Run("CDC streams ASCII and fails other text in a character set it cannot decode", func(t *testing.T) {
		if _, err := db.DB.ExecContext(ctx, `CREATE TABLE cdc_cp932 (id int PRIMARY KEY, name varchar(20)) CHARSET=cp932`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB.ExecContext(ctx, `INSERT INTO cdc_cp932 VALUES (1, 'abc')`); err != nil {
			t.Fatal(err)
		}
		src := mysqlsource.New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62450})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()
		// The snapshot reads any character set.
		snapshot := &testutil.CollectSink{}
		defer snapshot.Release()
		if err := src.ExtractChanges(ctx, snapshot, filament.ChangeExtractOpts{Resources: []string{"cdc_cp932"}}); err != nil {
			t.Fatal(err)
		}
		cp := testutil.StreamCheckpoint(t, snapshot.Records, "cdc_cp932")

		if _, err := db.DB.ExecContext(ctx, `INSERT INTO cdc_cp932 VALUES (2, 'abc')`); err != nil {
			t.Fatal(err)
		}
		ascii := &testutil.CollectSink{}
		defer ascii.Release()
		if err := src.ExtractChanges(ctx, ascii, filament.ChangeExtractOpts{
			Resources: []string{"cdc_cp932"}, Checkpoints: map[string]filament.Checkpoint{"cdc_cp932": cp},
		}); err != nil {
			t.Fatalf("CDC failed on an ASCII value: %v", err)
		}
		if got := testutil.DataRecords(ascii.Records); len(got) != 1 || got[0].ID != "2" {
			t.Fatalf("ASCII records = %v, want the row with id 2", got)
		}
		cp = testutil.StreamCheckpoint(t, ascii.Records, "cdc_cp932")

		if _, err := db.DB.ExecContext(ctx, `INSERT INTO cdc_cp932 VALUES (3, CAST(UNHEX('93fa967b') AS CHAR CHARACTER SET cp932))`); err != nil {
			t.Fatal(err)
		}
		failed := &testutil.CollectSink{}
		defer failed.Release()
		err := src.ExtractChanges(ctx, failed, filament.ChangeExtractOpts{
			Resources: []string{"cdc_cp932"}, Checkpoints: map[string]filament.Checkpoint{"cdc_cp932": cp},
		})
		if err == nil {
			t.Fatal("CDC streamed a cp932 value it cannot decode")
		}
		for _, want := range []string{`column "name"`, `"cp932"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q lacks %s", err, want)
			}
		}
	})
}

// snapshotBarrierSink blocks the source at its first snapshot row (a row with no
// stream cursor) until released, so a test can commit changes while the
// bootstrap snapshot is still open.
type snapshotBarrierSink struct {
	testutil.CollectSink
	once    sync.Once
	reached chan struct{}
	release chan struct{}
}

func newSnapshotBarrierSink() *snapshotBarrierSink {
	s := &snapshotBarrierSink{reached: make(chan struct{}), release: make(chan struct{})}
	s.SetWriterWrapper(func(w filament.RowWriter) filament.RowWriter {
		return &barrierWriter{RowWriter: w, sink: s}
	})
	return s
}

type barrierWriter struct {
	filament.RowWriter
	sink *snapshotBarrierSink
}

func (w *barrierWriter) EndRow(meta filament.RowMeta) error {
	if meta.LSN == "" {
		w.sink.once.Do(func() {
			close(w.sink.reached)
			<-w.sink.release
		})
	}
	return w.RowWriter.EndRow(meta)
}
