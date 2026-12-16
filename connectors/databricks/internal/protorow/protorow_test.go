package protorow

import (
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
	for i, want := range []any{true, int32(-3), int32(math.MinInt32), int64(1 << 60), float32(math.Inf(-1)), nil, "-12.34", `{"a":1}`, []byte{0, 0xff}, int32(20432), int64(1765400000000000), int64(1765400000000001)} {
		fd := fields.Get(i)
		if fd.Number() != protoreflect.FieldNumber(i+1) || string(fd.Name()) != model.Fields[i].Name {
			t.Fatalf("field %d = %d %s", i, fd.Number(), fd.Name())
		}
		got := msg.Get(fd).Interface()
		switch w := want.(type) {
		case nil:
			if f, ok := got.(float64); !ok || !math.IsNaN(f) {
				t.Fatalf("%s = %v, want NaN", fd.Name(), got)
			}
		case []byte:
			if string(got.([]byte)) != string(w) {
				t.Fatalf("%s = %v, want %v", fd.Name(), got, w)
			}
		default:
			if got != want {
				t.Fatalf("%s = %v (%T), want %v (%T)", fd.Name(), got, got, want, want)
			}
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
}
