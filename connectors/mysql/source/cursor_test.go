package mysql

import (
	"strings"
	"testing"

	"github.com/galaxy-io/filament/rowmodel"
)

func TestCursorColumnsEligibility(t *testing.T) {
	schema := rowmodel.Schema{
		PrimaryKey: []string{"id"},
		Fields: []rowmodel.Field{
			{Name: "id", Native: "bigint unsigned"},
			{Name: "updated_at", Native: "datetime(6)"},
			{Name: "created_at", Native: "timestamp", Nullable: true},
			{Name: "amount", Native: "decimal(10,2)"},
			{Name: "name", Native: "varchar(255)"},
		},
	}
	cols := cursorColumnsFromSchema(schema, "")
	want := map[string]bool{"id": true, "updated_at": true}
	for _, c := range cols {
		if c.Eligible != want[c.Name] {
			t.Errorf("%s eligible = %v", c.Name, c.Eligible)
		}
		if c.Recommended != (c.Name == "updated_at") {
			t.Errorf("%s recommended = %v; the conventional updated_at should be the only one", c.Name, c.Recommended)
		}
	}
	if !cols[1].SupportsLookback || cols[0].SupportsLookback {
		t.Errorf("lookback support = id %v, updated_at %v", cols[0].SupportsLookback, cols[1].SupportsLookback)
	}
	if cols[2].Warning == "" {
		t.Error("nullable timestamp should warn")
	}

	cols = cursorColumnsFromSchema(schema, "ID")
	if !cols[0].Recommended || cols[1].Recommended {
		t.Errorf("configured cursor not the only recommendation over a conventional name: %+v", cols)
	}

	// Without a conventional name, several eligible columns recommend none.
	plain := rowmodel.Schema{Fields: []rowmodel.Field{{Name: "id", Native: "int"}, {Name: "touched", Native: "datetime"}}}
	for _, c := range cursorColumnsFromSchema(plain, "") {
		if c.Recommended {
			t.Errorf("%s recommended without a conventional name or a single eligible column", c.Name)
		}
	}

	single := rowmodel.Schema{Fields: []rowmodel.Field{{Name: "id", Native: "int"}, {Name: "name", Native: "text"}}}
	if cols := cursorColumnsFromSchema(single, ""); !cols[0].Recommended {
		t.Error("the only eligible column should be recommended")
	}
}

func TestCheckExpression(t *testing.T) {
	for _, expr := range []string{
		"COALESCE(updated_at, created_at)",
		"GREATEST(`Updated`, `Created`)",
		`IF(status = 'it\'s; fine', updated_at, created_at)`,
		"IF(status = 'a''b', updated_at, created_at)",
		"IF(`select` = 'now()', UNIX_TIMESTAMP(updated_at), id)",
	} {
		if err := checkExpression(expr); err != nil {
			t.Errorf("checkExpression(%q) = %v", expr, err)
		}
	}
	for _, expr := range []string{
		"",
		"id; DROP TABLE users",
		"id) FROM users UNION SELECT (1",
		"id -- comment",
		"id # comment",
		"id /* comment */",
		"?",
		"(id",
		`'it\'`,
		"(SELECT MAX(x) FROM other)",
		"(TABLE other LIMIT 1)",
		"COALESCE(updated_at, NOW())",
		"CURRENT_TIMESTAMP",
		"UNIX_TIMESTAMP( )",
		"RAND()",
		"COALESCE(updated_at, NOW\f())",
		strings.Repeat("a", maxExpressionLen+1),
	} {
		if err := checkExpression(expr); err == nil {
			t.Errorf("checkExpression(%q) accepted", expr)
		}
	}
}

func TestDriverTypeDecl(t *testing.T) {
	for in, want := range map[string]string{
		"DATETIME":        "datetime",
		"BIGINT":          "bigint",
		"UNSIGNED BIGINT": "bigint unsigned",
	} {
		if got := driverTypeDecl(in); got != want {
			t.Errorf("driverTypeDecl(%q) = %q, want %q", in, got, want)
		}
	}
	if !isCursorType(driverTypeDecl("UNSIGNED INT")) {
		t.Error("unsigned int should be a cursor type")
	}
}

func TestExpressionCursorBounds(t *testing.T) {
	cols := keyColumns([]string{exprPrefix + "COALESCE(a, b)", "id"}, []string{"datetime", "bigint"})
	if cols[0].ref() != "(COALESCE(a, b))" || cols[1].ref() != "t.`id`" {
		t.Fatalf("refs = %q %q", cols[0].ref(), cols[1].ref())
	}
	where, args := incrementalBounds(cols, []string{"2026-01-01 00:00:00"}, []string{"2026-02-01 00:00:00", "9"}, true)
	if !strings.Contains(where, "(COALESCE(a, b)) > CAST(? AS DATETIME(6))") || len(args) != 4 {
		t.Fatalf("start bounds = %s %v", where, args)
	}
	where, _ = incrementalBounds(cols, []string{"2026-01-01 00:00:00"}, []string{"2026-02-01 00:00:00", "9"}, false)
	if !strings.Contains(where, "(COALESCE(a, b)) >= CAST(? AS DATETIME(6))") {
		t.Fatalf("lookback bounds = %s", where)
	}
	q := incrementalPageSQL("`db`.`users`", "t.`id`", cols, where, 10)
	if !strings.Contains(q, "ORDER BY (COALESCE(a, b)), t.`id` LIMIT 10") {
		t.Fatalf("page sql = %s", q)
	}
}

func TestCheckKeyNamesRejectsExpressionPrefix(t *testing.T) {
	if err := checkKeyNames([]pkColumn{{name: "id", typ: "bigint"}, {name: "expr:id", typ: "bigint"}}); err == nil {
		t.Fatal("a column named like an expression key was accepted")
	}
	if err := checkKeyNames([]pkColumn{expressionKey("id", "bigint"), {name: "id", typ: "bigint"}}); err != nil {
		t.Fatalf("expression key rejected: %v", err)
	}
}
