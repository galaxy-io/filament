package sqlcursor

import (
	"errors"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
)

var testDialect = Dialect{
	Strings:       "'",
	Names:         map[byte]byte{'"': '"', '[': ']'},
	Forbidden:     map[byte]string{'\\': "escapes"},
	Unquoted:      map[byte]string{'$': "parameters", '@': "variables"},
	UnicodePrefix: true,
	Calls:         []string{"coalesce", "cast", "as", "and", "unix_timestamp"},
	NoArgs:        []string{"unix_timestamp"},
	Words:         map[string]string{"select": "subquery", "current_timestamp": "clock"},
	Literal: func(text string) error {
		if text == "now" {
			return errors.New("relative")
		}
		return nil
	},
}

func TestCheck(t *testing.T) {
	for _, expr := range []string{
		"COALESCE(updated_at, created_at)",
		`COALESCE("select", [Created At], 'it''s (select now())')`,
		"t.updated_at",
		"CAST (x AS int) + 1",
		"UNIX_TIMESTAMP(updated_at)",
		`"U&x"`,
		"a & b",
	} {
		if err := testDialect.Check(expr); err != nil {
			t.Errorf("Check(%q) = %v", expr, err)
		}
	}
	for _, expr := range []string{
		"",
		strings.Repeat("a", MaxExpressionLen+1),
		"id; DROP TABLE users",
		"id) FROM users UNION SELECT (1",
		"(id",
		"'unterminated",
		"[unterminated",
		"id -- comment",
		"id /* comment */",
		`'\'`,
		"$1",
		"@x",
		"fn\f(x)",
		"fn\v(x)",
		"random()",
		"pg_catalog.coalesce(a, b)",
		"[dbo] . [x].coalesce(a)",
		`"coalesce"(a, b)`,
		"[fn](a)",
		"'fn'(a)",
		"(select max(x) from other)",
		"COALESCE(a, CURRENT_TIMESTAMP)",
		"UNIX_TIMESTAMP( )",
		"COALESCE(a, 'now')",
		`U&"fn" UESCAPE '!'(x)`,
		`u&'x'`,
	} {
		if err := testDialect.Check(expr); err == nil {
			t.Errorf("Check(%q) accepted", expr)
		}
	}
}

func TestCheckBackslashEscapesInsideStrings(t *testing.T) {
	d := Dialect{Strings: `'"`, Names: map[byte]byte{'`': '`'}, Backslash: true, Calls: []string{"if"}}
	if err := d.Check(`IF(status = 'it\'s; fine', a, b)`); err != nil {
		t.Fatal(err)
	}
	if err := d.Check(`'it\'`); err == nil {
		t.Fatal("a string closed only by an escaped quote was accepted")
	}
}

func TestKeyNames(t *testing.T) {
	if expr, ok := SplitKey(KeyName("COALESCE(a, b)")); !ok || expr != "COALESCE(a, b)" {
		t.Fatalf("SplitKey = %q, %v", expr, ok)
	}
	if _, ok := SplitKey("id"); ok {
		t.Fatal("a column read as an expression")
	}
	if err := CheckKeyNames("id", "expr:id"); err == nil {
		t.Fatal("a column named like an expression key was accepted")
	}
	if err := CheckKeyNames("id", "updated_at"); err != nil {
		t.Fatal(err)
	}
}

func TestSettings(t *testing.T) {
	if field, expr, err := Settings("t", filament.ResourceCursorConfig{Field: "id", Expression: " "}); err != nil || field != "id" || expr != "" {
		t.Fatalf("blank expression = %q, %q, %v", field, expr, err)
	}
	if _, _, err := Settings("t", filament.ResourceCursorConfig{Field: "id", Expression: "id"}); err == nil {
		t.Fatal("a field and an expression together were accepted")
	}
	if _, _, err := Settings("t", filament.ResourceCursorConfig{LookbackSeconds: -1}); err == nil {
		t.Fatal("a negative lookback was accepted")
	}
}

func TestReusePlanResetsOnChangedStart(t *testing.T) {
	cols, types := []string{"id"}, []string{"bigint"}
	prev := checkpoint.KeysetCheckpoint{
		Mode: checkpoint.ModeIncremental, Cols: cols, Types: types,
		Shards: []checkpoint.KeysetShard{{}}, Meta: map[string]string{MetaStart: "100"},
	}.ToCheckpoint("t")
	if _, ok := ReusePlan("t", prev, cols, types, "100"); !ok {
		t.Fatal("same start should reuse the plan")
	}
	if _, ok := ReusePlan("t", prev, cols, types, "200"); ok {
		t.Fatal("changed start should reset the plan")
	}
	if _, ok := ReusePlan("t", prev, []string{KeyName("id")}, types, "100"); ok {
		t.Fatal("changed cursor should reset the plan")
	}
}

func TestConventionalRank(t *testing.T) {
	if ConventionalRank("Updated_At") != 2 || ConventionalRank("ModifiedOn") >= AfterConventional || ConventionalRank("created_at") != 0 {
		t.Fatal("conventional ranks out of order")
	}
}
