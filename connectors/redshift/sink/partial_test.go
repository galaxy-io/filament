package redshift

import (
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/sqlfold/sqlfoldtest"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestPartialStage(t *testing.T) {
	model := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64}, {Name: "value", Logical: rowmodel.LogicalJSON, Nullable: true}}}
	b := sqlfoldtest.Patch(t, model)
	table, err := defineTable("landing", "events", model, filament.WriteMerge, "test")
	if err != nil {
		t.Fatal(err)
	}
	table.mask = internalColumn{name: "_inherit", identifier: quoteIdent("_inherit")}
	rec := foldRecord(table, b)
	defer rec.Release()
	if rec.NumCols() != 5 || rec.Column(4).ValueStr(0) != "01" {
		t.Fatalf("incomplete staged row %s", rec)
	}
	if _, err := encodeParquet(rec); err != nil {
		t.Fatal(err)
	}
	if ddl := createTempTableSQL("stage", table, true); !strings.Contains(ddl, table.mask.identifier+" VARCHAR") {
		t.Fatal(ddl)
	}
	q := partialPlan(table, "stage", table.qualified, b).Query()
	if !strings.Contains(q, "JSON_PARSE(FIRST_VALUE(") {
		t.Fatal(q)
	}
	if insert := insertFromStageSQL(table.qualified, "folded", table, true); strings.Contains(insert, "JSON_PARSE") {
		t.Fatal(insert)
	}
}
