// Package protorow encodes Filament Arrow rows as the protobuf records a
// Zerobus stream ingests.
//
// A record is a proto2 message with one field per column, named after the
// column and numbered from 1 in column order. Zerobus matches the fields to the
// Delta table's columns by name, so the descriptor comes from the Arrow schema
// that the sink checks against the table. The field types are the ones Zerobus
// gives each Delta type: SMALLINT, INT and DATE are int32, BIGINT, TIMESTAMP and
// TIMESTAMP_NTZ are int64, DECIMAL is a string of decimal text, BINARY is bytes,
// and every column that lands as STRING is a string. DATE counts days and both
// timestamps count microseconds since the epoch. A protobuf string must be valid
// UTF-8, so each invalid byte of a string becomes U+FFFD, as in Filament's JSON.
package protorow

import (
	"errors"
	"fmt"
	"math"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/galaxy-io/filament/internal/arrowtext"
)

// messageName names the record message. Zerobus reads the fields, not the name.
const messageName = "Row"

// ErrColumnName reports a column whose name can't be a protobuf field name.
// Zerobus supports only ASCII letters, digits and underscores there, and a
// protobuf name doesn't start with a digit.
var ErrColumnName = errors.New("column name is not a protobuf field name")

// appendValue appends one non-null value of a column in its wire form.
type appendValue func(dst []byte, col arrow.Array, i int) []byte

// column is how one Arrow column becomes a record field.
type column struct {
	name     string
	required bool
	tag      []byte
	value    appendValue
}

// Encoder writes the rows of one Arrow schema as protobuf records.
type Encoder struct {
	descriptor []byte
	columns    []column
}

// New prepares the encoder and the record descriptor for schema. A column with
// no Delta equivalent fails here, before any row is sent, and so does one whose
// name is not a protobuf field name, with ErrColumnName.
func New(schema *arrow.Schema) (*Encoder, error) {
	desc := &descriptorpb.DescriptorProto{Name: proto.String(messageName)}
	e := &Encoder{columns: make([]column, schema.NumFields())}
	for i, f := range schema.Fields() {
		if !fieldName(f.Name) {
			return nil, fmt.Errorf("column %q: %w", f.Name, ErrColumnName)
		}
		typ, value, err := valueFor(f)
		if err != nil {
			return nil, fmt.Errorf("column %q: %w", f.Name, err)
		}
		num := protowire.Number(i + 1) //nolint:gosec // bounded by the column count
		label := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
		if !f.Nullable {
			label = descriptorpb.FieldDescriptorProto_LABEL_REQUIRED
		}
		desc.Field = append(desc.Field, &descriptorpb.FieldDescriptorProto{
			Name:   proto.String(f.Name),
			Number: proto.Int32(int32(num)),
			Label:  label.Enum(),
			Type:   typ.Enum(),
		})
		e.columns[i] = column{name: f.Name, required: !f.Nullable, tag: protowire.AppendTag(nil, num, wireType(typ)), value: value}
	}
	b, err := proto.Marshal(desc)
	if err != nil {
		return nil, fmt.Errorf("record descriptor: %w", err)
	}
	e.descriptor = b
	return e, nil
}

// Descriptor returns the serialized DescriptorProto of the records, the one a
// Zerobus stream of protobuf records opens with.
func (e *Encoder) Descriptor() []byte { return e.descriptor }

// AppendRow appends row i of rows as one record. A null leaves its field out,
// and a null in a non-nullable column fails, since Zerobus would refuse the
// record.
func (e *Encoder) AppendRow(dst []byte, rows arrow.RecordBatch, i int) ([]byte, error) {
	for c, values := range rows.Columns() {
		col := e.columns[c]
		if values.IsNull(i) {
			if col.required {
				return nil, fmt.Errorf("column %q: null in a non-nullable column", col.name)
			}
			continue
		}
		dst = append(dst, col.tag...)
		dst = col.value(dst, values, i)
	}
	return dst, nil
}

func valueFor(f arrow.Field) (descriptorpb.FieldDescriptorProto_Type, appendValue, error) {
	switch f.Type.ID() {
	case arrow.BOOL:
		return descriptorpb.FieldDescriptorProto_TYPE_BOOL, func(dst []byte, col arrow.Array, i int) []byte {
			return protowire.AppendVarint(dst, protowire.EncodeBool(col.(*array.Boolean).Value(i)))
		}, nil
	case arrow.INT16:
		return descriptorpb.FieldDescriptorProto_TYPE_INT32, func(dst []byte, col arrow.Array, i int) []byte {
			return appendInt(dst, int64(col.(*array.Int16).Value(i)))
		}, nil
	case arrow.INT32:
		return descriptorpb.FieldDescriptorProto_TYPE_INT32, func(dst []byte, col arrow.Array, i int) []byte {
			return appendInt(dst, int64(col.(*array.Int32).Value(i)))
		}, nil
	case arrow.INT64:
		return descriptorpb.FieldDescriptorProto_TYPE_INT64, func(dst []byte, col arrow.Array, i int) []byte {
			return appendInt(dst, col.(*array.Int64).Value(i))
		}, nil
	case arrow.FLOAT32:
		return descriptorpb.FieldDescriptorProto_TYPE_FLOAT, func(dst []byte, col arrow.Array, i int) []byte {
			return protowire.AppendFixed32(dst, math.Float32bits(col.(*array.Float32).Value(i)))
		}, nil
	case arrow.FLOAT64:
		return descriptorpb.FieldDescriptorProto_TYPE_DOUBLE, func(dst []byte, col arrow.Array, i int) []byte {
			return protowire.AppendFixed64(dst, math.Float64bits(col.(*array.Float64).Value(i)))
		}, nil
	case arrow.DECIMAL128:
		scale := int(f.Type.(*arrow.Decimal128Type).Scale)
		return descriptorpb.FieldDescriptorProto_TYPE_STRING, func(dst []byte, col arrow.Array, i int) []byte {
			var text [maxDecimalText]byte
			return protowire.AppendBytes(dst, arrowtext.AppendDecimal(text[:0], col.(*array.Decimal128).Value(i), scale))
		}, nil
	case arrow.STRING:
		return descriptorpb.FieldDescriptorProto_TYPE_STRING, func(dst []byte, col arrow.Array, i int) []byte {
			return appendText(dst, col.(*array.String).Value(i))
		}, nil
	case arrow.BINARY:
		return descriptorpb.FieldDescriptorProto_TYPE_BYTES, func(dst []byte, col arrow.Array, i int) []byte {
			return protowire.AppendBytes(dst, col.(*array.Binary).Value(i))
		}, nil
	case arrow.DATE32:
		return descriptorpb.FieldDescriptorProto_TYPE_INT32, func(dst []byte, col arrow.Array, i int) []byte {
			return appendInt(dst, int64(col.(*array.Date32).Value(i)))
		}, nil
	case arrow.TIMESTAMP:
		if unit := f.Type.(*arrow.TimestampType).Unit; unit != arrow.Microsecond {
			return 0, nil, fmt.Errorf("timestamp unit %s, want microseconds", unit)
		}
		return descriptorpb.FieldDescriptorProto_TYPE_INT64, func(dst []byte, col arrow.Array, i int) []byte {
			return appendInt(dst, int64(col.(*array.Timestamp).Value(i)))
		}, nil
	case arrow.TIME64:
		return 0, nil, fmt.Errorf("a time of day has no Delta equivalent for Zerobus")
	default:
		return 0, nil, fmt.Errorf("type %s has no Zerobus record form", f.Type)
	}
}

// maxDecimalText bounds the decimal text of a Decimal128: a sign, 39 digits, a
// point and a leading zero, or up to 38 more zeros for a negative scale.
const maxDecimalText = 80

// appendInt appends v in the int32 and int64 wire form: its two's complement
// as a varint.
func appendInt(dst []byte, v int64) []byte {
	return protowire.AppendVarint(dst, uint64(v)) //nolint:gosec // two's complement is the wire form
}

// appendText appends s as a string value, with each invalid UTF-8 byte
// replaced by U+FFFD.
func appendText(dst []byte, s string) []byte {
	if utf8.ValidString(s) {
		return protowire.AppendString(dst, s)
	}
	valid := make([]byte, 0, len(s)+8)
	for _, r := range s {
		valid = utf8.AppendRune(valid, r)
	}
	return protowire.AppendBytes(dst, valid)
}

// fieldName reports whether name is a protobuf field name Zerobus supports: an
// ASCII letter or underscore, then letters, digits and underscores.
func fieldName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '_', 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
		case '0' <= c && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// wireType is the wire encoding of a scalar field type.
func wireType(t descriptorpb.FieldDescriptorProto_Type) protowire.Type {
	switch t {
	case descriptorpb.FieldDescriptorProto_TYPE_FLOAT:
		return protowire.Fixed32Type
	case descriptorpb.FieldDescriptorProto_TYPE_DOUBLE:
		return protowire.Fixed64Type
	case descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_TYPE_BYTES:
		return protowire.BytesType
	default:
		return protowire.VarintType
	}
}
