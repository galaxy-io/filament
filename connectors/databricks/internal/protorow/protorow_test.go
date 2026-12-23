package protorow

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// decoder reads records back through the encoder's own descriptor, the way
// Zerobus does.
func decoder(t *testing.T, e *Encoder) protoreflect.MessageDescriptor {
	t.Helper()
	var desc descriptorpb.DescriptorProto
	if err := proto.Unmarshal(e.Descriptor(), &desc); err != nil {
		t.Fatal(err)
	}
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name:        proto.String("row.proto"),
		Syntax:      proto.String("proto2"),
		MessageType: []*descriptorpb.DescriptorProto{&desc},
	}, nil)
	if err != nil {
		t.Fatalf("descriptor is not valid: %v", err)
	}
	return file.Messages().Get(0)
}

func decode(t *testing.T, md protoreflect.MessageDescriptor, record []byte) *dynamicpb.Message {
	t.Helper()
	msg := dynamicpb.NewMessage(md)
	if err := proto.Unmarshal(record, msg); err != nil {
		t.Fatal(err)
	}
	return msg
}

// show prints a value with its Go type, so NaN compares equal to NaN.
func show(v any) string { return fmt.Sprintf("%T %v", v, v) }

// Every Filament type lands in the field type and form Zerobus reads into its
// Delta column, and a null leaves the field out.
func TestEncoderUsesZerobusForms(t *testing.T) {
	model := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{
		{Name: "flag", Logical: rowmodel.LogicalBool},
		{Name: "small", Logical: rowmodel.LogicalInt16},
		{Name: "count", Logical: rowmodel.LogicalInt32},
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "f", Logical: rowmodel.LogicalFloat32},
		{Name: "ratio", Logical: rowmodel.LogicalFloat64},
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: 2},
		{Name: "doc", Logical: rowmodel.LogicalJSON},
		{Name: "raw", Logical: rowmodel.LogicalBytes},
		{Name: "day", Logical: rowmodel.LogicalDate},
		{Name: "at", Logical: rowmodel.LogicalTimestampTZ},
		{Name: "at_ntz", Logical: rowmodel.LogicalTimestamp},
		{Name: "name", Logical: rowmodel.LogicalString, Nullable: true},
	}}
	schema := arrowbatch.Schema(model)
	rb := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer rb.Release()
	rb.Field(0).(*array.BooleanBuilder).Append(true)
	rb.Field(1).(*array.Int16Builder).Append(-3)
	rb.Field(2).(*array.Int32Builder).Append(math.MinInt32)
	rb.Field(3).(*array.Int64Builder).Append(1 << 60)
	rb.Field(4).(*array.Float32Builder).Append(float32(math.Inf(-1)))
	rb.Field(5).(*array.Float64Builder).Append(math.NaN())
	rb.Field(6).(*array.Decimal128Builder).Append(decimal128.FromI64(-1234))
	rb.Field(7).(*array.StringBuilder).Append(`{"a":1}`)
	rb.Field(8).(*array.BinaryBuilder).Append([]byte{0, 0xff})
	rb.Field(9).(*array.Date32Builder).Append(arrow.Date32(20432))
	rb.Field(10).(*array.TimestampBuilder).Append(arrow.Timestamp(1765400000000000))
	rb.Field(11).(*array.TimestampBuilder).Append(arrow.Timestamp(1765400000000001))
	rb.Field(12).AppendNull()
	rec := rb.NewRecord()
	defer rec.Release()

	enc, err := New(schema)
	if err != nil {
		t.Fatal(err)
	}
	record, err := enc.AppendRow(nil, rec, 0)
	if err != nil {
		t.Fatal(err)
	}
	md := decoder(t, enc)
	msg := decode(t, md, record)
	fields := md.Fields()
	for i, want := range []any{true, int32(-3), int32(math.MinInt32), int64(1 << 60), float32(math.Inf(-1)), math.NaN(), "-12.34", `{"a":1}`, []byte{0, 0xff}, int32(20432), int64(1765400000000000), int64(1765400000000001)} {
		fd := fields.Get(i)
		if fd.Number() != protoreflect.FieldNumber(i+1) || string(fd.Name()) != model.Fields[i].Name {
			t.Fatalf("field %d = %d %s", i, fd.Number(), fd.Name())
		}
		if got, w := show(msg.Get(fd).Interface()), show(want); !msg.Has(fd) || got != w {
			t.Fatalf("%s = %s (set %v), want %s", fd.Name(), got, msg.Has(fd), w)
		}
	}
	name := fields.ByName("name")
	if msg.Has(name) || name.Cardinality() != protoreflect.Optional {
		t.Fatalf("null name: set %v, cardinality %v", msg.Has(name), name.Cardinality())
	}
	if id := fields.ByName("id"); id.Cardinality() != protoreflect.Required {
		t.Fatalf("non-nullable id has cardinality %v", id.Cardinality())
	}
}

// Zero values of nullable columns are written, so they don't land as NULL, and
// invalid UTF-8 becomes U+FFFD, since Zerobus refuses a string that isn't UTF-8.
func TestEncoderWritesZeroValuesAndValidText(t *testing.T) {
	model := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{
		{Name: "flag", Logical: rowmodel.LogicalBool, Nullable: true},
		{Name: "count", Logical: rowmodel.LogicalInt32, Nullable: true},
		{Name: "ratio", Logical: rowmodel.LogicalFloat64, Nullable: true},
		{Name: "note", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "raw", Logical: rowmodel.LogicalBytes, Nullable: true},
	}}
	schema := arrowbatch.Schema(model)
	rb := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer rb.Release()
	rb.Field(0).(*array.BooleanBuilder).AppendValues([]bool{false, true}, nil)
	rb.Field(1).(*array.Int32Builder).AppendValues([]int32{0, 1}, nil)
	rb.Field(2).(*array.Float64Builder).AppendValues([]float64{0, 1}, nil)
	rb.Field(3).(*array.StringBuilder).AppendValues([]string{"", "a\xffb\xc3"}, nil)
	rb.Field(4).(*array.BinaryBuilder).AppendValues([][]byte{{}, {1}}, nil)
	rec := rb.NewRecord()
	defer rec.Release()
	enc, err := New(schema)
	if err != nil {
		t.Fatal(err)
	}
	md := decoder(t, enc)
	zero, err := enc.AppendRow(nil, rec, 0)
	if err != nil {
		t.Fatal(err)
	}
	msg := decode(t, md, zero)
	for i := range model.Fields {
		if fd := md.Fields().Get(i); !msg.Has(fd) {
			t.Fatalf("zero %s left out of the record", fd.Name())
		}
	}
	text, err := enc.AppendRow(nil, rec, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := decode(t, md, text).Get(md.Fields().ByName("note")).String(); got != "a\uFFFDb\uFFFD" {
		t.Fatalf("note = %q, want the invalid bytes as U+FFFD", got)
	}
}

// A null in a non-nullable column fails, an all-null row is an empty record,
// and a type with no Delta equivalent fails before any row.
func TestEncoderEdges(t *testing.T) {
	schema := arrowbatch.Schema(rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "note", Logical: rowmodel.LogicalString, Nullable: true},
	}})
	rb := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer rb.Release()
	rb.Field(0).AppendNull()
	rb.Field(1).AppendNull()
	rec := rb.NewRecord()
	defer rec.Release()
	enc, err := New(schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.AppendRow(nil, rec, 0); err == nil || !strings.Contains(err.Error(), `column "id"`) {
		t.Fatalf("null id = %v", err)
	}

	nullable := arrowbatch.Schema(rowmodel.Schema{Fields: []rowmodel.Field{{Name: "note", Logical: rowmodel.LogicalString, Nullable: true}}})
	nb := array.NewRecordBuilder(memory.DefaultAllocator, nullable)
	defer nb.Release()
	nb.Field(0).AppendNull()
	nrec := nb.NewRecord()
	defer nrec.Release()
	nenc, err := New(nullable)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := nenc.AppendRow(nil, nrec, 0); err != nil || len(got) != 0 {
		t.Fatalf("all-null row = %v, %v, want an empty record", got, err)
	}

	if _, err := New(arrowbatch.Schema(rowmodel.Schema{Fields: []rowmodel.Field{{Name: "t", Logical: rowmodel.LogicalTime}}})); err == nil {
		t.Fatal("time of day accepted")
	}
	if _, err := New(arrow.NewSchema([]arrow.Field{{Name: "big", Type: arrow.BinaryTypes.LargeString}}, nil)); err == nil {
		t.Fatal("an Arrow type the sink never produces accepted")
	}
	for name, ok := range map[string]bool{"_id": true, "a1_B": true, "order-id": false, "full name": false, "2fa": false, "naïve": false, "": false} {
		_, err := New(arrow.NewSchema([]arrow.Field{{Name: name, Type: arrow.PrimitiveTypes.Int64}}, nil))
		if ok != (err == nil) || (!ok && !errors.Is(err, ErrColumnName)) {
			t.Fatalf("column %q: %v", name, err)
		}
	}
}
