package iceberg

import (
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

func unboundedDecimals(t *testing.T, values ...string) arrow.RecordBatch {
	t.Helper()
	b := array.NewStringBuilder(memory.DefaultAllocator)
	defer b.Release()
	b.AppendStringValues(values, nil)
	b.AppendNull()
	col := b.NewArray()
	defer col.Release()
	schema := arrow.NewSchema([]arrow.Field{{Name: "amt", Type: arrow.BinaryTypes.String, Nullable: true}}, nil)
	rows := array.NewRecordBatch(schema, []arrow.Array{col}, int64(col.Len()))
	t.Cleanup(rows.Release)
	return rows
}

func decimalTarget(nullable bool) *arrow.Schema {
	typ := &arrow.Decimal128Type{Precision: defaultDecimalPrec, Scale: defaultDecimalScale}
	return arrow.NewSchema([]arrow.Field{{Name: "amt", Type: typ, Nullable: nullable}}, nil)
}

func TestConformNonFiniteDecimalsLandAsNull(t *testing.T) {
	specials := []string{"NaN", "Infinity", "-Infinity", "nan", "+inf"}
	out, err := conform(unboundedDecimals(t, append([]string{"1.5"}, specials...)...), decimalTarget(true))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	col := out.Column(0).(*array.Decimal128)
	if got := col.Value(0).ToString(defaultDecimalScale); col.IsNull(0) || got != "1.500000000" {
		t.Errorf("finite value = %s, want 1.500000000", got)
	}
	for i, v := range specials {
		if !col.IsNull(i + 1) {
			t.Errorf("%s = %s, want null", v, col.ValueStr(i+1))
		}
	}
	if last := col.Len() - 1; !col.IsNull(last) {
		t.Errorf("null = %s, want null", col.ValueStr(last))
	}
}

func TestConformRejectsNonFiniteInRequiredDecimal(t *testing.T) {
	for _, v := range []string{"NaN", "Infinity", "-Infinity"} {
		_, err := conform(unboundedDecimals(t, "1.5", v), decimalTarget(false))
		want := `column "amt": required column cannot hold ` + v
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want it to contain %q", v, err, want)
		}
	}
}

func TestConformStillRejectsUnreadableDecimal(t *testing.T) {
	for _, v := range []string{"abc", "1" + strings.Repeat("0", 30)} {
		if _, err := conform(unboundedDecimals(t, v), decimalTarget(true)); err == nil || !strings.Contains(err.Error(), "has no decimal(38,9) form") {
			t.Errorf("%s: error = %v, want no decimal(38,9) form", v, err)
		}
	}
}
