// Package sqlfold resolves partial CDC mutations in the destination's SQL
// dialect. Key equality, including collations, stays with the destination.
package sqlfold

import (
	"errors"
	"fmt"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// ErrBase signals that a partial update has no unique surviving predecessor.
var ErrBase = errors.New("partial update has a missing or ambiguous predecessor or follows a delete without a replacement; resync the resource")

// AppendMask writes a staging-only string, one character per input column. A 1
// inherits the field. A 0 assigns it, including an explicit SQL NULL.
func AppendMask(dst []byte, b *arrowbatch.Batch, row int) []byte {
	for i := range int(b.Rows().NumCols()) {
		if b.IsUnchanged(row, i) {
			dst = append(dst, '1')
		} else {
			dst = append(dst, '0')
		}
	}
	return dst
}

// MaskArray uses the empty string for complete batches in a mixed stage.
func MaskArray(b *arrowbatch.Batch) arrow.Array {
	builder := array.NewStringBuilder(memory.DefaultAllocator)
	defer builder.Release()
	var buf []byte
	for i := range b.NumRows() {
		if !b.HasPartialUpdates() {
			builder.Append("")
			continue
		}
		buf = AppendMask(buf[:0], b, i)
		builder.Append(string(buf))
	}
	return builder.NewArray()
}

// Fields is the union of inherited columns, including across batches in a
// single publication. Only those columns need a window for their assignments.
type Fields map[int]bool

// Add includes every column inherited by at least one row in b.
func (f *Fields) Add(b *arrowbatch.Batch) {
	if !b.HasPartialUpdates() {
		return
	}
	if *f == nil {
		*f = Fields{}
	}
	for i := range int(b.Rows().NumCols()) {
		if b.Unchanged().HasColumn(i) {
			(*f)[i] = true
		}
	}
}

// Plan takes quoted identifiers in input order. Stage and Target may use
// different names. Value converts a staged value to the target type.
// TargetValue converts an inherited target value to the staged type, for
// destinations whose type cannot be matched against the staged type in
// the resolution CASE.
type Plan struct {
	Stage, Target, Op, Ord, Mask string
	Columns, Destination, Keys   []string
	Value                        func(int, string) string
	TargetValue                  func(int, string) string
	Fields                       Fields
	BigQuery                     bool
}

// Query returns one row per key plus a validation flag in the mask column.
// Materialize and check this result before changing the destination, in the
// same transaction. Ranking present values ahead of omitted values keeps an
// explicit NULL. The latest delete invalidates all preceding assignments.
func (p Plan) Query() string {
	dst := p.Destination
	if dst == nil {
		dst = p.Columns
	}
	keys := make([]string, len(p.Keys))
	joins := make([]string, len(keys))
	var first string
	for k, key := range p.Keys {
		keys[k] = "s." + key
		for i, c := range p.Columns {
			if c == key {
				joins[k] = fmt.Sprintf("f.v%d = t.%s", i, dst[i])
				if k == 0 {
					first = "t." + dst[i]
				}
			}
		}
	}
	partition := "PARTITION BY " + strings.Join(keys, ", ")
	ord, op := "s."+p.Ord, "s."+p.Op
	del := fmt.Sprint(rowmodel.OpDelete)
	ranked := []string{
		op + " AS mutation_op", ord + " AS mutation_ord",
		"ROW_NUMBER() OVER (" + partition + " ORDER BY " + ord + " DESC) AS mutation_rank",
		"MAX(CASE WHEN " + op + " = " + del + " THEN " + ord + " ELSE -1 END) OVER (" + partition + ") AS deleted_at",
	}
	output := make([]string, 0, len(p.Columns)+3)
	invalid := make([]string, 0, len(p.Fields)*2+1)
	substring := "SUBSTRING"
	if p.BigQuery {
		substring = "SUBSTR"
	}
	for i, c := range p.Columns {
		name := fmt.Sprintf("v%d", i)
		value := "s." + c
		result := "f." + name
		if p.Fields[i] {
			absent := fmt.Sprintf("%s(s.%s, %d, 1) = '1'", substring, p.Mask, i+1)
			value = "FIRST_VALUE(" + value + ") OVER (" + partition + " ORDER BY CASE WHEN " + absent + " THEN 1 ELSE 0 END, " + ord + " DESC ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)"
			ranked = append(ranked, "MAX(CASE WHEN "+absent+" THEN -1 ELSE "+ord+" END) OVER ("+partition+") AS a"+name)
			at := "f.a" + name
			inherited := "t." + dst[i]
			if p.TargetValue != nil {
				inherited = p.TargetValue(i, inherited)
			}
			result = "CASE WHEN " + at + " < 0 THEN " + inherited + " ELSE " + result + " END"
			invalid = append(invalid, "("+at+" < 0 AND "+first+" IS NULL)", "(f.deleted_at >= 0 AND "+at+" <= f.deleted_at)")
		}
		// Convert the selected value once. Redshift stages JSON as text
		// and FIRST_VALUE needs the primitive representation, not SUPER.
		if p.Value != nil {
			value = p.Value(i, value)
		}
		ranked = append(ranked, value+" AS "+name)
		output = append(output, result+" AS "+c)
	}
	invalid = append(invalid, "COUNT(*) OVER (PARTITION BY f.mutation_ord) > 1")
	output = append(output, "f.mutation_op AS "+p.Op, "f.mutation_ord AS "+p.Ord,
		"CASE WHEN f.mutation_op <> "+del+" AND ("+strings.Join(invalid, " OR ")+") THEN 1 ELSE 0 END AS "+p.Mask)
	return "SELECT " + strings.Join(output, ", ") + " FROM (SELECT " + strings.Join(ranked, ", ") + " FROM " + p.Stage + " AS s) AS f LEFT JOIN " + p.Target + " AS t ON " + strings.Join(joins, " AND ") + " WHERE f.mutation_rank = 1"
}

// Check returns SQL to count unresolved rows in the materialized fold.
func (p Plan) Check(fold string) string {
	return "SELECT COUNT(*) FROM " + fold + " WHERE " + p.Mask + " <> 0"
}

// MaskName reserves a private staging identifier even for user schemas
// containing Filament's preferred name.
func MaskName(fields []rowmodel.Field) string {
	used := map[string]bool{}
	for _, f := range fields {
		used[strings.ToLower(f.Name)] = true
	}
	name := "_filament_inherit"
	for used[name] {
		name += "_"
	}
	return name
}

// BatchMaskName reserves a staging identifier from the actual Arrow schema.
func BatchMaskName(b *arrowbatch.Batch) string {
	fields := make([]rowmodel.Field, b.Rows().NumCols())
	for i, f := range b.Rows().Schema().Fields() {
		fields[i].Name = f.Name
	}
	return MaskName(fields)
}

// Record appends the operation, ordinal and optional inheritance mask for a
// single-batch Parquet stage. Ordinals start at zero. Callers combining batches
// in one stage must assign their own ordinals across the entire stage.
func Record(batch *arrowbatch.Batch, op, ord, mask string) arrow.RecordBatch {
	n := batch.NumRows()
	operationBuilder := array.NewInt16Builder(memory.DefaultAllocator)
	defer operationBuilder.Release()
	ordinalBuilder := array.NewInt64Builder(memory.DefaultAllocator)
	defer ordinalBuilder.Release()
	operationBuilder.Reserve(n)
	ordinalBuilder.Reserve(n)
	for i := range n {
		operationBuilder.Append(int16(batch.Op(i)))
		ordinalBuilder.Append(int64(i))
	}
	operations := operationBuilder.NewArray()
	defer operations.Release()
	ordinals := ordinalBuilder.NewArray()
	defer ordinals.Release()

	base := batch.Rows()
	fields := append(base.Schema().Fields(),
		arrow.Field{Name: op, Type: arrow.PrimitiveTypes.Int16},
		arrow.Field{Name: ord, Type: arrow.PrimitiveTypes.Int64},
	)
	metadata := base.Schema().Metadata()

	columns := append(append([]arrow.Array(nil), base.Columns()...), operations, ordinals)
	if mask != "" {
		inherited := MaskArray(batch)
		defer inherited.Release()
		fields = append(fields, arrow.Field{Name: mask, Type: arrow.BinaryTypes.String})
		columns = append(columns, inherited)
	}
	return array.NewRecordBatch(arrow.NewSchema(fields, &metadata), columns, int64(n))
}
