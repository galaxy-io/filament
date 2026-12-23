//go:build integration

package conformance_test

// Postgres → MySQL through runner.RunOne. Postgres holds values MySQL has no
// type for: numeric NaN and Infinity, float specials, a BC date, and more
// fraction digits than decimal(65,30). With conformance on they land as their
// best fit and are counted. With it disabled the run fails on the first one.

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsink "github.com/galaxy-io/filament/connectors/mysql/sink"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/runner"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

const table = "conform_values"

// outcome is what one run reported: its terminal and every alteration count.
type outcome struct {
	failed   []string
	failure  string
	terminal string
	err      string
	altered  map[string]int64
}

func run(t *testing.T, ctx context.Context, pg *testcontainers.PG, my *testcontainers.MySQL, database string, opts filament.RunOptions) outcome {
	t.Helper()
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks.Register("mysql", func() filament.Sink { return mysqlsink.New() })
	return runPair(t, ctx, sources, sinks, filament.RunSpec{
		Run:       filament.RunID("conform-" + database),
		Source:    filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": "public"}},
		Sink:      filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN, "database": database}},
		Resources: []string{table},
		Options:   opts,
	})
}

// runPair runs spec as a full replace and collects what it reported.
func runPair(t *testing.T, ctx context.Context, sources *registry.Sources, sinks *registry.Sinks, spec filament.RunSpec) outcome {
	t.Helper()
	bus := inproc.New()
	defer func() { _ = bus.Close() }()
	facts, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer func() { _ = facts.Close() }()

	var mu sync.Mutex
	out := outcome{altered: map[string]int64{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for msg := range facts.C() {
			f, decodeErr := events.Decode(msg)
			_ = msg.Ack()
			if decodeErr != nil {
				continue
			}
			mu.Lock()
			switch d := f.Data.(type) {
			case events.BatchConformedEvent:
				for _, a := range d.Alterations {
					out.altered[a.Column+"/"+a.Rule+"/"+a.Action] += a.Values
				}
			case events.ResourceFailedEvent:
				out.failure = d.Error
			case events.RunCompletedEvent:
				out.failed = d.FailedResources
				out.terminal = f.Name
			case events.RunFailedEvent:
				out.terminal, out.err = f.Name, d.Error
			case events.RunPartialEvent:
				out.terminal, out.err = f.Name, d.Error
			}
			finished := out.terminal != ""
			mu.Unlock()
			if finished {
				return
			}
		}
	}()

	spec.Tenant = "t1"
	spec.IngestionTypes = map[string]filament.IngestionType{"": filament.IngestionFullReplace}
	if err := runner.RunOne(ctx, runner.Deps{Bus: bus, DataStore: sqlite.NewMemory(), Sources: sources, Sinks: sinks}, spec); err != nil {
		t.Fatalf("RunOne: %v", err)
	}
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("no terminal fact within 60s")
	}
	mu.Lock()
	defer mu.Unlock()
	return out
}

func TestPostgresToMySQLConformance(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	pg := testcontainers.Postgres(t)
	my := testcontainers.SharedMySQL(t)

	if _, err := pg.Pool().Exec(ctx, fmt.Sprintf(`
		CREATE TABLE %s (
			id bigint PRIMARY KEY,
			bounded numeric(12,4),
			unbounded numeric,
			ratio double precision,
			born date
		);
		INSERT INTO %s VALUES
			(1, 1.5,   12.5,  1.5, '2024-05-01'),
			(2, 'NaN', 'NaN', 'NaN', '0044-03-15 BC'),
			(3, 2.25,  0.1234567890123456789012345678905, 'Infinity', '9999-12-31'),
			(4, NULL,  'Infinity', NULL, NULL)`, table, table)); err != nil {
		t.Fatalf("seed: %v", err)
	}

	t.Run("on by default", func(t *testing.T) {
		got := run(t, ctx, pg, my, "conform_on", filament.RunOptions{})
		if got.terminal != events.RunCompleted.Name() {
			t.Fatalf("run ended %s: %s", got.terminal, got.err)
		}
		want := map[string]int64{
			"bounded/decimal.nan/null":        1, // flagged by the source: decimal128 has no NaN
			"unbounded/decimal.nan/null":      1,
			"unbounded/decimal.infinity/null": 1,
			"unbounded/decimal.scale/round":   1,
			"ratio/float.nan/null":            1,
			"ratio/float.infinity/null":       1,
			"born/temporal.range/null":        1,
		}
		for k, v := range want {
			if got.altered[k] != v {
				t.Errorf("%s: counted %d, want %d", k, got.altered[k], v)
			}
		}
		if len(got.altered) != len(want) {
			t.Errorf("alterations: %v, want %v", got.altered, want)
		}

		rows := read(t, ctx, my.RootDB, "conform_on")
		wantRows := []string{
			"1|1.5000|12.500000000000000000000000000000|1.5|2024-05-01",
			"2|NULL|NULL|NULL|NULL",
			"3|2.2500|0.123456789012345678901234567891|NULL|9999-12-31",
			"4|NULL|NULL|NULL|NULL",
		}
		if !slices.Equal(rows, wantRows) {
			t.Errorf("destination rows:\n got %s\nwant %s", strings.Join(rows, "\n     "), strings.Join(wantRows, "\n     "))
		}
	})

	t.Run("existing decimal", func(t *testing.T) {
		for _, stmt := range []string{"CREATE DATABASE conform_live", "CREATE TABLE conform_live.conform_values (id bigint PRIMARY KEY,bounded decimal(3,1))"} {
			if _, err := my.RootDB.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		got := run(t, ctx, pg, my, "conform_live", filament.RunOptions{})
		if got.terminal != events.RunCompleted.Name() || got.altered["bounded/decimal.scale/round"] != 1 {
			t.Fatalf("result: %+v", got)
		}
		if rows := read(t, ctx, my.RootDB, "conform_live"); len(rows) != 4 || !strings.HasPrefix(rows[2], "3|2.3|") {
			t.Fatalf("rows: %v", rows)
		}
	})
	t.Run("disabled fails the run", func(t *testing.T) {
		got := run(t, ctx, pg, my, "conform_off", filament.RunOptions{DisableConformance: true})
		if got.terminal != events.RunFailed.Name() {
			t.Fatalf("run ended %s, want run.failed", got.terminal)
		}
		if !strings.Contains(got.err, "conformance is disabled") {
			t.Errorf("error does not name conformance: %s", got.err)
		}
		if len(got.altered) != 0 {
			t.Errorf("a disabled run reported alterations: %v", got.altered)
		}
	})
}

func read(t *testing.T, ctx context.Context, db *sql.DB, database string) []string {
	t.Helper()
	result, err := db.QueryContext(ctx, fmt.Sprintf(`SELECT id, CAST(bounded AS CHAR), CAST(unbounded AS CHAR), CAST(ratio AS CHAR), CAST(born AS CHAR) FROM %s.%s ORDER BY id`, database, table))
	if err != nil {
		t.Fatalf("read destination: %v", err)
	}
	defer result.Close()
	var rows []string
	for result.Next() {
		var id int64
		var cols [4]sql.NullString
		if err := result.Scan(&id, &cols[0], &cols[1], &cols[2], &cols[3]); err != nil {
			t.Fatal(err)
		}
		row := fmt.Sprint(id)
		for _, c := range cols {
			if !c.Valid {
				row += "|NULL"
				continue
			}
			row += "|" + c.String
		}
		rows = append(rows, row)
	}
	if err := result.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestMySQLSignedDecimalDriftPreservesSnapshot(t *testing.T) {
	ctx := t.Context()
	my := testcontainers.SharedMySQL(t)
	exec := func(stmt string) {
		t.Helper()
		if _, err := my.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE amounts (id integer PRIMARY KEY, amount decimal(12,2) unsigned)")
	exec("INSERT INTO amounts VALUES (1, 42.50)")
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("mysql", func() filament.Source { return mysqlsource.New() })
	sinks.Register("mysql", func() filament.Sink { return mysqlsink.New() })
	spec := filament.RunSpec{
		Run: "initial", Resources: []string{"amounts"},
		Source: filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN}},
		Sink:   filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN, "database": "drift_dest", "schema_evolution": "strict"}},
	}
	if got := runPair(t, ctx, sources, sinks, spec); got.terminal != events.RunCompleted.Name() {
		t.Fatal(got)
	}
	exec("ALTER TABLE amounts MODIFY amount decimal(12,2)")
	exec("UPDATE amounts SET amount = -1.25")
	spec.Run = "signed"
	got := runPair(t, ctx, sources, sinks, spec)
	if got.terminal != events.RunFailed.Name() || !strings.Contains(got.err, "schema_blocked") {
		t.Errorf("expected a schema block before replacement, got %+v", got)
	}
	var value string
	if err := my.RootDB.QueryRowContext(ctx, "SELECT amount FROM drift_dest.amounts WHERE id=1").Scan(&value); err != nil || value != "42.50" {
		t.Fatalf("previous snapshot amount=%q err=%v", value, err)
	}
}

func TestMySQLUnsignedBigintRoundTrip(t *testing.T) {
	ctx := t.Context()
	my := testcontainers.SharedMySQL(t)
	for _, stmt := range []string{
		"CREATE TABLE unsigned_keys (id bigint unsigned PRIMARY KEY)",
		"INSERT INTO unsigned_keys VALUES (18446744073709551615)",
	} {
		if _, err := my.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("mysql", func() filament.Source { return mysqlsource.New() })
	sinks.Register("mysql", func() filament.Sink { return mysqlsink.New() })
	for _, runID := range []filament.RunID{"create", "repeat"} {
		got := runPair(t, ctx, sources, sinks, filament.RunSpec{
			Run:       runID,
			Source:    filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN}},
			Sink:      filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN, "database": "unsigned_dest"}},
			Resources: []string{"unsigned_keys"},
		})
		if got.terminal != events.RunCompleted.Name() || len(got.altered) != 0 {
			t.Fatal(runID, got.err, got.altered)
		}
		var id string
		if err := my.RootDB.QueryRowContext(ctx, "SELECT id FROM unsigned_dest.unsigned_keys").Scan(&id); err != nil || id != "18446744073709551615" {
			t.Fatal(runID, id, err)
		}
	}
}

func TestMySQLLiveWidths(t *testing.T) {
	ctx := t.Context()
	pg := testcontainers.Postgres(t)
	my := testcontainers.SharedMySQL(t)
	_, err := pg.Pool().Exec(ctx, "CREATE TABLE conform_values (id bigint PRIMARY KEY, at_time timestamptz, short_name text, note text, data bytea, fixed bytea); INSERT INTO conform_values VALUES(1,'2024-01-01T00:00:00.123456Z','abcde',repeat('é',128),decode(repeat('00',256),'hex'),decode('41','hex')),(2,'2040-01-01Z','b ',NULL,NULL,NULL)")
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"CREATE DATABASE widths", "CREATE TABLE widths.conform_values(id bigint PRIMARY KEY, at_time timestamp(3) NULL, short_name char(3),note tinytext,data tinyblob,fixed binary(3))"} {
		if _, err := my.RootDB.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	got := run(t, ctx, pg, my, "widths", filament.RunOptions{})
	if got.terminal != events.RunCompleted.Name() {
		t.Fatal(got.err)
	}
	for _, key := range []string{"at_time/temporal.precision/truncate", "at_time/temporal.range/null", "short_name/text.length/truncate", "short_name/text.trailing_spaces/strip", "note/text.length/truncate", "data/binary.length/null", "fixed/binary.padding/replace"} {
		if got.altered[key] != 1 {
			t.Errorf("%s: %v", key, got.altered)
		}
	}
	var ok bool
	err = my.RootDB.QueryRowContext(ctx, "SELECT microsecond(at_time)=123000 AND short_name='abc' AND octet_length(note)=254 AND data IS NULL AND hex(fixed)='410000' FROM widths.conform_values WHERE id=1").Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("live result: %v, %v", ok, err)
	}
}

func TestMySQLWideUnsignedDecimalRoundTrip(t *testing.T) {
	ctx := t.Context()
	my := testcontainers.SharedMySQL(t)
	const amount = "1234567890123456789012345678901234567890.12"
	for _, stmt := range []string{
		"CREATE TABLE unsigned_amounts (id integer PRIMARY KEY, amount decimal(50,2) unsigned)",
		"INSERT INTO unsigned_amounts VALUES (1," + amount + ")",
	} {
		if _, err := my.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("mysql", func() filament.Source { return mysqlsource.New() })
	sinks.Register("mysql", func() filament.Sink { return mysqlsink.New() })
	for _, run := range []filament.RunID{"create", "repeat", "widen_unsigned", "widen_signed"} {
		suffix := " unsigned"
		if run == "widen_signed" {
			suffix = ""
		}
		if run == "widen_unsigned" || run == "widen_signed" {
			for _, stmt := range []string{"DELETE FROM unsigned_amount_dest.unsigned_amounts", "ALTER TABLE unsigned_amount_dest.unsigned_amounts MODIFY amount decimal(30,2)" + suffix} {
				if _, err := my.RootDB.ExecContext(ctx, stmt); err != nil {
					t.Fatal(err)
				}
			}
		}
		got := runPair(t, ctx, sources, sinks, filament.RunSpec{
			Run: run, Resources: []string{"unsigned_amounts"},
			Source: filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN}},
			Sink:   filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN, "database": "unsigned_amount_dest", "schema_evolution": "safe_widen"}},
		})
		if got.terminal != events.RunCompleted.Name() || len(got.altered) != 0 {
			t.Fatal(got)
		}
		var value string
		if err := my.RootDB.QueryRowContext(ctx, "SELECT amount FROM unsigned_amount_dest.unsigned_amounts").Scan(&value); err != nil || value != amount {
			t.Fatal(value, err)
		}
		var typ string
		if err := my.RootDB.QueryRowContext(ctx, "SELECT COLUMN_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='unsigned_amount_dest' AND TABLE_NAME='unsigned_amounts' AND COLUMN_NAME='amount'").Scan(&typ); err != nil || typ != "decimal(50,2)"+suffix {
			t.Fatal(typ, err)
		}
	}
}

func TestMySQLWideDecimalRoundTrip(t *testing.T) {
	ctx := t.Context()
	my := testcontainers.SharedMySQL(t)
	const amount = "1234567890123456789012345678901234567890.12"
	for _, stmt := range []string{
		"CREATE TABLE wide_amounts (id integer PRIMARY KEY, amount decimal(50,2))",
		"INSERT INTO wide_amounts VALUES (1," + amount + ")",
	} {
		if _, err := my.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("mysql", func() filament.Source { return mysqlsource.New() })
	sinks.Register("mysql", func() filament.Sink { return mysqlsink.New() })
	for _, run := range []filament.RunID{"create", "widen"} {
		if run == "widen" {
			for _, stmt := range []string{"DELETE FROM wide_dest.wide_amounts", "ALTER TABLE wide_dest.wide_amounts MODIFY amount decimal(30,2)"} {
				if _, err := my.RootDB.ExecContext(ctx, stmt); err != nil {
					t.Fatal(err)
				}
			}
		}
		got := runPair(t, ctx, sources, sinks, filament.RunSpec{
			Run: run, Resources: []string{"wide_amounts"},
			Source: filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN}},
			Sink:   filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN, "database": "wide_dest", "schema_evolution": "safe_widen"}},
		})
		if got.terminal != events.RunCompleted.Name() || len(got.altered) != 0 {
			t.Fatal(run, got)
		}
		var value string
		if err := my.RootDB.QueryRowContext(ctx, "SELECT amount FROM wide_dest.wide_amounts").Scan(&value); err != nil || value != amount {
			t.Fatal(run, value, err)
		}
	}
}

func TestMySQLDurationRoundTrip(t *testing.T) {
	ctx := t.Context()
	my := testcontainers.SharedMySQL(t)
	for _, stmt := range []string{
		"CREATE TABLE durations (id int PRIMARY KEY, elapsed time(6) NOT NULL)",
		"INSERT INTO durations VALUES (1,'-838:59:59'), (2,'-00:00:00.000001'), (3,'24:00:00'), (4,'100:00:00.123456'), (5,'838:59:59')",
	} {
		if _, err := my.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("mysql", func() filament.Source { return mysqlsource.New() })
	sinks.Register("mysql", func() filament.Sink { return mysqlsink.New() })
	got := runPair(t, ctx, sources, sinks, filament.RunSpec{
		Run:       "durations",
		Source:    filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN}},
		Sink:      filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN, "database": "duration_dest"}},
		Resources: []string{"durations"},
	})
	if got.terminal != events.RunCompleted.Name() || len(got.altered) != 0 {
		t.Fatal(got.err, got.altered)
	}
	var result string
	if err := my.RootDB.QueryRowContext(ctx, "SELECT GROUP_CONCAT(elapsed ORDER BY id) FROM duration_dest.durations").Scan(&result); err != nil || result != "-838:59:59.000000,-00:00:00.000001,24:00:00.000000,100:00:00.123456,838:59:59.000000" {
		t.Fatal(result, err)
	}
}
