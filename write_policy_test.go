package filament

import (
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
)

func keyBatch(t testing.TB, typ arrow.DataType, appendKeys func(array.Builder)) *arrowbatch.Batch {
	t.Helper()
	schema := arrow.NewSchema([]arrow.Field{{Name: "id", Type: typ, Nullable: true}}, nil)
	rb := array.NewRecordBuilder(memory.NewGoAllocator(), schema)
	defer rb.Release()
	appendKeys(rb.Field(0))
	b := arrowbatch.NewBatch(rb.NewRecordBatch(), arrowbatch.Operations{})
	b.Resource = "r"
	return b
}

func TestValidateBatchKeys(t *testing.T) {
	policy := WritePolicyForIngestion(IngestionFullUpsert)
	policy.Keys = []string{"id"}
	for _, tc := range []struct {
		name string
		typ  arrow.DataType
		keys func(array.Builder)
		want string
	}{
		{"int keys, zero included", arrow.PrimitiveTypes.Int64, func(b array.Builder) { b.(*array.Int64Builder).AppendValues([]int64{0, 1, -1}, nil) }, ""},
		{"string keys", arrow.BinaryTypes.String, func(b array.Builder) { b.(*array.StringBuilder).AppendValues([]string{"a", " b "}, nil) }, ""},
		{"empty string key", arrow.BinaryTypes.String, func(b array.Builder) { b.(*array.StringBuilder).AppendValues([]string{"a", ""}, nil) }, "empty primary key \"id\" at row 1"},
		{"whitespace string key", arrow.BinaryTypes.String, func(b array.Builder) { b.(*array.StringBuilder).AppendValues([]string{" \t"}, nil) }, "empty primary key \"id\" at row 0"},
		{"large string key", arrow.BinaryTypes.LargeString, func(b array.Builder) { b.(*array.LargeStringBuilder).AppendValues([]string{"x", " "}, nil) }, "at row 1"},
		{"binary keys", arrow.BinaryTypes.Binary, func(b array.Builder) { b.(*array.BinaryBuilder).AppendValues([][]byte{{0}, {' '}}, nil) }, ""},
		{"empty binary key", arrow.BinaryTypes.Binary, func(b array.Builder) { b.(*array.BinaryBuilder).AppendValues([][]byte{{1}, {}}, nil) }, "at row 1"},
		{"null key", arrow.PrimitiveTypes.Int64, func(b array.Builder) { b.(*array.Int64Builder).AppendNull() }, "null primary key"},
		{"timestamp keys", &arrow.TimestampType{Unit: arrow.Microsecond}, func(b array.Builder) { b.(*array.TimestampBuilder).AppendValues([]arrow.Timestamp{0}, nil) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := keyBatch(t, tc.typ, tc.keys)
			defer b.Release()
			err := policy.ValidateBatch("r", b)
			if tc.want == "" && err != nil {
				t.Fatalf("ValidateBatch = %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("ValidateBatch = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestValidateBatchKeysDoNotAllocate(t *testing.T) {
	policy := WritePolicyForIngestion(IngestionFullUpsert)
	policy.Keys = []string{"id"}
	ints := keyBatch(t, arrow.PrimitiveTypes.Int64, func(b array.Builder) {
		for i := range 1000 {
			b.(*array.Int64Builder).Append(int64(i))
		}
	})
	defer ints.Release()
	strs := keyBatch(t, arrow.BinaryTypes.String, func(b array.Builder) {
		for range 1000 {
			b.(*array.StringBuilder).Append("key")
		}
	})
	defer strs.Release()
	for _, b := range []*arrowbatch.Batch{ints, strs} {
		// FieldIndices allocates a small slice per key; nothing scales with rows.
		if n := testing.AllocsPerRun(10, func() { _ = policy.ValidateBatch("r", b) }); n > 4 {
			t.Fatalf("ValidateBatch over 1000 rows allocates %v times", n)
		}
	}
}
