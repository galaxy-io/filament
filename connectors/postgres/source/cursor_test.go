package postgres

import (
	"testing"

	"github.com/galaxy-io/filament"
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

func TestConfigureCursorsTakesEachCallAlone(t *testing.T) {
	s := &Source{cursorColumns: map[string]string{"events": "updated_at"}}
	if err := s.configureCursors([]string{"events"}, nil); err != nil {
		t.Fatal(err)
	}
	if s.cursorColumns["events"] != "" {
		t.Fatalf("an unconfigured resource kept %q", s.cursorColumns["events"])
	}
	if err := s.configureCursors([]string{"events"}, map[string]filament.ResourceCursorConfig{
		"events": {Field: "id", LookbackSeconds: -1},
	}); err == nil {
		t.Fatal("a negative lookback was accepted")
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
