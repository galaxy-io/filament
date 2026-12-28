package mysql

import (
	"strconv"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestLiveUnsignedBigint(t *testing.T) {
	f := rowmodel.Field{Name: "n", Native: "bigint unsigned", Logical: rowmodel.LogicalDecimal, Precision: 20, Nullable: true}
	model := rowmodel.Schema{Fields: []rowmodel.Field{f}}
	var live conform.Destination
	if err := addLiveColumn(&live, f); err != nil {
		t.Fatal(err)
	}
	plan, err := conform.Compile(model, conform.Profile{}, flavorMySQL.typeProfile(), conform.WithColumns(live))
	if err != nil {
		t.Fatal(err)
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(model))
	defer b.Release()
	maximum := decimal128.New(0, ^uint64(0))
	b.Field(0).(*array.Decimal128Builder).AppendValues([]decimal128.Num{maximum, decimal128.New(1, 0), decimal128.FromI64(-1)}, nil)
	rec := b.NewRecordBatch()
	defer rec.Release()
	out, changes, err := plan.Apply(nil, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	col := out.Column(0).(*array.Decimal128)
	if col.IsNull(0) || col.Value(0) != maximum || !col.IsNull(1) || !col.IsNull(2) || len(changes) != 1 || changes[0].Values != 2 || changes[0].Rule != conform.RuleIntegerRange {
		t.Fatal(col, changes)
	}
}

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
		got := rowLayout{16384, "Dynamic"}.columnTypes(flavorMySQL, model, false)
		checked, err := physicalSchema(flavorMySQL, "wide", model, got)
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

func TestInlineRowBudget(t *testing.T) {
	for _, tc := range []struct {
		logical rowmodel.LogicalType
		length  int
		want    string
	}{{rowmodel.LogicalBytes, 200, "longblob"}, {rowmodel.LogicalString, 50, "longtext"}} {
		model := rowmodel.Schema{PrimaryKey: []string{"c0"}}
		for i := range 50 {
			model.Fields = append(model.Fields, rowmodel.Field{Name: "c" + strconv.Itoa(i), Logical: tc.logical, Length: tc.length})
		}
		for _, pageSize := range []int{4096, 8192, 16384, 32768} {
			got := rowLayout{pageSize, "Dynamic"}.columnTypes(flavorMySQL, model, false)
			if got[0] != columnType(model.Fields[0]) || (got[1] == tc.want) != (pageSize < 32768) {
				t.Fatal(pageSize, got)
			}
		}
	}
	model := rowmodel.Schema{}
	for range 16 {
		model.Fields = append(model.Fields, rowmodel.Field{Logical: rowmodel.LogicalBytes, Length: 600})
	}
	if (rowLayout{16384, "Compact"}).columnTypes(flavorMySQL, model, false)[0] != "longblob" || (rowLayout{16384, "Dynamic"}).columnTypes(flavorMySQL, model, false)[0] != "varbinary(600)" {
		t.Fatal("expected row format to affect spill budget")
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
		if got := columnType(tc.field); got != tc.want {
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
	plan, err := conform.Compile(schema, conform.Profile{}, flavorMySQL.typeProfile())
	if err != nil {
		t.Fatal(err)
	}
	for i, landed := range plan.Schema().Fields {
		if got, want := columnType(landed), columnType(fields[i]); got != want {
			t.Errorf("%s: lands as %s, was %s", fields[i].Name, got, want)
		}
	}
}

func TestTypeProfileNarrowsADecimalMySQLCannotDeclare(t *testing.T) {
	schema := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{{Name: "wide", Logical: rowmodel.LogicalDecimal, Precision: 80, Scale: 40, Nullable: true}}}
	plan, err := conform.Compile(schema, conform.Profile{}, flavorMySQL.typeProfile())
	if err != nil {
		t.Fatal(err)
	}
	// Forty whole digits stay and the scale gives way.
	if got := columnType(plan.Schema().Fields[0]); got != "decimal(65,25)" {
		t.Errorf("lands as %s, want decimal(65,25)", got)
	}
}

func TestWideNativeDecimal(t *testing.T) {
	for _, native := range []string{"decimal(50,2)", "decimal(50,2) unsigned"} {
		t.Run(native, func(t *testing.T) {
			model := rowmodel.Schema{Engine: flavorMySQL.name(), Fields: []rowmodel.Field{{Name: "amount", Logical: rowmodel.LogicalDecimal, Native: native, Nullable: true}}}
			plan, err := conform.Compile(model, conform.Profile{}, flavorMySQL.typeProfile())
			if err != nil {
				t.Fatal(err)
			}
			if got := columnType(plan.Schema().Fields[0]); got != native {
				t.Fatal(got)
			}
			const value = "1234567890123456789012345678901234567890.12"
			b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(model))
			defer b.Release()
			b.Field(0).(*array.StringBuilder).Append(value)
			rec := b.NewRecordBatch()
			defer rec.Release()
			out, changes, err := plan.Apply(nil, rec)
			if err != nil {
				t.Fatal(err)
			}
			defer out.Release()
			if col := out.Column(0).(*array.String); col.IsNull(0) || col.Value(0) != value || len(changes) != 0 {
				t.Fatal(col, changes)
			}
		})
	}
}

func TestDecimalSignednessWithLiveColumn(t *testing.T) {
	for _, source := range []struct {
		native    string
		precision int
	}{
		{"decimal(12,2)", 12},
		{"decimal(12,2) unsigned", 12},
		{"decimal(50,2)", 0},
		{"decimal(50,2) unsigned", 0},
		{"numeric(12,2)", 12},
		{"", 0},
	} {
		for _, target := range []string{"decimal(12,2)", "decimal(12,2) unsigned"} {
			t.Run(source.native+" to "+target, func(t *testing.T) {
				f := rowmodel.Field{Name: "amount", Logical: rowmodel.LogicalDecimal, Native: source.native, Precision: source.precision}
				if source.precision > 0 {
					f.Scale = 2
				}
				var live conform.Destination
				if err := addLiveColumn(&live, rowmodel.Field{Name: f.Name, Native: target}); err != nil {
					t.Fatal(err)
				}
				plan, err := conform.Compile(rowmodel.Schema{Fields: []rowmodel.Field{f}}, conform.Profile{}, flavorMySQL.typeProfile(), conform.WithColumns(live))
				if err != nil {
					t.Fatal(err)
				}
				want := "decimal(12,2)"
				if source.native == "decimal(12,2) unsigned" || source.native == "decimal(50,2) unsigned" {
					want = target
				}
				if got := columnType(plan.Schema().Fields[0]); got != want {
					t.Fatalf("planned %s, want %s", got, want)
				}
			})
		}
	}
}
