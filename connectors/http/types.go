package httpapi

// How a JSON value from an HTTP API lands in a typed row, per logical type.
// The manifest declares each field's type; the value arrives as its JSON text.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/apache/arrow-go/v18/arrow/decimal128"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/http/internal/timestamps"
	"github.com/galaxy-io/filament/internal/arrowtext"
	"github.com/galaxy-io/filament/rowmodel"
)

// valueParser appends one field's raw JSON value into the writer.
type valueParser func(w arrowbatch.RowWriter, raw json.RawMessage) error

// typeFor picks a field's parser from its logical type.
func typeFor(f rowmodel.Field, rounding, unit string) valueParser {
	switch f.Logical {
	case rowmodel.LogicalBool:
		return parseBool
	case rowmodel.LogicalInt16:
		return parseInt(16, func(w arrowbatch.RowWriter, v int64) { w.Int16(int16(v)) }) //nolint:gosec // parsed at 16 bits
	case rowmodel.LogicalInt32:
		return parseInt(32, func(w arrowbatch.RowWriter, v int64) { w.Int32(int32(v)) }) //nolint:gosec // parsed at 32 bits
	case rowmodel.LogicalInt64:
		return parseInt(64, func(w arrowbatch.RowWriter, v int64) { w.Int64(v) })
	case rowmodel.LogicalFloat32:
		return parseFloat(32, func(w arrowbatch.RowWriter, v float64) { w.Float32(float32(v)) })
	case rowmodel.LogicalFloat64:
		return parseFloat(64, func(w arrowbatch.RowWriter, v float64) { w.Float64(v) })
	case rowmodel.LogicalDecimal:
		if f.Precision > 0 {
			return parseFixedDecimal(f.Precision, f.Scale, rounding)
		}
		return parseNumberText
	case rowmodel.LogicalJSON:
		return parseJSON
	case rowmodel.LogicalDate:
		return parseDate
	case rowmodel.LogicalTime:
		return parseTime
	case rowmodel.LogicalTimestamp, rowmodel.LogicalTimestampTZ:
		return parseTimestampUnit(unit)
	default: // string, uuid, unknown
		return parseString
	}
}

func parseBool(w arrowbatch.RowWriter, raw json.RawMessage) error {
	switch string(raw) {
	case "true", `"true"`:
		w.Bool(true)
	case "false", `"false"`:
		w.Bool(false)
	default:
		return fmt.Errorf("%s is not a boolean", raw)
	}
	return nil
}

// unquoted returns a JSON string's contents, or the raw text of any other value.
func unquoted(raw json.RawMessage) (string, error) {
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", err
		}
		return s, nil
	}
	return string(raw), nil
}

func parseInt(bits int, set func(arrowbatch.RowWriter, int64)) valueParser {
	return func(w arrowbatch.RowWriter, raw json.RawMessage) error {
		s, err := unquoted(raw)
		if err != nil {
			return err
		}
		v, err := strconv.ParseInt(s, 10, bits)
		if err != nil {
			return err
		}
		set(w, v)
		return nil
	}
}

func parseFloat(bits int, set func(arrowbatch.RowWriter, float64)) valueParser {
	return func(w arrowbatch.RowWriter, raw json.RawMessage) error {
		s, err := unquoted(raw)
		if err != nil {
			return err
		}
		v, err := strconv.ParseFloat(s, bits)
		if err != nil {
			return err
		}
		set(w, v)
		return nil
	}
}

// parseNumberText keeps an unbounded decimal as its digits. A JSON number in
// exponent form (1e5) is spelled out, since the sinks' numeric parsers take
// plain digits; at that point it is a float anyway.
func parseNumberText(w arrowbatch.RowWriter, raw json.RawMessage) error {
	s, err := unquoted(raw)
	if err != nil {
		return err
	}
	if strings.ContainsAny(s, "eE") {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return fmt.Errorf("%q is not a number", s)
		}
		s = strconv.FormatFloat(f, 'f', -1, 64)
	}
	w.String(s)
	return nil
}

func parseString(w arrowbatch.RowWriter, raw json.RawMessage) error {
	s, err := unquoted(raw)
	if err != nil {
		return err
	}
	w.String(s)
	return nil
}

// parseJSON keeps the value as JSON text (a JSON string stays quoted).
func parseJSON(w arrowbatch.RowWriter, raw json.RawMessage) error {
	w.StringBytes(bytes.TrimSpace(raw))
	return nil
}

func parseDate(w arrowbatch.RowWriter, raw json.RawMessage) error {
	s, err := unquoted(raw)
	if err != nil {
		return err
	}
	days, rest, err := arrowtext.ReadDate([]byte(s))
	if err != nil || len(rest) != 0 {
		return fmt.Errorf("%q is not a date", s)
	}
	w.Date(int32(days)) //nolint:gosec // date range
	return nil
}

func parseTime(w arrowbatch.RowWriter, raw json.RawMessage) error {
	s, err := unquoted(raw)
	if err != nil {
		return err
	}
	us, rest, err := arrowtext.ReadTimeOfDay([]byte(s))
	if err != nil || len(rest) != 0 {
		return fmt.Errorf("%q is not a time", s)
	}
	w.Time(us)
	return nil
}

// parseTimestamp reads an ISO 8601 / RFC 3339 instant (or a Unix epoch number,
// seconds, milliseconds or microseconds, integer or fractional) as
// microseconds since the epoch, UTC. The epoch unit is guessed from the
// value's magnitude; a field that declares a unit uses parseTimestampUnit.
func parseTimestamp(w arrowbatch.RowWriter, raw json.RawMessage) error {
	return parseTimestampUnit("")(w, raw)
}

// parseTimestampUnit is parseTimestamp with the epoch unit fixed by the
// field's declared unit: a declared unit is used exactly, with no guessing.
// An empty unit keeps the magnitude guessing, so existing manifests behave
// the same. String values are unaffected either way.
func parseTimestampUnit(unit string) valueParser {
	return func(w arrowbatch.RowWriter, raw json.RawMessage) error {
		return parseTimestampValue(w, raw, unit)
	}
}

func parseTimestampValue(w arrowbatch.RowWriter, raw json.RawMessage, unit string) error {
	if len(raw) > 0 && raw[0] != '"' {
		f, err := strconv.ParseFloat(string(raw), 64)
		if err != nil {
			return fmt.Errorf("%s is not a timestamp", raw)
		}
		switch unit {
		case "seconds":
			f *= 1_000_000
		case "milliseconds":
			f *= 1000
		case "microseconds":
		default:
			// The number carries no declared unit, so guess it from the
			// magnitude. Each band ends where the next finer unit's values
			// for any plausible date begin: seconds reach 1e10 in November
			// 2286, while milliseconds reach it in April 1970. A single
			// threshold at 1e12 instead reads every millisecond value
			// before September 2001 as seconds.
			switch mag := math.Abs(f); {
			case mag >= 1e13: // microseconds
			case mag >= 1e10: // milliseconds
				f *= 1000
			default: // seconds
				f *= 1_000_000
			}
		}
		w.Timestamp(int64(math.Round(f)))
		return nil
	}
	s, err := unquoted(raw)
	if err != nil {
		return err
	}
	t, err := timestamps.Parse(s)
	if err != nil {
		return err
	}
	w.Timestamp(t.UnixMicro())
	return nil
}

// parseFixedDecimal keeps strict conversion by default and rounds only when declared.
func parseFixedDecimal(precision, scale int, rounding string) valueParser {
	return func(w arrowbatch.RowWriter, raw json.RawMessage) error {
		value, err := unquoted(raw)
		if err != nil {
			return err
		}
		invalid := fmt.Errorf("decimal exceeds declared precision or scale")
		if len(value) > 128 || !json.Valid([]byte(value)) {
			return invalid
		}
		if i := strings.IndexAny(value, "eE"); i >= 0 {
			exponent, err := strconv.Atoi(value[i+1:])
			if err != nil || exponent < -128 || exponent > 128 {
				return invalid
			}
		}
		number, ok := new(big.Rat).SetString(value)
		if !ok {
			return invalid
		}
		factor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
		number.Mul(number, new(big.Rat).SetInt(factor))
		if !number.IsInt() && rounding != "half_even" {
			return invalid
		}
		unscaled := new(big.Int)
		if number.IsInt() {
			unscaled.Set(number.Num())
		} else {
			remainder := new(big.Int)
			unscaled.QuoRem(number.Num(), number.Denom(), remainder)
			comparison := new(big.Int).Mul(new(big.Int).Abs(remainder), big.NewInt(2)).Cmp(number.Denom())
			if comparison > 0 || comparison == 0 && new(big.Int).Abs(unscaled).Bit(0) == 1 {
				unscaled.Add(unscaled, big.NewInt(int64(number.Sign())))
			}
		}
		if len(new(big.Int).Abs(unscaled).String()) > precision {
			return invalid
		}
		w.Decimal(decimal128.FromBigInt(unscaled))
		return nil
	}
}
