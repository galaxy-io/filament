package sqlserver

import (
	"encoding/hex"
	"fmt"
	"math"
	"math/big"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	mssql "github.com/microsoft/go-mssqldb"

	"github.com/galaxy-io/filament/internal/arrowtext"
	"github.com/galaxy-io/filament/rowmodel"
)

// encodeFn appends one non-null Arrow value to the bulk load's current row.
type encodeFn func(rb *mssql.RawBulk, col arrow.Array, i int) error

const (
	nanosPerDay = 86400 * int64(1e9)
	// epochDays is 1970-01-01 as days since 0001-01-01, the bulk load's epoch.
	epochDays = int64(mssql.UnixEpochDays)
)

// encoderFor picks how an Arrow field reaches a destination column: typed
// appends straight into the TDS row for the pairs the sink creates, and the
// driver's boxed conversion for anything else, such as a pre-existing table
// whose column types differ.
func encoderFor(f arrow.Field, l rowmodel.LogicalType, dst mssql.RawColumn) encodeFn {
	if enc := directEncoder(f, dst); enc != nil {
		return enc
	}
	conv := valueFor(f, l)
	text := characterColumn(dst.Type)
	return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
		v, err := conv(col, i)
		if err != nil {
			return err
		}
		switch s, isString := v.(string); {
		case v == nil:
			rb.Null()
		case isString && text:
			// The typed append encodes for the column's code page. The
			// boxed path would send the UTF-8 bytes as they are.
			rb.String(s)
		default:
			rb.Value(v)
		}
		return nil
	}
}

// characterColumn reports whether RawBulk.String can fill a column type.
func characterColumn(t mssql.TDSType) bool {
	switch t {
	case mssql.TDSNVarChar, mssql.TDSNChar, mssql.TDSBigVarChar, mssql.TDSBigChar, mssql.TDSXml:
		return true
	}
	return false
}

func directEncoder(f arrow.Field, dst mssql.RawColumn) encodeFn {
	if enc := temporalEncoder(f, dst); enc != nil {
		return enc
	}
	switch dst.Type {
	case mssql.TDSInt1, mssql.TDSInt2, mssql.TDSInt4, mssql.TDSInt8, mssql.TDSIntN:
		switch f.Type.ID() {
		case arrow.INT16:
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				rb.Int(int64(col.(*array.Int16).Value(i)))
				return nil
			}
		case arrow.INT32:
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				rb.Int(int64(col.(*array.Int32).Value(i)))
				return nil
			}
		case arrow.INT64:
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				rb.Int(col.(*array.Int64).Value(i))
				return nil
			}
		}
	case mssql.TDSBit, mssql.TDSBitN:
		if f.Type.ID() == arrow.BOOL {
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				rb.Bool(col.(*array.Boolean).Value(i))
				return nil
			}
		}
	case mssql.TDSFlt4, mssql.TDSFlt8, mssql.TDSFltN:
		switch f.Type.ID() {
		case arrow.FLOAT32:
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				appendFloat(rb, float64(col.(*array.Float32).Value(i)))
				return nil
			}
		case arrow.FLOAT64:
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				appendFloat(rb, col.(*array.Float64).Value(i))
				return nil
			}
		}
	case mssql.TDSDecimal, mssql.TDSDecimalN, mssql.TDSNumeric, mssql.TDSNumericN:
		if dt, ok := f.Type.(*arrow.Decimal128Type); ok {
			from, to, precision := dt.Scale, int32(dst.Scale), int32(dst.Precision)
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				v, err := fitDecimal(col.(*array.Decimal128).Value(i), from, to, precision)
				if err != nil {
					return err
				}
				rb.Decimal(v.HighBits(), v.LowBits())
				return nil
			}
		}
	case mssql.TDSNVarChar, mssql.TDSNChar, mssql.TDSBigVarChar, mssql.TDSBigChar:
		if f.Type.ID() == arrow.STRING {
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				rb.String(col.(*array.String).Value(i))
				return nil
			}
		}
	case mssql.TDSBigVarBin, mssql.TDSBigBinary:
		if f.Type.ID() == arrow.BINARY {
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				rb.Bytes(col.(*array.Binary).Value(i))
				return nil
			}
		}
	case mssql.TDSGuid:
		if f.Type.ID() == arrow.STRING {
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				u, err := parseUUID(col.(*array.String).Value(i))
				if err != nil {
					return err
				}
				rb.GUID(u)
				return nil
			}
		}
	}
	return nil
}

// temporalEncoder covers dates, times and timestamps.
func temporalEncoder(f arrow.Field, dst mssql.RawColumn) encodeFn {
	switch dst.Type {
	case mssql.TDSDateN:
		if f.Type.ID() == arrow.DATE32 {
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				v := int64(col.(*array.Date32).Value(i))
				if v < minDays || v > maxDays {
					rb.Null()
					return nil
				}
				rb.Date(epochDays + v)
				return nil
			}
		}
	case mssql.TDSTimeN:
		if t, ok := f.Type.(*arrow.Time64Type); ok {
			mul := int64(1)
			if t.Unit == arrow.Microsecond {
				mul = 1000
			}
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				rb.Time(int64(col.(*array.Time64).Value(i)) * mul)
				return nil
			}
		}
	case mssql.TDSDateTime2N, mssql.TDSDateTimeOffsetN:
		if t, ok := f.Type.(*arrow.TimestampType); ok {
			offset := dst.Type == mssql.TDSDateTimeOffsetN
			perUnit := map[arrow.TimeUnit]int64{arrow.Second: 1e9, arrow.Millisecond: 1e6, arrow.Microsecond: 1e3, arrow.Nanosecond: 1}[t.Unit]
			unitsPerDay := nanosPerDay / perUnit
			lo, hi := minDays*unitsPerDay, (maxDays+1)*unitsPerDay
			// int64 nanoseconds span 1677 to 2262, inside SQL Server's range.
			bounded := t.Unit != arrow.Nanosecond
			return func(rb *mssql.RawBulk, col arrow.Array, i int) error {
				v := int64(col.(*array.Timestamp).Value(i))
				if bounded && (v < lo || v >= hi) {
					rb.Null()
					return nil
				}
				days := arrowtext.FloorDiv(v, unitsPerDay)
				nanos := (v - days*unitsPerDay) * perUnit
				if offset {
					rb.DateTimeOffset(epochDays+days, nanos, 0)
				} else {
					rb.DateTime2(epochDays+days, nanos)
				}
				return nil
			}
		}
	}
	return nil
}

// fitDecimal rescales v from scale from for a decimal(precision, to) column.
// It fails, rather than round, when a digit would be lost, and when the value
// does not fit the column.
func fitDecimal(v decimal128.Num, from, to, precision int32) (decimal128.Num, error) {
	if v.Sign() == 0 {
		return v, nil
	}
	if from != to {
		delta := int64(to) - int64(from)
		// Scaling a non-zero value by more than 38 digits either way overflows
		// 128 bits or drops every digit it has.
		if delta < -38 || delta > 38 {
			return v, fmt.Errorf("decimal %s does not fit decimal(%d,%d)", decimalText(v, from), precision, to)
		}
		b := v.BigInt()
		pow := new(big.Int).Exp(big.NewInt(10), big.NewInt(max(delta, -delta)), nil)
		if delta > 0 {
			b.Mul(b, pow)
		} else if _, rem := b.QuoRem(b, pow, new(big.Int)); rem.Sign() != 0 {
			return v, fmt.Errorf("decimal %s has more than %d decimal places", decimalText(v, from), to)
		}
		if b.BitLen() > 127 {
			return v, fmt.Errorf("decimal %s does not fit decimal(%d,%d)", decimalText(v, from), precision, to)
		}
		v = decimal128.FromBigInt(b)
	}
	if precision >= 1 && precision <= 38 && !v.FitsInPrecision(precision) {
		return v, fmt.Errorf("decimal %s does not fit decimal(%d,%d)", decimalText(v, to), precision, to)
	}
	return v, nil
}

// decimalText renders v at scale for an error message. Arrow's own formatter
// panics on a scale outside -38 through 38, which a source can declare.
func decimalText(v decimal128.Num, scale int32) string {
	return string(arrowtext.AppendDecimal(nil, v, int(scale)))
}

// appendFloat appends v, or null for NaN and the infinities, which SQL Server
// floats cannot hold.
func appendFloat(rb *mssql.RawBulk, v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		rb.Null()
		return
	}
	rb.Float(v)
}

// parseUUID parses a canonical UUID into RFC 4122 byte order.
func parseUUID(s string) ([16]byte, error) {
	var u [16]byte
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return u, fmt.Errorf("invalid uuid %q", s)
	}
	var digits [32]byte
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '-' {
			digits[n] = s[i]
			n++
		}
	}
	if _, err := hex.Decode(u[:], digits[:]); err != nil {
		return u, fmt.Errorf("invalid uuid %q", s)
	}
	return u, nil
}
