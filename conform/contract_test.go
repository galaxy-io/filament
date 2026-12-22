package conform_test

import (
	"errors"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/internal/sqlfold/sqlfoldtest"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestMergeInheritedRequiredField(t *testing.T) {
	mem := checked(t)
	schema := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64}, nullable("v", rowmodel.LogicalInt16),
	}}
	b := sqlfoldtest.Patch(t, schema)
	live := schema.Clone()
	live.Fields[1].Nullable = false
	live.Fields[1].Logical = rowmodel.LogicalInt32
	dst := profile(rowmodel.LogicalInt16, conform.LandsAs{Logical: rowmodel.LogicalInt32})
	plan, err := conform.Compile(schema, conform.Profile{}, dst, conform.WithDestination(live))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.ApplyMerge(mem, b.Rows(), b.Operations()); !errors.Is(err, conform.ErrViolation) {
		t.Fatalf("explicit null accepted: %v", err)
	}
	rows, changes, err := plan.ApplyMergeBatch(mem, b)
	if err != nil {
		t.Fatal(err)
	}
	out := b.WithRows(rows)
	defer out.Release()
	if !out.IsUnchanged(0, 1) || rows.Column(1).DataType().ID() != arrow.INT32 || len(changes) != 0 {
		t.Fatalf("inherited value lost during widening: %v, %v", rows, changes)
	}
}

func TestMergeDeletePlaceholders(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem, column{nullable("v", rowmodel.LogicalString), []any{nil, "ok"}})
	live := schema.Clone()
	live.Fields[0].Nullable = false
	ops := arrowbatch.NewOperations([]rowmodel.Operation{rowmodel.OpDelete, rowmodel.OpInsert})
	for _, key := range []bool{false, true} {
		if key {
			live.PrimaryKey = []string{"v"}
		}
		plan, err := conform.Compile(schema, conform.Profile{}, conform.Profile{}, conform.WithDestination(live))
		if err != nil {
			t.Fatal(err)
		}
		out, changes, err := plan.ApplyMerge(mem, rec, ops)
		if out != nil {
			out.Release()
		}
		if key {
			if !errors.Is(err, conform.ErrViolation) {
				t.Fatalf("null key accepted: %v", err)
			}
			continue
		}
		if err != nil || len(changes) != 0 {
			t.Fatalf("delete placeholder: %v, %v", changes, err)
		}
		if _, _, err := plan.ApplyMerge(mem, rec, arrowbatch.NewOperations([]rowmodel.Operation{rowmodel.OpInsert, rowmodel.OpDelete})); !errors.Is(err, conform.ErrViolation) {
			t.Fatalf("null insert accepted: %v", err)
		}
	}
}

func TestCompiledFlagMapping(t *testing.T) {
	source := rowmodel.Schema{Fields: []rowmodel.Field{nullable("raw_id", rowmodel.LogicalString), nullable("gone", rowmodel.LogicalString)}}
	output := rowmodel.Schema{Fields: []rowmodel.Field{nullable("id", rowmodel.LogicalString)}, PrimaryKey: []string{"id"}}
	names := map[string]string{"raw_id": "id", "gone": ""}
	plan, err := conform.Compile(output, conform.Profile{}, conform.Profile{}, conform.WithSourceSchema(source),
		conform.WithOutputColumn(func(name string) string { return names[name] }))
	if err != nil {
		t.Fatal(err)
	}
	names["raw_id"], names["gone"] = "", "id"
	flag := []conform.ColumnAlteration{{Column: "raw_id", Alteration: conform.Alteration{Rule: conform.RuleTextLength, Action: conform.ActionNull, Values: 1}}}
	var v *conform.ViolationError
	if err := plan.Admit(flag); !errors.As(err, &v) || v.Column != "id" || v.Cause != conform.CauseKey {
		t.Errorf("lost destination key: %v", err)
	}
	flag[0].Column = "gone"
	if err := plan.Admit(flag); err != nil {
		t.Errorf("dropped column: %v", err)
	}
}

func TestLiveWidthsWithoutProfile(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem, column{nullable("s", rowmodel.LogicalString), []any{"äbc"}},
		column{nullable("b", rowmodel.LogicalBytes), []any{[]byte("abc")}})
	live := schema.Clone()
	live.Fields[0].Length, live.Fields[1].Length = 2, 2
	plan, err := conform.Compile(schema, conform.Profile{}, conform.Profile{}, conform.WithDestination(live))
	if err != nil {
		t.Fatal(err)
	}
	out, changes := apply(t, mem, plan, rec)
	if out.Column(0).ValueStr(0) != "äb" || !out.Column(1).IsNull(0) || changes["s/text.length"] != 1 || changes["b/binary.length"] != 1 {
		t.Fatalf("live widths ignored: %v", changes)
	}
	from := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalString: {conform.Text{MaxChars: 2}}, rowmodel.LogicalBytes: {conform.Binary{MaxBytes: 2}},
	}}
	plan, err = conform.Compile(schema, from, conform.Profile{}, conform.WithDestination(live))
	if err != nil {
		t.Fatal(err)
	}
	_, fit := record(t, mem, column{schema.Fields[0], []any{"äb"}}, column{schema.Fields[1], []any{[]byte("ab")}})
	out, changes = apply(t, mem, plan, fit)
	if len(changes) != 0 || out.Column(0) != fit.Column(0) || out.Column(1) != fit.Column(1) {
		t.Fatal("copied a bounded input")
	}
}

func TestTextCoefficientLimit(t *testing.T) {
	mem := checked(t)
	f := nullable("amount", rowmodel.LogicalDecimal)
	f.Precision, f.Scale = 19, -2
	dst := profile(f.Logical, conform.Decimal{ExtendedScale: true, Int64At19: true})
	live := rowmodel.Schema{Fields: []rowmodel.Field{f}}
	for _, shape := range []struct {
		precision, scale int
		text             bool
	}{
		{21, 0, false}, {19, -2, true}, {0, 0, true},
	} {
		f.Precision, f.Scale, f.DecimalAsText = shape.precision, shape.scale, shape.text
		schema, rec := record(t, mem, column{f, []any{"922337203685477580700", "922337203685477580800", "-922337203685477580800", "-922337203685477580900"}})
		plan, err := conform.Compile(schema, dst, dst, conform.WithDestination(live))
		if err != nil {
			t.Fatal(err)
		}
		out, changes := apply(t, mem, plan, rec)
		equal(t, text(out.Column(0)), []string{"922337203685477580700", "", "-922337203685477580800", ""})
		if changes["amount/decimal.overflow"] != 2 {
			t.Errorf("shape %+v: %v", shape, changes)
		}
	}
}

func TestCanonicalUUID(t *testing.T) {
	mem := checked(t)
	const id = "550e8400-e29b-41d4-a716-446655440000"
	schema, rec := record(t, mem, column{nullable("id", rowmodel.LogicalUUID), []any{id, "urn:uuid:" + id, "{" + id + "}", "550e8400e29b41d4a716446655440000", nil}})
	plan, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalUUID, conform.UUID{}), conform.WithMode(conform.Enforce))
	if err != nil {
		t.Fatal(err)
	}
	out, changes := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{id, id, id, id, ""})
	if len(changes) != 0 {
		t.Fatalf("counted lossless UUID conversion: %v", changes)
	}
	_, mixed := record(t, mem, column{schema.Fields[0], []any{"bad", nil, "urn:uuid:" + id, "!" + id + "!"}})
	plan, err = conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalUUID, conform.UUID{}))
	if err != nil {
		t.Fatal(err)
	}
	out, changes = apply(t, mem, plan, mixed)
	equal(t, text(out.Column(0)), []string{"", "", id, ""})
	if changes["id/uuid.invalid"] != 2 {
		t.Fatalf("invalid UUID count: %v", changes)
	}
}

func TestSharedStorageRequiresWidening(t *testing.T) {
	schema := rowmodel.Schema{Fields: []rowmodel.Field{nullable("id", rowmodel.LogicalString)}}
	_, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalString, conform.LandsAs{Logical: rowmodel.LogicalUUID}))
	if err == nil {
		t.Fatal("string cannot land as UUID without validation")
	}
}

func TestStorageResolution(t *testing.T) {
	mem := checked(t)
	for _, tc := range []struct {
		logical rowmodel.LogicalType
		typ     arrow.DataType
		micros  int
		in, out int64
		reject  bool
	}{
		{rowmodel.LogicalTimestamp, &arrow.TimestampType{Unit: arrow.Millisecond}, 1000, 1234, 1234, false},
		{rowmodel.LogicalTimestamp, &arrow.TimestampType{Unit: arrow.Second}, 1, 1234, 1234, false},
		{rowmodel.LogicalTimestamp, &arrow.TimestampType{Unit: arrow.Millisecond}, 1, 1234, 1234, false},
		{rowmodel.LogicalTimestamp, &arrow.TimestampType{Unit: arrow.Millisecond}, 400, 1234, 0, true},
		{rowmodel.LogicalTimestamp, &arrow.TimestampType{Unit: arrow.Nanosecond}, 1000, -1, -1000000, false},
		{rowmodel.LogicalTime, &arrow.Time64Type{Unit: arrow.Nanosecond}, 1000, 1234567, 1000000, false},
		{rowmodel.LogicalTime, &arrow.Time64Type{Unit: arrow.Nanosecond}, 1, 1234, 1000, false},
	} {
		b := array.NewRecordBuilder(mem, arrow.NewSchema([]arrow.Field{{Name: "v", Type: tc.typ}}, nil))
		switch col := b.Field(0).(type) {
		case *array.TimestampBuilder:
			col.Append(arrow.Timestamp(tc.in))
		case *array.Time64Builder:
			col.Append(arrow.Time64(tc.in))
		}
		rec := b.NewRecordBatch()
		b.Release()
		t.Cleanup(rec.Release)
		schema := rowmodel.Schema{Fields: []rowmodel.Field{nullable("v", tc.logical)}}
		plan, err := conform.Compile(schema, conform.Profile{}, profile(tc.logical, conform.Resolution{Micros: tc.micros}))
		if err != nil {
			t.Fatal(err)
		}
		out, changes, err := plan.Apply(mem, rec)
		if out != nil {
			t.Cleanup(out.Release)
		}
		if tc.reject {
			if err == nil {
				t.Error("accepted a fractional storage tick")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		var got int64
		if tc.in == tc.out && out.Column(0) != rec.Column(0) {
			t.Errorf("copied aligned %s input", tc.typ)
		}
		switch col := out.Column(0).(type) {
		case *array.Timestamp:
			got = int64(col.Value(0))
		case *array.Time64:
			got = int64(col.Value(0))
		}
		if got != tc.out || !arrow.TypeEqual(out.Schema().Field(0).Type, tc.typ) || (len(changes) > 0) != (tc.in != tc.out) {
			t.Errorf("%+v: got %d, changes %v", tc, got, changes)
		}
	}
}
