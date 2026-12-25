package delta

// Every per-type behaviour of the sink, in one place: the Delta type a new
// column gets, the Arrow type a Delta column is written as, and how a batch's
// columns conform to a table's.

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	conformance "github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/delta/internal/deltalog"
	"github.com/galaxy-io/filament/internal/arrowtext"
	"github.com/galaxy-io/filament/rowmodel"
)

// An unbounded decimal has no declared precision, and Delta requires one, so
// it lands as decimal(38,9) and its text is parsed to that scale.
const (
	maxDecimalPrecision = 38
	defaultDecimalScale = 9
)

// typeProfile is what Delta's types hold. The pipeline fits batches and
// schemas to it before the sink sees them: a decimal has at most 38 digits
// and a declared precision, and a float keeps NaN and the infinities. A date
// or timestamp is a count from the epoch (days, microseconds) with no
// calendar bound, so the infinity sentinels land as the extreme values they
// travel as. A string is valid UTF-8. Delta has no time, uuid or json type,
// so those and arrays land as their text. A time's text runs through 24:00,
// the end of the day Postgres allows.
var typeProfile = conformance.Profile{Types: map[rowmodel.LogicalType][]conformance.Constraint{
	rowmodel.LogicalTime:        {conformance.DayThroughMidnight},
	rowmodel.LogicalInt16:       {conformance.Number{}},
	rowmodel.LogicalInt32:       {conformance.Number{}},
	rowmodel.LogicalInt64:       {conformance.Number{}},
	rowmodel.LogicalFloat32:     {conformance.Float{NaN: true, Infinity: true}, conformance.Number{}},
	rowmodel.LogicalFloat64:     {conformance.Float{NaN: true, Infinity: true}, conformance.Number{}},
	rowmodel.LogicalDate:        {conformance.Temporal{Infinity: true}},
	rowmodel.LogicalTimestamp:   {conformance.Temporal{Infinity: true}},
	rowmodel.LogicalTimestampTZ: {conformance.Temporal{Infinity: true}},
	rowmodel.LogicalString:      {conformance.Text{NUL: true}},
	rowmodel.LogicalArray:       {conformance.Text{NUL: true}},
	rowmodel.LogicalUnknown:     {conformance.Text{NUL: true}},
	rowmodel.LogicalJSON:        {conformance.Text{NUL: true}},
	rowmodel.LogicalUUID:        {conformance.Text{NUL: true}},
	rowmodel.LogicalBytes:       {conformance.Binary{}},
	rowmodel.LogicalDecimal: {conformance.Decimal{
		MaxPrecision: maxDecimalPrecision, MaxScale: maxDecimalPrecision,
		DefaultPrecision: maxDecimalPrecision, DefaultScale: defaultDecimalScale,
	}},
}}

// deltaType is the Delta type a new column for f gets. Types Delta lacks land
// as text: time, uuid, json, and arrays. A timestamp without a time zone lands
// as a UTC timestamp, since timestamp_ntz needs a newer protocol.
func deltaType(f rowmodel.Field) string {
	switch f.Logical {
	case rowmodel.LogicalBool:
		return "boolean"
	case rowmodel.LogicalInt16:
		return "short"
	case rowmodel.LogicalInt32:
		return "integer"
	case rowmodel.LogicalInt64:
		return "long"
	case rowmodel.LogicalFloat32:
		return "float"
	case rowmodel.LogicalFloat64:
		return "double"
	case rowmodel.LogicalDecimal:
		switch {
		case f.Precision == 0:
			return decimalType(maxDecimalPrecision, defaultDecimalScale)
		case f.Precision <= maxDecimalPrecision && f.Scale >= 0 && f.Scale <= f.Precision:
			return decimalType(f.Precision, f.Scale)
		default:
			return "string"
		}
	case rowmodel.LogicalBytes:
		return "binary"
	case rowmodel.LogicalDate:
		return "date"
	case rowmodel.LogicalTimestamp, rowmodel.LogicalTimestampTZ:
		return "timestamp"
	default:
		// string, json, uuid, array, time, unknown
		return "string"
	}
}

func decimalType(precision, scale int) string {
	return fmt.Sprintf("decimal(%d,%d)", precision, scale)
}

// utcMicros is how every Delta timestamp is stored.
var utcMicros = &arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}

// arrowType is the Arrow type a column of Delta type name is written as, or
// false for a type this sink cannot write.
func arrowType(name string) (arrow.DataType, bool) {
	switch name {
	case "boolean":
		return arrow.FixedWidthTypes.Boolean, true
	case "byte":
		return arrow.PrimitiveTypes.Int8, true
	case "short":
		return arrow.PrimitiveTypes.Int16, true
	case "integer":
		return arrow.PrimitiveTypes.Int32, true
	case "long":
		return arrow.PrimitiveTypes.Int64, true
	case "float":
		return arrow.PrimitiveTypes.Float32, true
	case "double":
		return arrow.PrimitiveTypes.Float64, true
	case "string":
		return arrow.BinaryTypes.String, true
	case "binary":
		return arrow.BinaryTypes.Binary, true
	case "date":
		return arrow.FixedWidthTypes.Date32, true
	case "timestamp":
		return utcMicros, true
	}
	spec, isDecimal := strings.CutPrefix(strings.ReplaceAll(name, " ", ""), "decimal(")
	spec, closed := strings.CutSuffix(spec, ")")
	if !isDecimal || !closed {
		return nil, false
	}
	p, s, ok := strings.Cut(spec, ",")
	precision, perr := strconv.Atoi(p)
	scale, serr := strconv.Atoi(s)
	if !ok || perr != nil || serr != nil || precision < 1 || precision > maxDecimalPrecision || scale < 0 || scale > precision {
		return nil, false
	}
	return &arrow.Decimal128Type{Precision: int32(precision), Scale: int32(scale)}, true //nolint:gosec // bounded above
}

// columnType is the Arrow type a table column is written as.
func columnType(f deltalog.SchemaField) (arrow.DataType, error) {
	name, ok := f.Primitive()
	if !ok {
		return nil, fmt.Errorf("column %q has a nested type, which this sink does not write", f.Name)
	}
	t, ok := arrowType(name)
	if !ok {
		return nil, fmt.Errorf("column %q has type %s, which this sink does not write", f.Name, name)
	}
	return t, nil
}

// conform rebuilds rows as a table's data file holds them: the table's
// columns that rows has, in table order, under the table's names and types.
// Columns the table has and rows lacks are left out, and readers see them as
// null. The result is the caller's to release.
func conform(rows arrow.RecordBatch, table deltalog.Schema) (arrow.RecordBatch, error) {
	src := rows.Schema()
	byName := make(map[string]int, src.NumFields())
	for i, f := range src.Fields() {
		key := strings.ToLower(f.Name)
		if _, dup := byName[key]; dup {
			return nil, fmt.Errorf("columns %q differ only in case, and Delta column names ignore case", f.Name)
		}
		byName[key] = i
	}
	fields := make([]arrow.Field, 0, src.NumFields())
	cols := make([]arrow.Array, 0, src.NumFields())
	fail := func(err error) (arrow.RecordBatch, error) {
		releaseAll(cols)
		return nil, err
	}
	for _, f := range table.Fields {
		idx, ok := byName[strings.ToLower(f.Name)]
		if !ok {
			if !f.Nullable {
				return fail(fmt.Errorf("column %q is NOT NULL in the table and the rows do not have it", f.Name))
			}
			continue
		}
		delete(byName, strings.ToLower(f.Name))
		want, err := columnType(f)
		if err != nil {
			return fail(err)
		}
		col, err := cast(rows.Column(idx), want)
		if err != nil {
			return fail(fmt.Errorf("column %q: %w", f.Name, err))
		}
		cols = append(cols, col)
		if !f.Nullable && col.NullN() > 0 {
			return fail(fmt.Errorf("column %q is NOT NULL in the table and the rows have nulls in it", f.Name))
		}
		fields = append(fields, arrow.Field{Name: f.Name, Type: want, Nullable: true})
	}
	if len(byName) > 0 {
		extra := make([]string, 0, len(byName))
		for _, idx := range byName {
			extra = append(extra, src.Field(idx).Name)
		}
		slices.Sort(extra)
		return fail(fmt.Errorf("columns %s are not in the table", strings.Join(extra, ", ")))
	}
	rec := array.NewRecordBatch(arrow.NewSchema(fields, nil), cols, rows.NumRows())
	releaseAll(cols)
	return rec, nil
}

func releaseAll(cols []arrow.Array) {
	for _, c := range cols {
		if c != nil {
			c.Release()
		}
	}
}

// canCast reports whether cast converts from to want.
func canCast(from, want arrow.DataType) bool {
	if arrow.TypeEqual(from, want) {
		return true
	}
	switch from.ID() {
	// A byte column of an existing table takes any integer. Conformance has no
	// 8-bit type, so it fits the values to the byte range and keeps the
	// source's width, and appendCast refuses a value that does not fit.
	case arrow.INT16:
		return want.ID() == arrow.INT8 || want.ID() == arrow.INT32 || want.ID() == arrow.INT64
	case arrow.INT32:
		return want.ID() == arrow.INT8 || want.ID() == arrow.INT64
	case arrow.INT64:
		return want.ID() == arrow.INT8
	case arrow.FLOAT32:
		return want.ID() == arrow.FLOAT64
	case arrow.TIMESTAMP:
		w, ok := want.(*arrow.TimestampType)
		return ok && w.Unit == from.(*arrow.TimestampType).Unit
	case arrow.TIME64:
		return want.ID() == arrow.STRING
	case arrow.DECIMAL128:
		return want.ID() == arrow.STRING || want.ID() == arrow.DECIMAL128
	case arrow.STRING:
		return want.ID() == arrow.DECIMAL128
	}
	return false
}

// cast returns col as type want, retained: the same array when the types
// agree, else a converted copy.
func cast(col arrow.Array, want arrow.DataType) (arrow.Array, error) {
	if arrow.TypeEqual(col.DataType(), want) {
		col.Retain()
		return col, nil
	}
	if !canCast(col.DataType(), want) {
		return nil, fmt.Errorf("cannot write %s as %s", col.DataType(), want)
	}
	if ts, ok := col.(*array.Timestamp); ok {
		// Same unit, another zone spelling: share the buffers under want.
		data := array.NewData(want, ts.Len(), ts.Data().Buffers(), nil, ts.NullN(), ts.Data().Offset())
		defer data.Release()
		return array.MakeFromData(data), nil
	}
	b := array.NewBuilder(memory.DefaultAllocator, want)
	defer b.Release()
	b.Reserve(col.Len())
	for i := range col.Len() {
		if col.IsNull(i) {
			b.AppendNull()
			continue
		}
		if err := appendCast(b, col, i); err != nil {
			return nil, err
		}
	}
	return b.NewArray(), nil
}

// appendCast appends row i of col to b, converted to b's type.
func appendCast(b array.Builder, col arrow.Array, i int) error {
	switch b := b.(type) {
	case *array.Int8Builder:
		var v int64
		switch c := col.(type) {
		case *array.Int16:
			v = int64(c.Value(i))
		case *array.Int32:
			v = int64(c.Value(i))
		case *array.Int64:
			v = c.Value(i)
		default:
			return fmt.Errorf("cannot write %s as byte", col.DataType())
		}
		if v < math.MinInt8 || v > math.MaxInt8 {
			return fmt.Errorf("%d does not fit a byte column", v)
		}
		b.Append(int8(v))
	case *array.Int32Builder:
		b.Append(int32(col.(*array.Int16).Value(i)))
	case *array.Int64Builder:
		switch c := col.(type) {
		case *array.Int16:
			b.Append(int64(c.Value(i)))
		case *array.Int32:
			b.Append(int64(c.Value(i)))
		}
	case *array.Float64Builder:
		b.Append(float64(col.(*array.Float32).Value(i)))
	case *array.StringBuilder:
		switch c := col.(type) {
		case *array.Time64:
			b.Append(formatTime(c.Value(i), c.DataType().(*arrow.Time64Type).Unit))
		case *array.Decimal128:
			b.Append(c.Value(i).ToString(c.DataType().(*arrow.Decimal128Type).Scale))
		}
	case *array.Decimal128Builder:
		w := b.Type().(*arrow.Decimal128Type)
		switch c := col.(type) {
		case *array.String:
			v, err := decimal128.FromString(c.Value(i), w.Precision, w.Scale)
			if err != nil {
				return fmt.Errorf("%q has no decimal(%d,%d) form", c.Value(i), w.Precision, w.Scale)
			}
			b.Append(v)
		case *array.Decimal128:
			from := c.DataType().(*arrow.Decimal128Type)
			v, err := c.Value(i).Rescale(from.Scale, w.Scale)
			if err != nil || !v.FitsInPrecision(w.Precision) {
				return fmt.Errorf("%s has no decimal(%d,%d) form", c.Value(i).ToString(from.Scale), w.Precision, w.Scale)
			}
			b.Append(v)
		default:
			return fmt.Errorf("cannot write %s as %s", col.DataType(), w)
		}
	default:
		return fmt.Errorf("cannot write %s as %s", col.DataType(), b.Type())
	}
	return nil
}

// formatTime renders a time of day as HH:MM:SS with any fraction, the way
// databases print one, and the end of the day as 24:00:00. Batches carry
// microseconds.
func formatTime(v arrow.Time64, unit arrow.TimeUnit) string {
	us := (time.Duration(v) * unit.Multiplier()).Microseconds()
	return string(arrowtext.AppendTimeOfDay(nil, us))
}
