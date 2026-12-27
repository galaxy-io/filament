// Package conformtest holds the checks every connector's type profile shares.
package conformtest

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// Fields is one nullable column of every logical type, with the decimal at
// each size that travels differently: no declared precision, one that fits
// decimal128, the widest that does, and one past it.
func Fields() []rowmodel.Field {
	fields := []rowmodel.Field{
		{Name: "unbounded", Logical: rowmodel.LogicalDecimal, Nullable: true},
		{Name: "money", Logical: rowmodel.LogicalDecimal, Precision: 18, Scale: 4, Nullable: true},
		{Name: "widest128", Logical: rowmodel.LogicalDecimal, Precision: 38, Scale: 10, Nullable: true},
		{Name: "wide", Logical: rowmodel.LogicalDecimal, Precision: 50, Scale: 10, Nullable: true},
	}
	for _, logical := range rowmodel.LogicalTypes {
		if logical != rowmodel.LogicalDecimal {
			fields = append(fields, rowmodel.Field{Name: string(logical), Logical: logical, Nullable: true})
		}
	}
	return fields
}

// KeepsColumnTypes fails when fitting Fields to profile changes the column a
// sink creates for any of them. A profile describes what the sink's columns
// hold. One that moved a column would make existing tables drift. except
// names the fields the profile is meant to move.
func KeepsColumnTypes(t *testing.T, profile conform.Profile, columnType func(rowmodel.Field) string, except ...string) {
	t.Helper()
	if !profile.Declared() {
		t.Fatal("the profile declares nothing")
	}
	skip := make(map[string]bool, len(except))
	for _, name := range except {
		skip[name] = true
	}
	fields := Fields()
	plan, err := conform.Compile(rowmodel.Schema{Resource: "t", Fields: fields}, conform.Profile{}, profile)
	if err != nil {
		t.Fatal(err)
	}
	for i, landed := range plan.Schema().Fields {
		if skip[fields[i].Name] {
			continue
		}
		if got, want := columnType(landed), columnType(fields[i]); got != want {
			t.Errorf("%s: lands as %s, was %s", fields[i].Name, got, want)
		}
	}
}

// Declares fails unless profile bounds every type whose values a destination
// can refuse: decimals, floats, dates and timestamps.
func Declares(t *testing.T, profile conform.Profile) {
	t.Helper()
	for _, logical := range []rowmodel.LogicalType{
		rowmodel.LogicalDecimal, rowmodel.LogicalFloat32, rowmodel.LogicalFloat64,
		rowmodel.LogicalDate, rowmodel.LogicalTimestamp, rowmodel.LogicalTimestampTZ,
	} {
		if err := checkBound(profile, logical); err != nil {
			t.Errorf("%s: %v", logical, err)
		}
	}
}

// Let the planner follow lossless type changes before checking the value
// domain. A resolution or storage width alone cannot bound that domain.
func checkBound(profile conform.Profile, logical rowmodel.LogicalType) error {
	f := rowmodel.Field{Name: "v", Logical: logical, Nullable: true}
	if logical == rowmodel.LogicalDecimal {
		f.Precision = 1
	}
	plan, err := conform.Compile(rowmodel.Schema{Fields: []rowmodel.Field{f}}, conform.Profile{}, profile)
	if err != nil {
		return err
	}
	landed := plan.Schema().Fields[0].Logical
	var want conform.Kind
	switch landed {
	case rowmodel.LogicalDecimal:
		want = conform.KindDecimal
	case rowmodel.LogicalFloat32, rowmodel.LogicalFloat64:
		want = conform.KindFloat
	case rowmodel.LogicalDate, rowmodel.LogicalTimestamp, rowmodel.LogicalTimestampTZ:
		want = conform.KindTemporal
	default:
		return fmt.Errorf("unexpected storage type %q", landed)
	}
	for _, bound := range profile.Types[landed] {
		if bound.Kind() == want {
			return nil
		}
	}
	return fmt.Errorf("missing %q constraint on %q", want, landed)
}

// LiveDecimal verifies a real catalog entry and its rounding plan without
// submitting a write to the warehouse. The fixture has a nullable amount
// decimal(10,2) column.
func LiveDecimal(t *testing.T, live conform.Destination, profile conform.Profile) {
	t.Helper()
	idx := slices.IndexFunc(live.Fields, func(f rowmodel.Field) bool { return strings.EqualFold(f.Name, "amount") })
	if idx < 0 {
		t.Fatal("missing decimal fixture column amount")
	}
	f := live.Fields[idx]
	if f.Logical != rowmodel.LogicalDecimal || f.Precision != 10 || f.Scale != 2 || !f.Nullable {
		t.Fatalf("unexpected amount metadata: %+v", f)
	}
	model := rowmodel.Schema{Resource: live.Resource, Fields: []rowmodel.Field{{Name: f.Name, Logical: rowmodel.LogicalDecimal, Nullable: true}}}
	plan, err := conform.Compile(model, conform.Profile{}, profile, conform.WithColumns(live))
	if err != nil {
		t.Fatal(err)
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(model))
	defer b.Release()
	col := b.Field(0).(*array.StringBuilder)
	col.Append("1.235")
	col.Append("100000000")
	rec := b.NewRecordBatch()
	defer rec.Release()
	out, changed, err := plan.Apply(nil, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if len(changed) != 2 || out.Column(0).ValueStr(0) != "1.24" || !out.Column(0).IsNull(1) {
		t.Fatalf("unexpected changes: %+v", changed)
	}
}
