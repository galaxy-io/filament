package zerobus

import (
	"encoding/base64"
	"fmt"
	"math"
	"strconv"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	jsonencoder "github.com/galaxy-io/filament/connectors/internal/json"
	"github.com/galaxy-io/filament/internal/arrowtext"
)

// jsonValue appends one non-null value of a column as JSON.
type jsonValue func(dst []byte, col arrow.Array, i int) ([]byte, error)

// rowEncoder renders Arrow rows as the JSON records of the persistent streams
// earlier releases created. The server reads them against the Delta table:
// DATE is days since
// the epoch, TIMESTAMP and TIMESTAMP_NTZ are microseconds since the epoch,
// DECIMAL is decimal text, BINARY is base64, and every column that lands as
// STRING, JSON included, is a JSON string.
type rowEncoder struct {
	keys []string
	vals []jsonValue
}

// newRowEncoder prepares the renderer for one Filament Arrow schema. A column
// with no Delta equivalent fails here, before any row is sent.
func newRowEncoder(schema *arrow.Schema) (*rowEncoder, error) {
	e := &rowEncoder{keys: make([]string, schema.NumFields()), vals: make([]jsonValue, schema.NumFields())}
	for i, field := range schema.Fields() {
		value, err := jsonValueFor(field)
		if err != nil {
			return nil, err
		}
		e.keys[i] = string(jsonencoder.AppendString(nil, field.Name)) + ":"
		e.vals[i] = value
	}
	return e, nil
}

// AppendRow appends row i of rows as one JSON object.
func (e *rowEncoder) AppendRow(dst []byte, rows arrow.RecordBatch, i int) ([]byte, error) {
	dst = append(dst, '{')
	for column, values := range rows.Columns() {
		if column > 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, e.keys[column]...)
		if values.IsNull(i) {
			dst = append(dst, "null"...)
			continue
		}
		var err error
		if dst, err = e.vals[column](dst, values, i); err != nil {
			return nil, fmt.Errorf("column %q: %w", rows.ColumnName(column), err)
		}
	}
	return append(dst, '}'), nil
}

func jsonValueFor(f arrow.Field) (jsonValue, error) {
	switch f.Type.ID() {
	case arrow.BOOL:
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			return strconv.AppendBool(dst, col.(*array.Boolean).Value(i)), nil
		}, nil
	case arrow.INT16:
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			return strconv.AppendInt(dst, int64(col.(*array.Int16).Value(i)), 10), nil
		}, nil
	case arrow.INT32:
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			return strconv.AppendInt(dst, int64(col.(*array.Int32).Value(i)), 10), nil
		}, nil
	case arrow.INT64:
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			return strconv.AppendInt(dst, col.(*array.Int64).Value(i), 10), nil
		}, nil
	case arrow.FLOAT32:
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			return appendFloat(dst, float64(col.(*array.Float32).Value(i)), 32), nil
		}, nil
	case arrow.FLOAT64:
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			return appendFloat(dst, col.(*array.Float64).Value(i), 64), nil
		}, nil
	case arrow.DECIMAL128:
		scale := int(f.Type.(*arrow.Decimal128Type).Scale)
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			dst = append(dst, '"')
			dst = arrowtext.AppendDecimal(dst, col.(*array.Decimal128).Value(i), scale)
			return append(dst, '"'), nil
		}, nil
	case arrow.STRING:
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			return jsonencoder.AppendString(dst, col.(*array.String).Value(i)), nil
		}, nil
	case arrow.BINARY:
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			dst = append(dst, '"')
			dst = base64.StdEncoding.AppendEncode(dst, col.(*array.Binary).Value(i))
			return append(dst, '"'), nil
		}, nil
	case arrow.DATE32:
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			return strconv.AppendInt(dst, int64(col.(*array.Date32).Value(i)), 10), nil
		}, nil
	case arrow.TIMESTAMP:
		if unit := f.Type.(*arrow.TimestampType).Unit; unit != arrow.Microsecond {
			return nil, fmt.Errorf("column %q: timestamp unit %s, want microseconds", f.Name, unit)
		}
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			return strconv.AppendInt(dst, int64(col.(*array.Timestamp).Value(i)), 10), nil
		}, nil
	case arrow.TIME64:
		return nil, fmt.Errorf("column %q: a time of day has no Delta equivalent for Zerobus", f.Name)
	default:
		return func(dst []byte, col arrow.Array, i int) ([]byte, error) {
			return jsonencoder.AppendString(dst, col.ValueStr(i)), nil
		}, nil
	}
}

// appendFloat appends a float as a JSON number. JSON has no NaN or infinity,
// so those go as the strings Zerobus reads into DOUBLE and FLOAT columns.
func appendFloat(dst []byte, v float64, bits int) []byte {
	switch {
	case math.IsNaN(v):
		return append(dst, `"NaN"`...)
	case math.IsInf(v, 1):
		return append(dst, `"Infinity"`...)
	case math.IsInf(v, -1):
		return append(dst, `"-Infinity"`...)
	}
	return strconv.AppendFloat(dst, v, 'g', -1, bits)
}
