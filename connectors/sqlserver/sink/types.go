package sqlserver

// Every value rendering the sink knows, in one place: the destination column
// type for each logical type, and the Go value the bulk copy encoder takes for
// each Arrow storage type.

import (
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament/internal/arrowtext"
	"github.com/galaxy-io/filament/rowmodel"
)

// keyCollation makes string keys compare by code point. A database's default
// collation is usually case-insensitive, which would fold "A" and "a" into one
// key and turn an upsert of two distinct rows into one.
const keyCollation = "Latin1_General_100_BIN2"

// maxIdentifier is SQL Server's limit on an identifier, in characters.
const maxIdentifier = 128

// maxColumns is SQL Server's limit on the columns of a table.
const maxColumns = 1024

// sourceEngine is the Engine of schemas read by the SQL Server source, whose
// native declarations this sink can bound its text and binary columns by.
const sourceEngine = "sqlserver"

// columnType picks the destination type for a non-key column. A same-engine
// schema keeps the bounded length of its text and binary columns, since a max
// type costs the load and the fold. Everything else maps from the logical type.
func columnType(f rowmodel.Field, sameEngine bool) string {
	if sameEngine {
		if typ, ok := boundedNative(f); ok {
			return typ
		}
	}
	switch f.Logical {
	case rowmodel.LogicalBool:
		return "bit"
	case rowmodel.LogicalInt16:
		return "smallint"
	case rowmodel.LogicalInt32:
		return "int"
	case rowmodel.LogicalInt64:
		return "bigint"
	case rowmodel.LogicalFloat32:
		return "real"
	case rowmodel.LogicalFloat64:
		return "float"
	case rowmodel.LogicalDecimal:
		if boundedDecimal(f) {
			return fmt.Sprintf("decimal(%d,%d)", f.Precision, f.Scale)
		}
		// Unbounded or wider than SQL Server holds: keep the exact text.
		return "nvarchar(max)"
	case rowmodel.LogicalBytes:
		return "varbinary(max)"
	case rowmodel.LogicalDate:
		return "date"
	case rowmodel.LogicalTime:
		return "time(6)"
	case rowmodel.LogicalTimestamp:
		return "datetime2(6)"
	case rowmodel.LogicalTimestampTZ:
		return "datetimeoffset(6)"
	case rowmodel.LogicalUUID:
		return "uniqueidentifier"
	default: // string, json, array (native literal text), unknown
		return "nvarchar(max)"
	}
}

// boundedNative maps a SQL Server source column's bounded text or binary
// declaration to a destination type that holds every value it can. Text lands
// as Unicode, since the declaration carries no collation and another code page
// may not hold its characters. n bytes of varchar or char hold at most n
// characters, so nvarchar(n) fits them. char(n) lands as nvarchar(n), not
// nchar(n), because a fixed-width column twice its size could push the row's
// fixed bytes past the 8,060 a row holds. Its values arrive padded, so they
// keep their padding. nchar(n) is already its own size and stays.
func boundedNative(f rowmodel.Field) (string, bool) {
	name, arg, ok := strings.Cut(strings.ToLower(f.Native), "(")
	if !ok || !strings.HasSuffix(arg, ")") {
		return "", false
	}
	n, err := strconv.Atoi(strings.TrimSuffix(arg, ")"))
	if err != nil || n < 1 {
		return "", false // max, or not a length
	}
	switch {
	case f.Logical == rowmodel.LogicalString && (name == "varchar" || name == "nvarchar" || name == "char"):
		if n <= 4000 {
			return "nvarchar(" + strconv.Itoa(n) + ")", true
		}
	case f.Logical == rowmodel.LogicalString && name == "nchar":
		if n <= 4000 {
			return "nchar(" + strconv.Itoa(n) + ")", true
		}
	case f.Logical == rowmodel.LogicalBytes && (name == "varbinary" || name == "binary"):
		if n <= 8000 {
			return name + "(" + strconv.Itoa(n) + ")", true
		}
	}
	return "", false
}

// boundedDecimal reports whether f fits decimal(p,s), which takes a precision
// of 1 to 38 and a scale of 0 to the precision.
func boundedDecimal(f rowmodel.Field) bool {
	return f.Precision > 0 && f.Precision <= 38 && f.Scale >= 0 && f.Scale <= f.Precision
}

// maxKeyBytes is SQL Server's limit on a clustered index key, summed over its
// columns' declared sizes.
const maxKeyBytes = 900

// keyColumnTypes returns the declaration of each primary key column. An index
// key cannot hold a max type, so text and bytes get bounded types. The
// fixed-size key columns take their storage size. With sameEngine, a text or
// binary key whose SQL Server source declares its width keeps that width when
// every such width fits what the fixed-size columns leave of the 900 bytes,
// so a key of nvarchar(400) and nvarchar(50) stays that. The variable columns
// without a width share what remains equally, and when the known widths do not
// fit, every variable column shares the budget. A wide value then fails its
// own load with a clear error rather than the fold of a valid one. String keys
// get a binary collation.
func keyColumnTypes(fields []rowmodel.Field, pk []string, sameEngine bool) (map[string]string, error) {
	out := make(map[string]string, len(pk))
	budget := maxKeyBytes
	var variable []rowmodel.Field
	for _, k := range pk {
		i := slices.IndexFunc(fields, func(f rowmodel.Field) bool { return f.Name == k })
		if i < 0 {
			return nil, fmt.Errorf("primary key column %q is not in the schema", k)
		}
		f := fields[i]
		if typ := columnType(f, false); !strings.HasSuffix(typ, "(max)") {
			out[k] = typ
			budget -= fixedSize(f)
			continue
		}
		variable = append(variable, f)
	}
	if len(variable) == 0 {
		return out, nil
	}
	// Known widths, in bytes, of the variable columns that declare one.
	known := map[string]int{}
	knownBytes := 0
	if sameEngine {
		for _, f := range variable {
			if n, ok := keyWidth(f); ok {
				known[f.Name] = n
				knownBytes += n
			}
		}
	}
	rest, open := budget-knownBytes, len(variable)-len(known)
	if knownBytes > budget || (open > 0 && rest/open < 2) {
		known, rest, open = nil, budget, len(variable)
	}
	share := 0
	if open > 0 {
		share = rest / open
	}
	if open > 0 && share < 2 {
		return nil, fmt.Errorf("primary key %v leaves %d bytes for its text and binary columns", pk, max(budget, 0))
	}
	for _, f := range variable {
		size, ok := known[f.Name]
		if !ok {
			size = share
		}
		if f.Logical == rowmodel.LogicalBytes {
			out[f.Name] = fmt.Sprintf("varbinary(%d)", size)
		} else {
			out[f.Name] = fmt.Sprintf("nvarchar(%d) COLLATE %s", size/2, keyCollation)
		}
	}
	return out, nil
}

// keyWidth returns the bytes a text or binary key column needs for every value
// its SQL Server source declaration allows: two a character for text, which
// lands as nvarchar, one a byte for binary.
func keyWidth(f rowmodel.Field) (int, bool) {
	typ, ok := boundedNative(f)
	if !ok {
		return 0, false
	}
	var n int
	for _, prefix := range []string{"nvarchar(%d)", "nchar(%d)"} {
		if _, err := fmt.Sscanf(typ, prefix, &n); err == nil {
			return 2 * n, true
		}
	}
	for _, prefix := range []string{"varbinary(%d)", "binary(%d)"} {
		if _, err := fmt.Sscanf(typ, prefix, &n); err == nil {
			return n, true
		}
	}
	return 0, false
}

// fixedSize is the storage size in bytes of a fixed-size key type.
func fixedSize(f rowmodel.Field) int {
	switch f.Logical {
	case rowmodel.LogicalBool:
		return 1
	case rowmodel.LogicalInt16:
		return 2
	case rowmodel.LogicalInt32, rowmodel.LogicalFloat32:
		return 4
	case rowmodel.LogicalDate:
		return 3
	case rowmodel.LogicalTime:
		return 5
	case rowmodel.LogicalTimestampTZ:
		return 10
	case rowmodel.LogicalUUID:
		return 16
	case rowmodel.LogicalDecimal:
		switch {
		case f.Precision <= 9:
			return 5
		case f.Precision <= 19:
			return 9
		case f.Precision <= 28:
			return 13
		default:
			return 17
		}
	default: // bigint, float, datetime2(6)
		return 8
	}
}

// declaration renders a live column's type, as sys.columns describes it, the
// way a CREATE TABLE spells it, collation included.
func declaration(typ string, maxLen, precision, scale int, collation string) string {
	typ = strings.ToLower(typ)
	switch typ {
	case "varchar", "char", "varbinary", "binary":
		if maxLen == -1 {
			typ += "(max)"
		} else {
			typ += "(" + strconv.Itoa(maxLen) + ")"
		}
	case "nvarchar", "nchar":
		if maxLen == -1 {
			typ += "(max)"
		} else {
			typ += "(" + strconv.Itoa(maxLen/2) + ")"
		}
	case "decimal", "numeric":
		typ += "(" + strconv.Itoa(precision) + "," + strconv.Itoa(scale) + ")"
	case "time", "datetime2", "datetimeoffset":
		typ += "(" + strconv.Itoa(scale) + ")"
	}
	if collation != "" {
		typ += " COLLATE " + collation
	}
	return typ
}

// SQL Server's date and datetime2 calendar runs from 0001-01-01 to
// 9999-12-31. A value outside it (BC, or a Postgres infinity sentinel) lands as
// null.
var (
	minDays = arrowtext.DateToDays(1, 1, 1)
	maxDays = arrowtext.DateToDays(9999, 12, 31)
)

// valueFn returns the bulk copy value of one non-null Arrow value.
type valueFn func(col arrow.Array, i int) (any, error)

// valueFor picks the bulk copy converter for an Arrow field landing in a column
// of logical type l.
func valueFor(f arrow.Field, l rowmodel.LogicalType) valueFn {
	switch f.Type.ID() {
	case arrow.BOOL:
		return func(col arrow.Array, i int) (any, error) { return col.(*array.Boolean).Value(i), nil }
	case arrow.INT16:
		return func(col arrow.Array, i int) (any, error) { return int64(col.(*array.Int16).Value(i)), nil }
	case arrow.INT32:
		return func(col arrow.Array, i int) (any, error) { return int64(col.(*array.Int32).Value(i)), nil }
	case arrow.INT64:
		return func(col arrow.Array, i int) (any, error) { return col.(*array.Int64).Value(i), nil }
	case arrow.FLOAT32:
		return func(col arrow.Array, i int) (any, error) { return finite(float64(col.(*array.Float32).Value(i))), nil }
	case arrow.FLOAT64:
		return func(col arrow.Array, i int) (any, error) { return finite(col.(*array.Float64).Value(i)), nil }
	case arrow.DECIMAL128:
		scale := int(f.Type.(*arrow.Decimal128Type).Scale)
		return func(col arrow.Array, i int) (any, error) {
			return string(arrowtext.AppendDecimal(nil, col.(*array.Decimal128).Value(i), scale)), nil
		}
	case arrow.STRING:
		if l == rowmodel.LogicalUUID {
			return func(col arrow.Array, i int) (any, error) { return uuidWire(col.(*array.String).Value(i)) }
		}
		return func(col arrow.Array, i int) (any, error) { return col.(*array.String).Value(i), nil }
	case arrow.BINARY:
		return func(col arrow.Array, i int) (any, error) { return col.(*array.Binary).Value(i), nil }
	case arrow.DATE32:
		return func(col arrow.Array, i int) (any, error) {
			v := int64(col.(*array.Date32).Value(i))
			if v < minDays || v > maxDays {
				return nil, nil
			}
			return time.Unix(v*86400, 0).UTC(), nil
		}
	case arrow.TIME64:
		unit := f.Type.(*arrow.Time64Type).Unit
		return func(col arrow.Array, i int) (any, error) {
			v := int64(col.(*array.Time64).Value(i))
			if unit == arrow.Microsecond {
				v *= 1000
			}
			return time.Unix(0, v).UTC(), nil
		}
	case arrow.TIMESTAMP:
		unit := f.Type.(*arrow.TimestampType).Unit
		if unit == arrow.Nanosecond {
			// int64 nanoseconds span 1677 to 2262, inside SQL Server's range.
			return func(col arrow.Array, i int) (any, error) {
				return time.Unix(0, int64(col.(*array.Timestamp).Value(i))).UTC(), nil
			}
		}
		// The calendar's bounds in the input's unit, checked before scaling to
		// microseconds so a far-out value cannot wrap into range.
		perUnit := map[arrow.TimeUnit]int64{arrow.Second: 1_000_000, arrow.Millisecond: 1000, arrow.Microsecond: 1}[unit]
		lo, hi := minDays*arrowtext.MicrosPerDay/perUnit, (maxDays+1)*arrowtext.MicrosPerDay/perUnit
		return func(col arrow.Array, i int) (any, error) {
			v := int64(col.(*array.Timestamp).Value(i))
			if v < lo || v >= hi {
				return nil, nil
			}
			return time.UnixMicro(v * perUnit).UTC(), nil
		}
	default:
		return func(col arrow.Array, i int) (any, error) { return col.ValueStr(i), nil }
	}
}

// finite returns v, or nil for NaN and the infinities, which SQL Server
// floats cannot hold.
func finite(v float64) any {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return v
}

// uuidWire parses a canonical UUID into uniqueidentifier wire order, which
// stores the first three groups little-endian.
func uuidWire(s string) ([]byte, error) {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return nil, fmt.Errorf("invalid uuid %q", s)
	}
	var hexDigits [32]byte
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '-' {
			hexDigits[n] = s[i]
			n++
		}
	}
	var u [16]byte
	if _, err := hex.Decode(u[:], hexDigits[:]); err != nil {
		return nil, fmt.Errorf("invalid uuid %q", s)
	}
	u[0], u[1], u[2], u[3] = u[3], u[2], u[1], u[0]
	u[4], u[5] = u[5], u[4]
	u[6], u[7] = u[7], u[6]
	return u[:], nil
}

// quoteIdent renders s as a bracket-quoted SQL Server identifier.
func quoteIdent(s string) string {
	return "[" + strings.ReplaceAll(s, "]", "]]") + "]"
}

// validIdentifier reports whether s can name a SQL Server object or column.
func validIdentifier(s string) bool {
	return s != "" && len([]rune(s)) <= maxIdentifier && !strings.ContainsRune(s, 0)
}
