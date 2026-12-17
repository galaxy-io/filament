package mysql

import (
	"testing"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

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
