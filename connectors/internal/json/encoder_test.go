package jsonencoder

import (
	"encoding/json"
	"hash/crc32"
	"math"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

type collect struct{ chunks []*arrowbatch.Batch }

func (c *collect) Chunk(ch *arrowbatch.Batch) error { c.chunks = append(c.chunks, ch); return nil }
func (c *collect) Drained(rowmodel.Meta, int) error { return nil }

// Exercise the full schema-to-batch path so negative scales cannot panic during encoding.
func TestEncodeNegativeDecimalScale(t *testing.T) {
	schema := arrowbatch.Schema(rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 6, Scale: -2},
	}})
	c := &collect{}
	b := arrowbatch.NewBuilder(schema, nil, arrowbatch.Options{MaxRows: 10}, c)
	for _, value := range []int64{1234, -5, 0} {
		b.Decimal(decimal128.FromI64(value))
		if err := b.EndRow(rowmodel.Meta{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	defer c.chunks[0].Release()

	encoded, _, err := NewEncoder(schema).EncodeBatch(nil, c.chunks[0].Rows())
	if err != nil {
		t.Fatal(err)
	}
	const want = "{\"amount\":123400}\n{\"amount\":-500}\n{\"amount\":0}\n"
	if string(encoded) != want {
		t.Errorf("got %q want %q", encoded, want)
	}
}

// A UTC timestamp before year 1 carries its zone on the time, not after the era.
func TestEncodeTimestampTZBeforeYearOne(t *testing.T) {
	schema := arrowbatch.Schema(rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "at", Logical: rowmodel.LogicalTimestampTZ},
	}})
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()
	at := time.Date(-43, 3, 15, 12, 0, 0, 0, time.UTC).UnixMicro()
	b.Field(0).(*array.TimestampBuilder).AppendValues([]arrow.Timestamp{arrow.Timestamp(at), 0}, nil)
	rec := b.NewRecordBatch()
	defer rec.Release()

	encoded, _, err := NewEncoder(schema).EncodeBatch(nil, rec)
	if err != nil {
		t.Fatal(err)
	}
	const want = "{\"at\":\"0044-03-15T12:00:00Z BC\"}\n{\"at\":\"1970-01-01T00:00:00Z\"}\n"
	if string(encoded) != want {
		t.Errorf("got %q want %q", encoded, want)
	}
}

// Extreme Arrow scales still encode exact JSON numbers with bounded output.
func TestEncodeExtremeDecimalScale(t *testing.T) {
	for _, test := range []struct {
		scale int
		want  string
	}{
		{math.MinInt32, "{\"amount\":1234e2147483648}\n{\"amount\":-5e2147483648}\n{\"amount\":0}\n"},
		{math.MaxInt32, "{\"amount\":1234e-2147483647}\n{\"amount\":-5e-2147483647}\n{\"amount\":0}\n"},
	} {
		schema := arrowbatch.Schema(rowmodel.Schema{Fields: []rowmodel.Field{
			{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 6, Scale: test.scale},
		}})
		c := &collect{}
		b := arrowbatch.NewBuilder(schema, nil, arrowbatch.Options{MaxRows: 10}, c)
		for _, value := range []int64{1234, -5, 0} {
			b.Decimal(decimal128.FromI64(value))
			if err := b.EndRow(rowmodel.Meta{}); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.Flush(); err != nil {
			t.Fatal(err)
		}
		defer c.chunks[0].Release()
		encoded, _, err := NewEncoder(schema).EncodeBatch(nil, c.chunks[0].Rows())
		if err != nil {
			t.Fatal(err)
		}
		if string(encoded) != test.want {
			t.Errorf("scale %d: got %q want %q", test.scale, encoded, test.want)
		}
	}
}

func TestAppendRow(t *testing.T) {
	rs := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "na\"me", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "doc", Logical: rowmodel.LogicalJSON, Nullable: true},
		{Name: "amt", Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: 2},
		{Name: "f", Logical: rowmodel.LogicalFloat64},
		{Name: "raw", Logical: rowmodel.LogicalBytes},
		{Name: "d", Logical: rowmodel.LogicalDate},
		{Name: "at", Logical: rowmodel.LogicalTimestampTZ},
		{Name: "t", Logical: rowmodel.LogicalTime},
		{Name: "ok", Logical: rowmodel.LogicalBool},
	}}
	schema := arrowbatch.Schema(rs)
	c := &collect{}
	b := arrowbatch.NewBuilder(schema, nil, arrowbatch.Options{MaxRows: 10}, c)
	b.Int64(7)
	b.String("a\tbé\x01")
	b.String(`{"k":[1,2]}`)
	b.Decimal(decimal128.FromI64(12345))
	b.Float64(math.NaN())
	b.Bytes([]byte{0, 255})
	b.Date(19723) // 2024-01-01
	b.Timestamp(1704067200_000000 + 123456)
	b.Time(3600_000000 + 5)
	b.Bool(true)
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	b.Int64(8)
	b.Null()
	b.Null()
	b.Decimal(decimal128.FromI64(-5))
	b.Float64(1.5)
	b.Bytes(nil)
	b.Date(0)
	b.Timestamp(0)
	b.Time(0)
	b.Bool(false)
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	defer c.chunks[0].Release()
	rows := c.chunks[0].Rows()
	enc := NewEncoder(schema)
	got0 := string(enc.AppendRow(nil, rows, 0))
	got1 := string(enc.AppendRow(nil, rows, 1))
	want0 := `{"id":7,"na\"me":"a\tbé\u0001","doc":{"k":[1,2]},"amt":123.45,"f":"NaN","raw":"AP8=","d":"2024-01-01","at":"2024-01-01T00:00:00.123456Z","t":"01:00:00.000005","ok":true}`
	want1 := `{"id":8,"na\"me":null,"doc":null,"amt":-0.05,"f":1.5,"raw":"","d":"1970-01-01","at":"1970-01-01T00:00:00Z","t":"00:00:00","ok":false}`
	if got0 != want0 {
		t.Errorf("row 0\n got %s\nwant %s", got0, want0)
	}
	if got1 != want1 {
		t.Errorf("row 1\n got %s\nwant %s", got1, want1)
	}
	for _, line := range []string{got0, got1} {
		if !json.Valid([]byte(line)) {
			t.Errorf("invalid JSON: %s", line)
		}
	}
	encoded, got := enc.AppendBatch(nil, rows)
	if want := crc32.Checksum(encoded, crc32.MakeTable(crc32.Castagnoli)); got != want {
		t.Fatalf("encoded CRC = %08x, want %08x", got, want)
	}
	encoded[len(encoded)-2] ^= 1
	if mutated := Checksum(encoded); mutated == got {
		t.Fatalf("mutated encoded CRC = %08x, unexpectedly matched %08x", mutated, got)
	}
	if _, err := VerifyChecksum(encoded, got); err == nil {
		t.Fatal("VerifyChecksum accepted mutated output")
	}
}
