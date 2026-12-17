package mysql

import (
	"testing"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestRowBudget(t *testing.T) {
	for _, tc := range []struct {
		logical rowmodel.LogicalType
		length  int
		want    string
	}{{rowmodel.LogicalString, 16000, "longtext"}, {rowmodel.LogicalBytes, 40000, "longblob"}} {
		model := rowmodel.Schema{Resource: "wide", Fields: []rowmodel.Field{
			{Name: "a", Logical: tc.logical, Length: tc.length},
			{Name: "b", Logical: tc.logical, Length: tc.length},
		}}
		got := columnTypes(model, false)
		checked, err := physicalSchema("wide", model)
		if err != nil {
			t.Fatal(err)
		}
		for i, typ := range got {
			if typ != tc.want || checked.Fields[i].Native != typ {
				t.Fatalf("types %v checked %v", got, checked.Fields)
			}
		}
	}
}

func TestSignedDisplayWidths(t *testing.T) {
	for typ, want := range map[string]rowmodel.LogicalType{"smallint(5)": rowmodel.LogicalInt16, "int(10)": rowmodel.LogicalInt32, "bigint(19)": rowmodel.LogicalInt64, "tinyint(1)": rowmodel.LogicalBool} {
		var live conform.Destination
		if err := addLiveColumn(&live, rowmodel.Field{Name: "n", Native: typ}); err != nil {
			t.Fatal(err)
		}
		if live.Fields[0].Logical != want {
			t.Fatal(live.Fields)
		}
	}
	if normalizeType("int(10) unsigned") != "int(10) unsigned" {
		t.Fatal("lost unsigned modifier")
	}
}

func TestPortableColumnBounds(t *testing.T) {
	for _, tc := range []struct {
		field rowmodel.Field
		want  string
	}{
		{rowmodel.Field{Logical: rowmodel.LogicalString, Length: 12}, "varchar(12)"},
		{rowmodel.Field{Logical: rowmodel.LogicalString, Length: 16384}, "longtext"},
		{rowmodel.Field{Logical: rowmodel.LogicalBytes, Length: 12}, "varbinary(12)"},
		{rowmodel.Field{Logical: rowmodel.LogicalBytes, Length: 100000}, "longblob"},
		{rowmodel.Field{Logical: rowmodel.LogicalTimestamp, Resolution: 2}, "datetime(6)"},
		{rowmodel.Field{Logical: rowmodel.LogicalTimestamp, Resolution: 125}, "datetime(6)"},
		{rowmodel.Field{Logical: rowmodel.LogicalTime, Resolution: 500}, "time(4)"},
		{rowmodel.Field{Logical: rowmodel.LogicalTime, Resolution: 1000}, "time(3)"},
	} {
		if got := columnType(tc.field, false); got != tc.want {
			t.Errorf("%+v: got %s, want %s", tc.field, got, tc.want)
		}
	}
}

// The profile describes MySQL's bounds to the pipeline. It must not move any
// column the sink already materializes, or existing tables would drift.
func TestTypeProfileKeepsEveryColumnType(t *testing.T) {
	fields := []rowmodel.Field{
		{Name: "unbounded", Logical: rowmodel.LogicalDecimal, Nullable: true},
		{Name: "money", Logical: rowmodel.LogicalDecimal, Precision: 18, Scale: 4, Nullable: true},
		{Name: "widest", Logical: rowmodel.LogicalDecimal, Precision: 65, Scale: 30, Nullable: true},
	}
	for _, logical := range rowmodel.LogicalTypes {
		if logical != rowmodel.LogicalDecimal {
			fields = append(fields, rowmodel.Field{Name: string(logical), Logical: logical, Nullable: true})
		}
	}
	schema := rowmodel.Schema{Resource: "t", Fields: fields}
	plan, err := conform.Compile(schema, conform.Profile{}, typeProfile)
	if err != nil {
		t.Fatal(err)
	}
	for i, landed := range plan.Schema().Fields {
		if got, want := columnType(landed, false), columnType(fields[i], false); got != want {
			t.Errorf("%s: lands as %s, was %s", fields[i].Name, got, want)
		}
	}
}

func TestTypeProfileNarrowsADecimalMySQLCannotDeclare(t *testing.T) {
	schema := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{{Name: "wide", Logical: rowmodel.LogicalDecimal, Precision: 80, Scale: 40, Nullable: true}}}
	plan, err := conform.Compile(schema, conform.Profile{}, typeProfile)
	if err != nil {
		t.Fatal(err)
	}
	// Forty whole digits stay and the scale gives way.
	if got := columnType(plan.Schema().Fields[0], false); got != "decimal(65,25)" {
		t.Errorf("lands as %s, want decimal(65,25)", got)
	}
}
