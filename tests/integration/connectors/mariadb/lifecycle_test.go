//go:build integration

package mariadb_test

import (
	"context"
	"database/sql"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	mysqlsink "github.com/galaxy-io/filament/connectors/mysql/sink"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// forEachVersion runs test against every supported MariaDB release.
func forEachVersion(t *testing.T, test func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB)) {
	for _, version := range testcontainers.MariaDBVersions {
		t.Run(version.Name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			test(ctx, t, testcontainers.SharedMariaDB(t, version))
		})
	}
}

func exec(ctx context.Context, t *testing.T, db *sql.DB, script string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, script); err != nil {
		t.Fatal(err)
	}
}

// lines renders a query's rows, one "a|b|c" line each, bytes that are not text
// as hex.
func lines(ctx context.Context, t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	names, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		raw := make([]sql.RawBytes, len(names))
		dest := make([]any, len(names))
		for i := range raw {
			dest[i] = &raw[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		cells := make([]string, len(names))
		for i, cell := range raw {
			switch {
			case cell == nil:
				cells[i] = "<null>"
			case strings.IndexFunc(string(cell), func(r rune) bool { return r < ' ' || r > '~' }) >= 0:
				cells[i] = "0x" + hex.EncodeToString(cell)
			default:
				cells[i] = string(cell)
			}
		}
		out = append(out, strings.Join(cells, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// checks returns a table's check constraints, the only trace MariaDB keeps of
// a column declared JSON.
func checks(ctx context.Context, t *testing.T, db *sql.DB, database, table string) []string {
	t.Helper()
	return lines(ctx, t, db, "SELECT CONSTRAINT_NAME, CHECK_CLAUSE FROM information_schema.CHECK_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = '"+
		database+"' AND TABLE_NAME = '"+table+"' ORDER BY CONSTRAINT_NAME")
}

func columnTypes(ctx context.Context, t *testing.T, db *sql.DB, database, table string) []string {
	t.Helper()
	return lines(ctx, t, db, "SELECT COLUMN_NAME, COLUMN_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = '"+
		database+"' AND TABLE_NAME = '"+table+"' ORDER BY ORDINAL_POSITION")
}

type sourceConnector interface {
	filament.Source
	filament.SchemaProvider
	filament.ResumePlanner
	filament.Resumable
}

type sinkConnector interface {
	filament.Sink
	filament.Schematized
	filament.LiveValidatable
}

// copyTable reads one table with src and writes it to the database with dst
// under the ingestion type.
func copyTable(ctx context.Context, t *testing.T, src sourceConnector, srcDSN string, dst sinkConnector, dstDSN, database, table string, ingestion filament.IngestionType) {
	t.Helper()
	cfg := filament.NewConfig(map[string]any{"dsn": srcDSN, "page_size": 1})
	if err := src.Configure(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(ctx) }()
	schema, err := src.Schema(ctx, table)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := src.PlanResume(ctx, []string{table}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows := &testutil.CollectSink{}
	defer rows.Release()
	if err := src.ExtractFrom(ctx, rows, filament.ExtractOpts{Resources: []string{table}}, plan); err != nil {
		t.Fatal(err)
	}

	policy := filament.WritePolicyForIngestion(ingestion)
	policy.Resource, policy.Keys = table, schema.PrimaryKey
	run := filament.RunSpec{
		Run:           "copy",
		Resources:     []string{table},
		Sink:          filament.Ref{Config: map[string]any{"dsn": dstDSN, "database": database}},
		WritePolicies: map[string]filament.WritePolicy{table: policy},
	}
	if err := dst.TestConnection(ctx, filament.NewConfig(run.Sink.Config)); err != nil {
		t.Fatalf("sink connection: %v", err)
	}
	if err := dst.Open(ctx, run); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dst.Close(ctx) }()
	if err := dst.EnsureSchema(ctx, table, schema); err != nil {
		t.Fatal(err)
	}
	if err := testutil.ApplyAll(ctx, dst, rows.BatchesFor(table), policy); err != nil {
		t.Fatal(err)
	}
	if err := dst.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

const everyType = `
CREATE TABLE every_type (
	id bigint unsigned PRIMARY KEY,
	flag boolean NOT NULL,
	amount decimal(20,4) NOT NULL,
	doc json NULL,
	tag uuid NULL,
	v4 inet4 NULL,
	v6 inet6 NULL,
	code binary(8) NOT NULL,
	packed varchar(200) COMPRESSED NULL,
	place point NULL,
	color enum('red','green') NOT NULL,
	picks set('a','b','c') NOT NULL,
	bits bit(12) NOT NULL,
	made datetime(6) NOT NULL,
	seen timestamp(6) NOT NULL,
	born year NULL,
	lasted time(6) NULL,
	note text NULL
);
INSERT INTO every_type VALUES
	(1, TRUE, 1234567890123456.1250, '{"tier": "gold", "n": [1, 2]}', '123e4567-e89b-12d3-a456-426614174000',
	 '192.168.1.10', '2001:db8::1', X'0102', REPEAT('pack', 40), POINT(1, 2), 'green', 'a,c', b'101010101010',
	 '2026-08-01 12:34:56.123456', '2026-08-01 12:34:56.000001', 2026, '-838:59:58.999999', 'tab	and \\ and ünicode'),
	(18446744073709551614, FALSE, -42.5, NULL, '00000000-0000-0000-0000-000000000000', '0.0.0.0', '::', X'00', NULL, NULL,
	 'red', '', b'0', '1000-01-01 00:00:00', '2000-01-01 00:00:00', NULL, '838:59:59', NULL);`

const everyTypeRows = `SELECT id, flag, amount, doc, tag, v4, v6, HEX(code), packed, HEX(place), color, picks, HEX(bits), made, seen, born, lasted, note FROM `

func TestMariaDBSnapshotKeepsEveryType(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, everyType)
		want := lines(ctx, t, db.RootDB, everyTypeRows+"test.every_type ORDER BY id")
		for _, ingestion := range []filament.IngestionType{filament.IngestionFullReplace, filament.IngestionFullUpsert, filament.IngestionFullAppend} {
			database := "sink_" + strings.ReplaceAll(string(ingestion), "-", "_")
			copyTable(ctx, t, mysqlsource.NewMariaDB(), db.DSN, mysqlsink.NewMariaDB(), db.RootDSN, database, "every_type", ingestion)
			if got := lines(ctx, t, db.RootDB, everyTypeRows+database+".every_type ORDER BY id"); !slices.Equal(got, want) {
				t.Fatalf("%s rows = %q, want %q", ingestion, got, want)
			}
			if got, want := columnTypes(ctx, t, db.RootDB, database, "every_type"), columnTypes(ctx, t, db.RootDB, "test", "every_type"); !slices.Equal(got, want) {
				t.Fatalf("%s column types = %q, want %q", ingestion, got, want)
			}
			if got, want := checks(ctx, t, db.RootDB, database, "every_type"), checks(ctx, t, db.RootDB, "test", "every_type"); len(want) != 1 || !slices.Equal(got, want) {
				t.Fatalf("%s checks = %q, want %q", ingestion, got, want)
			}
		}
	})
}

func TestMariaDBAndMySQLCopyEachOther(t *testing.T) {
	my := testcontainers.SharedMySQL(t)
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		database := "from_maria_" + db.Port
		exec(ctx, t, db.DB, everyType)
		copyTable(ctx, t, mysqlsource.NewMariaDB(), db.DSN, mysqlsink.New(), my.RootDSN, database, "every_type", filament.IngestionFullReplace)
		// MySQL prints JSON its own way, so compare a value inside it.
		rows := strings.Replace(everyTypeRows, " doc,", " JSON_UNQUOTE(JSON_EXTRACT(doc, '$.tier')),", 1)
		want := lines(ctx, t, db.RootDB, rows+"test.every_type ORDER BY id")
		if got := lines(ctx, t, my.RootDB, rows+database+".every_type ORDER BY id"); !slices.Equal(got, want) {
			t.Fatalf("mysql rows = %q, want %q", got, want)
		}
		types := columnTypes(ctx, t, my.RootDB, database, "every_type")
		for _, column := range []string{"doc|json", "tag|char(36)", "v4|varchar(15)", "v6|varchar(45)", "place|point"} {
			if !slices.Contains(types, column) {
				t.Fatalf("mysql column types = %q, want %q", types, column)
			}
		}

		exec(ctx, t, my.DB, `DROP TABLE IF EXISTS every_mysql_type;
			CREATE TABLE every_mysql_type (id int PRIMARY KEY, doc json NOT NULL, shapes geometrycollection NULL, name varchar(20) NOT NULL);
			INSERT INTO every_mysql_type VALUES (1, '{"a": 1}', ST_GeomFromText('GEOMETRYCOLLECTION(POINT(1 2))'), 'ünicode'), (2, '[]', NULL, '')`)
		copyTable(ctx, t, mysqlsource.New(), my.DSN, mysqlsink.NewMariaDB(), db.RootDSN, "from_mysql", "every_mysql_type", filament.IngestionFullReplace)
		const mysqlRows = `SELECT id, JSON_COMPACT(doc), HEX(shapes), name FROM from_mysql.every_mysql_type ORDER BY id`
		got := lines(ctx, t, db.RootDB, mysqlRows)
		shapes := lines(ctx, t, my.RootDB, "SELECT HEX(shapes) FROM test.every_mysql_type ORDER BY id")
		want = []string{`1|{"a":1}|` + shapes[0] + "|0x" + hex.EncodeToString([]byte("ünicode")), "2|[]|<null>|"}
		if !slices.Equal(got, want) {
			t.Fatalf("mariadb rows = %q, want %q", got, want)
		}
	})
}

// extract reads table as planned and returns the ids of its rows.
func extract(ctx context.Context, t *testing.T, src sourceConnector, table string, plan map[string]filament.Checkpoint, parallelism int) []string {
	t.Helper()
	out := &testutil.CollectSink{}
	defer out.Release()
	if err := src.ExtractFrom(ctx, out, filament.ExtractOpts{Resources: []string{table}, Parallelism: parallelism}, plan); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range testutil.DataRecords(out.Records) {
		ids = append(ids, row.ID)
	}
	return ids
}

func TestMariaDBParallelKeysetHasNoGapsOrDuplicates(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, `CREATE TABLE by_int (id bigint PRIMARY KEY, payload varchar(512) NOT NULL);
			INSERT INTO by_int SELECT seq, REPEAT('payload', 40) FROM seq_1_to_4000;
			CREATE TABLE by_uuid (id uuid PRIMARY KEY, payload varchar(512) NOT NULL);
			INSERT INTO by_uuid SELECT UUID(), REPEAT('payload', 40) FROM seq_1_to_4000;
			ANALYZE TABLE by_int, by_uuid`)
		src := mysqlsource.NewMariaDB()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "page_size": 97, "shard_pages": 1, "max_conns": 8})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()
		for _, table := range []string{"by_int", "by_uuid"} {
			plan, err := src.PlanResume(ctx, []string{table}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if ks, ok := checkpoint.ParseKeyset(plan[table]); !ok || len(ks.Shards) < 2 {
				t.Fatalf("%s: expected multiple keyset shards, got %#v", table, plan[table])
			}
			ids := extract(ctx, t, src, table, plan, 8)
			slices.Sort(ids)
			if len(ids) != 4000 || len(slices.Compact(ids)) != 4000 {
				t.Fatalf("%s: %d rows, want 4000 distinct", table, len(ids))
			}
		}
	})
}

// A page bound of a key with more fraction digits than MySQL allows is exact, so
// no row next to one is skipped or read again.
func TestMariaDBKeysetOnAHighScaleDecimal(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, `CREATE TABLE by_decimal (id decimal(38,35) PRIMARY KEY);
			INSERT INTO by_decimal SELECT seq * 0.00000000000000000000000000000000001 FROM seq_1_to_50`)
		src := mysqlsource.NewMariaDB()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "page_size": 7})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()
		plan, err := src.PlanResume(ctx, []string{"by_decimal"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids := extract(ctx, t, src, "by_decimal", plan, 1)
		if len(ids) != 50 || len(slices.Compact(slices.Clone(ids))) != 50 {
			t.Fatalf("%d rows, want 50 distinct: %v", len(ids), ids)
		}
	})
}

func TestMariaDBIncremental(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, `CREATE TABLE events (id uuid PRIMARY KEY, updated_at datetime(6) NOT NULL);
			INSERT INTO events SELECT CONCAT('00000000-0000-0000-0000-', LPAD(seq, 12, '0')), TIMESTAMP('2026-08-01') + INTERVAL seq SECOND FROM seq_1_to_200`)
		src := mysqlsource.NewMariaDB()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "page_size": 33})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()
		cursors := map[string]filament.ResourceCursorConfig{"events": {Field: "updated_at", LookbackSeconds: 0}}
		plan, err := src.PlanIncremental(ctx, []string{"events"}, nil, cursors)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(extract(ctx, t, src, "events", plan, 4)); got != 200 {
			t.Fatalf("backfill rows = %d, want 200", got)
		}
		promoted, ok := checkpoint.PromoteIncrementalBackfill(plan["events"])
		if !ok {
			t.Fatal("incremental backfill checkpoint did not promote")
		}
		exec(ctx, t, db.DB, `UPDATE events SET updated_at = '2026-08-03' WHERE id = '00000000-0000-0000-0000-000000000001';
			INSERT INTO events VALUES ('00000000-0000-0000-0000-000000000999', '2026-08-04')`)
		next, err := src.PlanIncremental(ctx, []string{"events"}, map[string]filament.Checkpoint{"events": promoted}, cursors)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000999"}
		if got := extract(ctx, t, src, "events", next, 2); !slices.Equal(got, want) {
			t.Fatalf("incremental ids = %v, want %v", got, want)
		}
	})
}

func TestMariaDBDiscover(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.DB, `CREATE TABLE plain (id int, part int, PRIMARY KEY (id, part));
			CREATE TABLE versioned (id int PRIMARY KEY) WITH SYSTEM VERSIONING;
			CREATE VIEW seen AS SELECT id FROM plain;
			CREATE SEQUENCE numbers`)
		src := mysqlsource.NewMariaDB()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN})); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Teardown(ctx) }()
		found, err := src.Discover(ctx, filament.DiscoverOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if len(found.Resources) != 1 || found.Resources[0].Name != "plain" || !slices.Equal(found.Resources[0].PrimaryKey, []string{"id", "part"}) {
			t.Fatalf("resources = %#v, want only plain", found.Resources)
		}
	})
}

func TestMariaDBConnectorRefusesMySQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	my := testcontainers.SharedMySQL(t)
	cfg := filament.NewConfig(map[string]any{"dsn": my.DSN})
	sink := mysqlsink.NewMariaDB()
	for name, err := range map[string]error{
		"source test":      mysqlsource.NewMariaDB().TestConnection(ctx, cfg),
		"source configure": mysqlsource.NewMariaDB().Configure(ctx, cfg),
		"sink test":        sink.TestConnection(ctx, cfg),
		"sink open":        sink.Open(ctx, filament.RunSpec{Run: "run", Sink: filament.Ref{Config: map[string]any{"dsn": my.DSN}}}),
	} {
		if err == nil || !strings.Contains(err.Error(), "is not MariaDB") {
			t.Errorf("%s: error = %v, want a refusal of a MySQL server", name, err)
		}
	}
}

func TestMariaDBEd25519Login(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.RootDB, `INSTALL SONAME 'auth_ed25519';
			CREATE OR REPLACE USER 'signer'@'%' IDENTIFIED VIA ed25519 USING PASSWORD('secret');
			GRANT ALL PRIVILEGES ON *.* TO 'signer'@'%'`)
		port, err := strconv.Atoi(db.Port)
		if err != nil {
			t.Fatal(err)
		}
		cfg := filament.NewConfig(map[string]any{
			"connection_method": "fields", "host": db.Host, "port": port,
			"username": "signer", "password": "secret", "database_name": db.Database,
		})
		if err := mysqlsource.NewMariaDB().TestConnection(ctx, cfg); err != nil {
			t.Fatalf("source: %v", err)
		}
		if err := mysqlsink.NewMariaDB().TestConnection(ctx, cfg); err != nil {
			t.Fatalf("sink: %v", err)
		}
		// About one challenge in 256 ends in a zero byte, so this many sign-ins
		// all but certainly meet one.
		source := mysqlsource.NewMariaDB()
		for attempt := range 2000 {
			if err := source.TestConnection(ctx, cfg); err != nil {
				t.Fatalf("sign-in %d: %v", attempt, err)
			}
		}
	})
}
