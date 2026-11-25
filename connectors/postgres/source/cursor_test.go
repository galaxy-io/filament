package postgres

import (
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/internal/sqlcursor"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestCursorTypes(t *testing.T) {
	for _, typ := range []string{"timestamptz", "timestamp without time zone", "bigint", "integer", "smallint"} {
		if !isCursorType(typ) {
			t.Errorf("%q should be a cursor type", typ)
		}
	}
	for _, typ := range []string{"numeric(12,2)", "uuid", "text", "date", "jsonb", "double precision"} {
		if isCursorType(typ) {
			t.Errorf("%q should not be a cursor type", typ)
		}
	}
}

func TestCheckExpression(t *testing.T) {
	for _, expr := range []string{
		"COALESCE(updated_at, created_at)",
		`GREATEST("Updated", "Created")`,
		"CASE WHEN status = 'x;y' THEN updated_at ELSE created_at END",
		"(id)",
		`COALESCE("select", 'select 1')`,
		"updated_at AT TIME ZONE 'UTC'",
		"CAST(date_trunc('second', LEAST(updated_at, created_at)) AS timestamp(3))",
		"updated_at AT TIME ZONE 'America/Los_Angeles'",
		`"U&x" + 1`,
		"EXTRACT(EPOCH FROM (updated_at))::bigint",
		"t.updated_at + make_interval(secs => 1)",
	} {
		if err := dialect.Check(expr); err != nil {
			t.Errorf("dialect.Check(%q) = %v", expr, err)
		}
	}
	for _, expr := range []string{
		"",
		"id; DROP TABLE users",
		"id) FROM users UNION SELECT (1",
		"id -- comment",
		"id /* comment */",
		"$$x$$",
		"$1",
		"(id",
		"'unterminated",
		"(SELECT max(x) FROM other)",
		"(select x from other limit 1)",
		"(TABLE other)",
		`length(E'\'' || (select max(id) from other) || E'\'')`,
		`U&'\0041'`,
		"length(table_to_xml('other', true, false, '')::text)",
		"length(query_to_xml('select 1', true, false, '')::text)",
		"pg_catalog.coalesce(a, b)",
		`"coalesce"(a, b)`,
		"clock_timestamp()",
		"statement_timestamp()",
		"random()::int",
		"my_fn(updated_at)",
		"length(query_to_xml\f('SELECT * FROM private_table',true,false,'')::text)",
		"length(query_to_xml\v('SELECT 1',true,false,'')::text)",
		`length(U&"query_to_xml" UESCAPE '!'('SELECT * FROM private_table',true,false,'')::text)`,
		`u&"x"`,
		"GREATEST(updated_at, now())",
		"LEAST(updated_at, transaction_timestamp())",
		"GREATEST(updated_at, CURRENT_TIMESTAMP)",
		"COALESCE(updated_at, localtimestamp)",
		"GREATEST(updated_at, 'now'::timestamptz)",
		"COALESCE(updated_at, 'Today'::date)",
		"extract(epoch from age(updated_at))::bigint",
		strings.Repeat("a", sqlcursor.MaxExpressionLen+1),
	} {
		if err := dialect.Check(expr); err == nil {
			t.Errorf("dialect.Check(%q) accepted", expr)
		}
	}
}

func TestKeyColumnsRestoresExpression(t *testing.T) {
	cols := keyColumns([]string{sqlcursor.ExprPrefix + "COALESCE(a, b)", "id"}, []string{"timestamp without time zone", "bigint"})
	if cols[0].expr != "COALESCE(a, b)" || cols[0].ref() != "(COALESCE(a, b))" {
		t.Fatalf("expression key = %+v", cols[0])
	}
	if cols[1].expr != "" || cols[1].ref() != `t."id"` {
		t.Fatalf("column key = %+v", cols[1])
	}
	where, args := incrementalBounds(cols, []string{"2026-01-01 00:00:00", "4"}, []string{"2026-02-01 00:00:00", "9"}, false)
	if !strings.HasPrefix(where, "(COALESCE(a, b)) IS NOT NULL") || len(args) != 4 {
		t.Fatalf("bounds = %s %v", where, args)
	}
	q := incrementalPageSQL(`"public"."users"`, `t."id"`, cols, where, 10)
	if !strings.Contains(q, `ORDER BY (COALESCE(a, b)), t."id" LIMIT 10`) {
		t.Fatalf("page sql = %s", q)
	}
}

func TestConfigureCursorsTakesEachCallAlone(t *testing.T) {
	s := &Source{
		cursorColumns: map[string]string{"events": "updated_at"},
		cursorExprs:   map[string]string{"events": "COALESCE(a, b)"},
	}
	if err := s.configureCursors([]string{"events"}, nil); err != nil {
		t.Fatal(err)
	}
	if s.cursorColumns["events"] != "" || s.cursorExprs["events"] != "" {
		t.Fatalf("an unconfigured resource kept %q / %q", s.cursorColumns["events"], s.cursorExprs["events"])
	}
	if err := s.configureCursors([]string{"events"}, map[string]filament.ResourceCursorConfig{
		"events": {Field: "id", Expression: "id"},
	}); err == nil {
		t.Fatal("a field and an expression together were accepted")
	}
}

func TestCursorColumnsRecommendation(t *testing.T) {
	schema := rowmodel.Schema{
		PrimaryKey: []string{"id"},
		Fields: []rowmodel.Field{
			{Name: "id", Native: "bigint"},
			{Name: "created_at", Native: "timestamptz"},
			{Name: "updated_at", Native: "timestamp with time zone"},
		},
	}
	recommended := func(cols []filament.CursorColumn) []string {
		var out []string
		for _, c := range cols {
			if c.Recommended {
				out = append(out, c.Name)
			}
		}
		return out
	}
	if r := recommended(cursorColumnsFromSchema(schema, "")); len(r) != 1 || r[0] != "updated_at" {
		t.Fatalf("recommended %v, want the conventional [updated_at]", r)
	}
	if r := recommended(cursorColumnsFromSchema(schema, "id")); len(r) != 1 || r[0] != "id" {
		t.Fatalf("recommended %v, want the configured [id]", r)
	}
	schema.Fields[2].Name = "touched_at"
	if r := recommended(cursorColumnsFromSchema(schema, "")); len(r) != 0 {
		t.Fatalf("recommended %v without a conventional name or a single eligible column", r)
	}
	schema.Fields = schema.Fields[:1]
	if r := recommended(cursorColumnsFromSchema(schema, "")); len(r) != 1 || r[0] != "id" {
		t.Fatalf("recommended %v, want the only eligible [id]", r)
	}
}

func TestFieldIndexPrefersExactName(t *testing.T) {
	fields := []rowmodel.Field{{Name: "UpdatedAt"}, {Name: "updatedat"}, {Name: "Created"}}
	if got := fieldIndex(fields, "updatedat"); got != 1 {
		t.Fatalf("exact name = %d, want 1", got)
	}
	if got := fieldIndex(fields, "UPDATEDAT"); got != -1 {
		t.Fatalf("ambiguous folded name = %d, want -1", got)
	}
	if got := fieldIndex(fields, "created"); got != 2 {
		t.Fatalf("single folded match = %d, want 2", got)
	}
}

func TestRelativeStartWord(t *testing.T) {
	for _, start := range []string{"now", " Today ", "yesterday 12:00", "tomorrow"} {
		if relativeStartWord(start) == "" {
			t.Errorf("%q should be relative", start)
		}
	}
	for _, start := range []string{"2024-01-01", "2024-01-01 00:00:00+00", "epoch", "infinity", "100"} {
		if relativeStartWord(start) != "" {
			t.Errorf("%q should be absolute", start)
		}
	}
}
