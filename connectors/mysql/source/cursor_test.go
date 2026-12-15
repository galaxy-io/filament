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

func TestStartCursorBounds(t *testing.T) {
	cols := keyColumns([]string{"updated_at", "id"}, []string{"datetime", "bigint"})
	where, args := incrementalBounds(cols, []string{"2026-01-01 00:00:00"}, []string{"2026-02-01 00:00:00", "9"}, true)
	if !strings.Contains(where, "t.`updated_at` > CAST(? AS DATETIME(6))") || len(args) != 4 {
		t.Fatalf("start bounds = %s %v", where, args)
	}
	where, _ = incrementalBounds(cols, []string{"2026-01-01 00:00:00"}, []string{"2026-02-01 00:00:00", "9"}, false)
	if !strings.Contains(where, "t.`updated_at` >= CAST(? AS DATETIME(6))") {
		t.Fatalf("lookback bounds = %s", where)
	}
}
