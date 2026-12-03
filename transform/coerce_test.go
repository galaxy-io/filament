package transform

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

// compileEq compiles eq(v, lit) against a one-column schema of the given
// logical type. A literal that cannot widen to the column type is left
// alone by coerceLiterals, so check rejects the call and err is non-nil.
func compileEq(t *testing.T, logical rowmodel.LogicalType, lit any) (*Plan, rowmodel.Schema, error) {
	t.Helper()
	definition := &Definition{
		Version: 1,
		Resources: map[string]Resource{
			"items": {Steps: []Step{{Compute: map[string]Expr{
				"hit": {Fn: "eq", Args: []Expr{{Col: "v"}, {Lit: lit}}},
			}}}},
		},
	}
	schema := rowmodel.Schema{
		Resource: "items",
		Fields:   []rowmodel.Field{{Name: "v", Logical: logical}},
	}
	plan, err := Compile(definition, schema)
	return plan, schema, err
}

func wantRejected(t *testing.T, logical rowmodel.LogicalType, lit any) {
	t.Helper()
	_, _, err := compileEq(t, logical, lit)
	if err == nil {
		t.Fatalf("eq(%s col, %v) compiled, want rejection", logical, lit)
	}
	if !strings.Contains(err.Error(), "expects matching types") {
		t.Fatalf("eq(%s col, %v) error = %v, want a type mismatch", logical, lit, err)
	}
}

func wantAccepted(t *testing.T, logical rowmodel.LogicalType, lit any) {
	t.Helper()
	_, _, err := compileEq(t, logical, lit)
	if err != nil {
		t.Fatalf("eq(%s col, %v) rejected: %v, want it to compile", logical, lit, err)
	}
}

// TestCoerceIntLiteralToFloat is #840: an int64 literal widened to a float
// column must be rejected when the float cannot hold it exactly, instead
// of being rounded to a different number before the expression runs.
func TestCoerceIntLiteralToFloat(t *testing.T) {
	for _, lit := range []int64{
		0, 42, -42,
		1 << 53, -(1 << 53), // 2^53 is the largest consecutive integer float64 holds
		(1 << 53) + 2, -(1<<53 + 2), // even neighbours past it are still exact
		math.MinInt64, // -2^63 is a power of two, exact
	} {
		wantAccepted(t, rowmodel.LogicalFloat64, lit)
	}
	for _, lit := range []int64{
		(1 << 53) + 1, -(1<<53 + 1), // rounds to 2^53
		math.MaxInt64,
	} {
		wantRejected(t, rowmodel.LogicalFloat64, lit)
	}
	for _, lit := range []int64{
		0, 42, -42,
		1 << 24, -(1 << 24),
		(1 << 24) + 2,
		1 << 40, // a large power of two is exact in float32 too
	} {
		wantAccepted(t, rowmodel.LogicalFloat32, lit)
	}
	for _, lit := range []int64{
		(1 << 24) + 1, -(1<<24 + 1), // 16777217 rounds to 16777216
		(1 << 40) + 1,
		math.MaxInt64,
	} {
		wantRejected(t, rowmodel.LogicalFloat32, lit)
	}
}

// TestCoerceFloatLiteralToFloat32 is #841: a float64 literal widened to a
// float32 column must be rejected when float32 cannot hold it exactly,
// instead of rounding, or overflowing to an infinity the author never
// wrote.
func TestCoerceFloatLiteralToFloat32(t *testing.T) {
	for _, lit := range []float64{
		0, 1.5, -1.5,
		16777216,
		math.MaxFloat32,
		float64(math.Float32frombits(1)), // smallest float32 subnormal, exact
		math.Inf(1), math.Inf(-1),        // infinities exist in float32 unchanged
	} {
		wantAccepted(t, rowmodel.LogicalFloat32, lit)
	}
	for _, lit := range []float64{
		16777217, -16777217, // rounds to a neighbour
		1.0000000000000002, // rounds to 1
		1e40, -1e40,        // overflows to an infinity
		1e-320, // underflows away from what was written
	} {
		wantRejected(t, rowmodel.LogicalFloat32, lit)
	}
	// The same literals are at home in a float64 column.
	wantAccepted(t, rowmodel.LogicalFloat64, 1e40)
	wantAccepted(t, rowmodel.LogicalFloat64, 16777217.0)
}

// TestCoercedLiteralStillMatches applies an accepted widening end to end:
// the exact boundary literal 2^53 still compares equal to its own row.
func TestCoercedLiteralStillMatches(t *testing.T) {
	plan, _, err := compileEq(t, rowmodel.LogicalFloat64, int64(1<<53))
	if err != nil {
		t.Fatal(err)
	}
	fb := array.NewFloat64Builder(memory.DefaultAllocator)
	defer fb.Release()
	fb.Append(9007199254740992.0)
	fb.Append(9007199254740994.0)
	col := fb.NewArray()
	defer col.Release()
	rec := array.NewRecordBatch(
		arrow.NewSchema([]arrow.Field{{Name: "v", Type: arrow.PrimitiveTypes.Float64}}, nil),
		[]arrow.Array{col}, 2)
	defer rec.Release()
	out, err := plan.Apply(context.Background(), memory.DefaultAllocator, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	for i, f := range out.Schema().Fields() {
		if f.Name != "hit" {
			continue
		}
		res := out.Column(i).(*array.Boolean)
		if !res.Value(0) || res.Value(1) {
			t.Fatalf("hit = [%v %v], want [true false]", res.Value(0), res.Value(1))
		}
		return
	}
	t.Fatal("no hit column in output")
}
