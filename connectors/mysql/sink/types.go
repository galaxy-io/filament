package mysql

// Every value rendering the sink knows, in one place: the destination column
// type for each logical type, and the LOAD DATA text form of each Arrow storage
// type (tab-separated fields, backslash escapes, \N for null).

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/internal/arrowtext"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

type rowLayout struct {
	pageSize int
	format   string
}

// Budget both the SQL row and the clustered index record. Count short
// variable fields in full. Longer ones may spill to a 20-byte reference,
// with a 768-byte prefix on older row formats. native takes the server's
// spelling of a source type it accepts, else every type is portable.
func (layout rowLayout) columnTypes(fl flavor, model rowmodel.Schema, native bool) []string {
	types := make([]string, len(model.Fields))
	// declared marks a native declaration, which can have its own charset and layout.
	declared := make([]bool, len(model.Fields))
	overhead := 16 + (len(model.Fields)+7)/8
	left := 65535 - overhead
	inline := min(layout.pageSize/2, 16384) - 128 - overhead
	external := 20
	if !strings.EqualFold(layout.format, "dynamic") {
		external += 768
	}
	for i, f := range model.Fields {
		types[i] = columnType(f, false)
		if native {
			types[i] = fl.columnTypeFrom(model.Engine, f)
			declared[i] = types[i] != columnType(f, false)
		}
		width := 12
		switch {
		case declared[i]:
			left = -1
			continue
		case strings.HasPrefix(types[i], "varchar("):
			width = 4*f.Length + 2
		case strings.HasPrefix(types[i], "varbinary("):
			width = f.Length + 2
		case f.Logical == rowmodel.LogicalUUID:
			width = 36 * 4
		case f.Logical == rowmodel.LogicalDecimal:
			width = 30
		case types[i] == "longtext" || types[i] == "longblob" || types[i] == "json":
			left -= 12
			inline -= external + 2
			continue
		}
		left -= width
		if width > 255+2 && !slices.Contains(model.PrimaryKey, f.Name) {
			width = min(width, external+2)
		}
		inline -= width
	}
	if left >= 0 && inline >= 0 {
		return types
	}
	for i, f := range model.Fields {
		if declared[i] || slices.Contains(model.PrimaryKey, f.Name) {
			continue
		}
		switch f.Logical {
		case rowmodel.LogicalString:
			types[i] = "longtext"
		case rowmodel.LogicalBytes:
			types[i] = "longblob"
		}
	}
	return types
}

// columnType picks a destination column type: the source's own spelling when the
// server takes it, else a portable mapping from the logical type.
func columnType(f rowmodel.Field, sameEngine bool) string {
	if sameEngine && f.Native != "" {
		return f.Native
	}
	// Reserve the two-byte length prefix and budget four bytes per utf8mb4 character.
	const maxInlineBytes = 65535 - 2
	if f.Logical == rowmodel.LogicalString && f.Length > 0 && f.Length <= maxInlineBytes/4 {
		return "varchar(" + strconv.Itoa(f.Length) + ")"
	}
	if f.Resolution > 1 {
		digits := 6
		for tick := f.Resolution; digits > 0 && tick%10 == 0; tick /= 10 {
			digits--
		}
		suffix := "(" + strconv.Itoa(digits) + ")"
		switch f.Logical {
		case rowmodel.LogicalTime:
			return "time" + suffix
		case rowmodel.LogicalTimestamp, rowmodel.LogicalTimestampTZ:
			return "datetime" + suffix
		}
	}
	switch f.Logical {
	case rowmodel.LogicalBool:
		return "tinyint(1)"
	case rowmodel.LogicalInt16:
		return "smallint"
	case rowmodel.LogicalInt32:
		return "int"
	case rowmodel.LogicalInt64:
		return "bigint"
	case rowmodel.LogicalFloat32:
		return "float"
	case rowmodel.LogicalFloat64:
		return "double"
	case rowmodel.LogicalDecimal:
		if f.Precision > 0 {
			typ := decimalType(f.Precision, f.Scale)
			if f.Native == typ+" unsigned" {
				return typ + " unsigned"
			}
			return typ
		}
		return "decimal(65,30)"
	case rowmodel.LogicalBytes:
		if f.Length > 0 && f.Length <= maxInlineBytes {
			return "varbinary(" + strconv.Itoa(f.Length) + ")"
		}
		return "longblob"
	case rowmodel.LogicalDate:
		return "date"
	case rowmodel.LogicalTime:
		return "time(6)"
	case rowmodel.LogicalTimestamp, rowmodel.LogicalTimestampTZ:
		// timestamp's range stops at 2038; datetime holds any instant (UTC).
		return "datetime(6)"
	case rowmodel.LogicalJSON:
		return "json"
	case rowmodel.LogicalUUID:
		return "char(36)"
	default: // string, array (native literal text), unknown
		return "longtext"
	}
}

// MySQL's calendar runs from 0001-01-01 to 9999-12-31; a value outside it
// (BC, or a Postgres infinity sentinel) lands as null.
var (
	minDays = arrowtext.DateToDays(1, 1, 1)
	maxDays = arrowtext.DateToDays(9999, 12, 31)
)

const maxTime = 838*time.Hour + 59*time.Minute + 59*time.Second

func decimalType(precision, scale int) string {
	return "decimal(" + strconv.Itoa(precision) + "," + strconv.Itoa(scale) + ")"
}

type decimalStorage struct{ conform.Decimal }

func (d decimalStorage) ForField(_ string, source, live rowmodel.Field) conform.Constraint {
	if live.Name == "" && source.Precision == 0 {
		if p, s := schema.DecimalSize(source); p > 0 && p <= d.MaxPrecision && s >= 0 && s <= min(p, d.MaxScale) {
			d.FixedPrecision, d.FixedScale = p, s
			if source.Native == decimalType(p, s)+" unsigned" {
				d.FixedNative = source.Native
			}
		}
	}
	// Only an unsigned source can adopt either destination spelling.
	// A signed source must expose drift before checked replacement truncates.
	if live.Logical == rowmodel.LogicalDecimal && live.Precision > 0 && strings.HasSuffix(source.Native, " unsigned") {
		typ := decimalType(live.Precision, live.Scale)
		if live.Native == typ+" unsigned" || live.Native == typ {
			d.FixedNative = live.Native
		}
	}
	// Fit directly to the integer grid before checking the unsigned range.
	if bounds, ok := integerBounds(live.Native); ok && bounds.Unsigned64 {
		d.FixedPrecision, d.FixedScale = 20, 0
		return d.Decimal
	}
	return d.Decimal
}

// typeProfile is what MySQL's types hold short of the engine's: a decimal of
// at most 65 digits and 30 fraction digits with a declared precision, no
// float special values, and the calendar above. A TIME reaches 838:59:59,
// in either direction from zero. Text is valid UTF-8, a JSON
// column parses its document and a UUID lands in a char(36).
var typeProfile = func() conform.Profile {
	calendar := conform.Temporal{
		Min: new(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)),
		Max: new(time.Date(9999, 12, 31, 23, 59, 59, 999_999_999, time.UTC)),
	}
	text := conform.Text{NUL: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalInt16:       {conform.Number{}},
		rowmodel.LogicalInt32:       {conform.Number{}},
		rowmodel.LogicalInt64:       {conform.Number{}},
		rowmodel.LogicalDecimal:     {decimalStorage{conform.Decimal{MaxPrecision: 65, MaxScale: 30, DefaultPrecision: 65, DefaultScale: 30}}},
		rowmodel.LogicalFloat32:     {conform.Float{}, conform.Number{}},
		rowmodel.LogicalFloat64:     {conform.Float{}, conform.Number{}},
		rowmodel.LogicalDate:        {calendar, conform.Resolution{}},
		rowmodel.LogicalTime:        {conform.Time{Min: -maxTime, Max: maxTime}, conform.Resolution{}},
		rowmodel.LogicalTimestamp:   {calendar, conform.Resolution{}},
		rowmodel.LogicalTimestampTZ: {calendar, conform.Resolution{}},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalJSON:        {text, conform.JSON{EscapedNUL: true}},
		rowmodel.LogicalUUID:        {conform.Text{MaxBytes: 36, NUL: true}},
		rowmodel.LogicalBytes:       {conform.Binary{}},
	}}
}()

// valueFn appends one value's LOAD DATA text.
type valueFn func(dst []byte, col arrow.Array, i int) []byte

// textFor picks the LOAD DATA renderer for an Arrow field.
func textFor(f arrow.Field) valueFn {
	switch f.Type.ID() {
	case arrow.BOOL:
		return func(dst []byte, col arrow.Array, i int) []byte {
			if col.(*array.Boolean).Value(i) {
				return append(dst, '1')
			}
			return append(dst, '0')
		}
	case arrow.INT16:
		return func(dst []byte, col arrow.Array, i int) []byte {
			return strconv.AppendInt(dst, int64(col.(*array.Int16).Value(i)), 10)
		}
	case arrow.INT32:
		return func(dst []byte, col arrow.Array, i int) []byte {
			return strconv.AppendInt(dst, int64(col.(*array.Int32).Value(i)), 10)
		}
	case arrow.INT64:
		return func(dst []byte, col arrow.Array, i int) []byte {
			return strconv.AppendInt(dst, col.(*array.Int64).Value(i), 10)
		}
	case arrow.FLOAT32:
		return func(dst []byte, col arrow.Array, i int) []byte {
			return appendFloat(dst, float64(col.(*array.Float32).Value(i)), 32)
		}
	case arrow.FLOAT64:
		return func(dst []byte, col arrow.Array, i int) []byte {
			return appendFloat(dst, col.(*array.Float64).Value(i), 64)
		}
	case arrow.DECIMAL128:
		scale := int(f.Type.(*arrow.Decimal128Type).Scale)
		return func(dst []byte, col arrow.Array, i int) []byte {
			return arrowtext.AppendDecimal(dst, col.(*array.Decimal128).Value(i), scale)
		}
	case arrow.STRING:
		return func(dst []byte, col arrow.Array, i int) []byte {
			return appendEscaped(dst, col.(*array.String).Value(i))
		}
	case arrow.BINARY:
		return func(dst []byte, col arrow.Array, i int) []byte {
			return appendEscaped(dst, col.(*array.Binary).Value(i))
		}
	case arrow.DATE32:
		return func(dst []byte, col arrow.Array, i int) []byte {
			v := int64(col.(*array.Date32).Value(i))
			if v < minDays || v > maxDays { // BC, past 9999, or Postgres infinity: no MySQL form
				return append(dst, '\\', 'N')
			}
			return arrowtext.AppendDate32(dst, int32(v)) //nolint:gosec // checked against MySQL's Date32 range
		}
	case arrow.TIME64:
		return func(dst []byte, col arrow.Array, i int) []byte {
			us := int64(col.(*array.Time64).Value(i))
			if us < 0 {
				dst = append(dst, '-')
				us = -us
			}
			return arrowtext.AppendTimeOfDay(dst, us)
		}
	case arrow.TIMESTAMP:
		return func(dst []byte, col arrow.Array, i int) []byte {
			v := int64(col.(*array.Timestamp).Value(i))
			if v < minDays*arrowtext.MicrosPerDay || v >= (maxDays+1)*arrowtext.MicrosPerDay { // BC, past 9999, or Postgres infinity: no MySQL form
				return append(dst, '\\', 'N')
			}
			return arrowtext.AppendTimestamp(dst, v, ' ')
		}
	default:
		return func(dst []byte, col arrow.Array, i int) []byte {
			return appendEscaped(dst, col.ValueStr(i))
		}
	}
}

// appendFloat appends v; NaN and the infinities have no MySQL form and land as
// null (the server would otherwise coerce them to 0).
func appendFloat(dst []byte, v float64, bits int) []byte {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return append(dst, '\\', 'N')
	}
	return strconv.AppendFloat(dst, v, 'g', -1, bits)
}

// appendEscaped appends s for a LOAD DATA field: backslash, tab, newline,
// carriage return and NUL escaped.
func appendEscaped[T string | []byte](dst []byte, s T) []byte {
	start := 0
	for i := range len(s) {
		esc, ok := escapeOf(s[i])
		if !ok {
			continue
		}
		dst = append(dst, s[start:i]...)
		dst = append(dst, '\\', esc)
		start = i + 1
	}
	return append(dst, s[start:]...)
}

func escapeOf(c byte) (byte, bool) {
	switch c {
	case '\\':
		return '\\', true
	case '\t':
		return 't', true
	case '\n':
		return 'n', true
	case '\r':
		return 'r', true
	case 0:
		return '0', true
	}
	return 0, false
}

// quoteIdent renders s as a backtick-quoted MySQL identifier.
func quoteIdent(s string) string {
	return "`" + strings.ReplaceAll(s, "`", "``") + "`"
}
