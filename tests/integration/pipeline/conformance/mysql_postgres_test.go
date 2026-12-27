//go:build integration

package conformance_test

// MySQL → Postgres through runner.RunOne. MySQL holds text, times and JSON
// Postgres refuses: a NUL character in text, a time outside the day, and the
// escape \u0000 in a document bound for jsonb. Each lands as its best fit and
// is counted, and the load that would have failed completes.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

const textTable = "conform_text"

func TestMySQLToPostgresConformance(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	pg := testcontainers.Postgres(t)
	my := testcontainers.SharedMySQL(t)

	for _, stmt := range []string{
		fmt.Sprintf(`CREATE TABLE %s (id bigint PRIMARY KEY, note varchar(50), took time, doc json)`, textTable),
		fmt.Sprintf(`INSERT INTO %s VALUES
			(1, 'plain', '10:00:00', '{"a": 1}'),
			(2, CONCAT('a', CHAR(0), 'b'), '-01:30:00', '{"s": "a\\u0000b"}'),
			(3, NULL, '30:00:00', NULL)`, textTable),
	} {
		if _, err := my.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	conn, err := my.DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, sql := range []string{"SET SESSION sql_mode=''", "ALTER TABLE conform_text ADD born date, ADD updated datetime", "UPDATE conform_text SET born='0000-00-00',updated='2024-00-01 10:00:00' WHERE id=1"} {
		if _, err := conn.ExecContext(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := pg.Pool().Exec(ctx, "CREATE TABLE conform_text (id bigint PRIMARY KEY, note varchar(3))"); err != nil {
		t.Fatal(err)
	}
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("mysql", func() filament.Source { return mysqlsource.New() })
	sinks.Register("postgres", func() filament.Sink { return pgsink.New() })
	got := runPair(t, ctx, sources, sinks, filament.RunSpec{
		Run:       "conform-text",
		Source:    filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.DSN}},
		Sink:      filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": "public"}},
		Resources: []string{textTable},
	})
	if got.terminal != events.RunCompleted.Name() {
		t.Fatalf("run ended %s: %s", got.terminal, got.err)
	}
	want := map[string]int64{
		"born/temporal.zero/null": 1, "updated/temporal.zero/null": 1,
		"note/text.length/truncate": 1,
		"note/text.nul/strip":       1,
		"took/time.range/null":      2,
		"doc/json.nul/null":         1,
	}
	for k, v := range want {
		if got.altered[k] != v {
			t.Errorf("%s: counted %d, want %d", k, got.altered[k], v)
		}
	}
	if len(got.altered) != len(want) {
		t.Errorf("alterations: %v, want %v", got.altered, want)
	}

	result, err := pg.Pool().Query(ctx, fmt.Sprintf(`SELECT id, note, took::text, doc::text FROM public.%s ORDER BY id`, textTable))
	if err != nil {
		t.Fatalf("read destination: %v", err)
	}
	defer result.Close()
	var rows []string
	for result.Next() {
		var id int64
		var cols [3]*string
		if err := result.Scan(&id, &cols[0], &cols[1], &cols[2]); err != nil {
			t.Fatal(err)
		}
		row := fmt.Sprint(id)
		for _, c := range cols {
			if c == nil {
				row += "|NULL"
				continue
			}
			row += "|" + *c
		}
		rows = append(rows, row)
	}
	if err := result.Err(); err != nil {
		t.Fatal(err)
	}
	wantRows := []string{
		`1|pla|10:00:00|{"a": 1}`,
		`2|ab|NULL|NULL`,
		`3|NULL|NULL|NULL`,
	}
	if !slices.Equal(rows, wantRows) {
		t.Errorf("destination rows:\n got %s\nwant %s", strings.Join(rows, "\n     "), strings.Join(wantRows, "\n     "))
	}
}
