package postgres

import (
	"math"
	"slices"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/internal/arrowtext"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestTextForms(t *testing.T) {
	cases := []struct {
		fn   func(dst, src []byte) ([]byte, error)
		src  []byte
		want string
	}{
		{textBool, []byte{1}, "t"},
		{textInt4, be32(-7), "-7"},
		{textFloat8, f64(0.1), "0.1"},
		{textFloat8, f64(math.Inf(-1)), "-Infinity"},
		{textNumeric, numericWire(0, -1, 4, 500), "0.0500"},
		{textNumeric, numericWire(numericNeg, 0, 0, 5), "-5"},
		{textNumeric, numericWire(numericNaN, 0, 0), "NaN"},
		{textDate, be32(0), "2000-01-01"},
		{textDate, be32(-730119), "0001-01-01"},
		{textDate, be32(-730120), "0001-12-31 BC"},
		{textDate, be32(math.MaxInt32), "infinity"},
		{textTimestamp, be64(arrowtext.MicrosPerDay + 3661_500000), "2000-01-02 01:01:01.5"},
		{textTimestamptz, be64(0), "2000-01-01 00:00:00+00"},
		{textTime, be64(arrowtext.MicrosPerHour*13 + 5), "13:00:00.000005"},
		{textBytea, []byte{0, 255}, `\x00ff`},
	}
	for _, c := range cases {
		got, err := c.fn(nil, c.src)
		if err != nil {
			t.Errorf("%s: %v", c.want, err)
			continue
		}
		if string(got) != c.want {
			t.Errorf("got %q want %q", got, c.want)
		}
	}
}

func TestTextDecode(t *testing.T) {
	rs := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "amt", Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: 2},
		{Name: "d", Logical: rowmodel.LogicalDate},
		{Name: "at", Logical: rowmodel.LogicalTimestampTZ},
		{Name: "ts", Logical: rowmodel.LogicalTimestamp},
		{Name: "tm", Logical: rowmodel.LogicalTime},
		{Name: "raw", Logical: rowmodel.LogicalBytes},
		{Name: "ok", Logical: rowmodel.LogicalBool},
	}}
	oids := []uint32{pgtype.Int8OID, pgtype.NumericOID, pgtype.DateOID, pgtype.TimestamptzOID, pgtype.TimestampOID, pgtype.TimeOID, pgtype.ByteaOID, pgtype.BoolOID}
	texts := []string{"42", "1.5", "2024-03-01", "2024-03-01 12:00:00.25+02", "0001-01-01 00:00:00 BC", "23:59:59.999999", `\xdead`, "f"}
	c := &collect{}
	b := arrowbatch.NewBuilder(arrowbatch.Schema(rs), nil, arrowbatch.Options{MaxRows: 10}, c)
	for i, f := range rs.Fields {
		pt, _ := typeFor(oids[i], f)
		if err := pt.fromText(b, []byte(texts[i])); err != nil {
			t.Fatalf("%s: %v", f.Name, err)
		}
	}
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	defer c.chunks[0].Release()
	rows := c.chunks[0].Rows()
	if got := rows.Column(1).(*array.Decimal128).Value(0).ToString(2); got != "1.50" {
		t.Errorf("amt = %s", got)
	}
	if got := int32(rows.Column(2).(*array.Date32).Value(0)); got != 19783 {
		t.Errorf("d = %d", got)
	}
	// 12:00:00.25 at +02 is 10:00:00.25 UTC.
	wantAt := (19783*24+10)*arrowtext.MicrosPerHour + 250000
	if got := int64(rows.Column(3).(*array.Timestamp).Value(0)); got != wantAt {
		t.Errorf("at = %d want %d", got, wantAt)
	}
	// 1 BC is proleptic year 0.
	if got := int64(rows.Column(4).(*array.Timestamp).Value(0)); got != arrowtext.DateToDays(0, 1, 1)*arrowtext.MicrosPerDay {
		t.Errorf("ts = %d", got)
	}
	if got := int64(rows.Column(5).(*array.Time64).Value(0)); got != arrowtext.MicrosPerDay-1 {
		t.Errorf("tm = %d", got)
	}
	if got := rows.Column(6).(*array.Binary).Value(0); string(got) != "\xde\xad" {
		t.Errorf("raw = %x", got)
	}
	if rows.Column(7).(*array.Boolean).Value(0) {
		t.Errorf("ok should be false")
	}
}

// TestTextDecodeFiveDigitYear reads a year past 9999, which Postgres prints
// with five digits in pgoutput text (and textDate renders the same way).
func TestTextDecodeFiveDigitYear(t *testing.T) {
	rs := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "d", Logical: rowmodel.LogicalDate},
		{Name: "at", Logical: rowmodel.LogicalTimestampTZ},
	}}
	oids := []uint32{pgtype.DateOID, pgtype.TimestamptzOID}
	texts := []string{"10000-01-01", "10000-01-01 12:00:00+00"}
	c := &collect{}
	b := arrowbatch.NewBuilder(arrowbatch.Schema(rs), nil, arrowbatch.Options{MaxRows: 1}, c)
	for i, f := range rs.Fields {
		pt, _ := typeFor(oids[i], f)
		if err := pt.fromText(b, []byte(texts[i])); err != nil {
			t.Fatalf("%s: %v", f.Name, err)
		}
	}
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	defer c.chunks[0].Release()
	rows := c.chunks[0].Rows()
	days := arrowtext.DateToDays(10000, 1, 1)
	if got := int64(rows.Column(0).(*array.Date32).Value(0)); got != days {
		t.Errorf("d = %d want %d", got, days)
	}
	if got, want := int64(rows.Column(1).(*array.Timestamp).Value(0)), days*arrowtext.MicrosPerDay+12*arrowtext.MicrosPerHour; got != want {
		t.Errorf("at = %d want %d", got, want)
	}
}

// TestDecDecimal covers the wire forms Postgres actually sends: trailing zero
// groups stripped (50000.00 is one group at weight 1), fraction groups past the
// scale, and the extremes of a 38-digit column.
func TestDecDecimal(t *testing.T) {
	cases := []struct {
		name  string
		scale int32
		src   []byte
		want  string // decimal128 rendered at scale; "" for null
		bad   bool
	}{
		{"1.50", 2, numericWire(0, 0, 2, 1, 5000), "1.50", false},
		{"50000.00 one group", 2, numericWire(0, 1, 2, 5), "50000.00", false},
		{"12340000.00 two groups", 2, numericWire(0, 1, 2, 1234), "12340000.00", false},
		{"0.0001 scale 4", 4, numericWire(0, -1, 4, 1), "0.0001", false},
		{"0.05 scale 2", 2, numericWire(0, -1, 2, 500), "0.05", false},
		{"-123456.000", 3, numericWire(numericNeg, 1, 3, 12, 3456), "-123456.000", false},
		{"zero", 2, numericWire(0, 0, 2), "0.00", false},
		{"zero scale 36", 36, numericWire(0, 0, 36), "0.000000000000000000000000000000000000", false},
		{"1.5 in scale 4", 4, numericWire(0, 0, 1, 1, 5000), "1.5000", false},
		{"38 digits", 2, numericWire(0, 8, 2, 9999, 9999, 9999, 9999, 9999, 9999, 9999, 9999, 9999, 9900), "999999999999999999999999999999999999.99", false},
		{"NaN is null", 2, numericWire(numericNaN, 0, 0), "", false},
		{"too many fraction digits", 2, numericWire(0, 0, 3, 1, 5050), "", true},
		{"infinity", 2, numericWire(numericPInf, 0, 0), "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rs := rowmodel.Schema{Fields: []rowmodel.Field{{Name: "v", Logical: rowmodel.LogicalDecimal, Precision: 38, Scale: int(c.scale), Nullable: true}}}
			col := &collect{}
			b := arrowbatch.NewBuilder(arrowbatch.Schema(rs), nil, arrowbatch.Options{MaxRows: 1}, col)
			err := decDecimal(c.scale)(b, c.src)
			if c.bad {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := b.EndRow(rowmodel.Meta{}); err != nil {
				t.Fatal(err)
			}
			defer col.chunks[0].Release()
			arr := col.chunks[0].Rows().Column(0).(*array.Decimal128)
			if c.want == "" {
				if !arr.IsNull(0) {
					t.Fatalf("want null, got %s", arr.Value(0).ToString(c.scale))
				}
				// The null stands in for a value, so conformance must hear of it.
				want := []arrowbatch.Flag{{Column: "v", Rule: conform.RuleDecimalNaN, Values: 1}}
				if got := col.chunks[0].Flagged; !slices.Equal(got, want) {
					t.Fatalf("flagged %+v, want %+v", got, want)
				}
				return
			}
			if got := arr.Value(0).ToString(c.scale); got != c.want {
				t.Fatalf("got %s want %s", got, c.want)
			}
		})
	}
}

// stubTimeWriter implements arrowbatch.RowWriter for unit testing parseTime,
// recording the value it writes.
type stubTimeWriter struct {
	timeVal int64
	wrote   bool
}

func (s *stubTimeWriter) Null()                      {}
func (s *stubTimeWriter) NullBecause(string)         {}
func (s *stubTimeWriter) Bool(bool)                  {}
func (s *stubTimeWriter) Int16(int16)                {}
func (s *stubTimeWriter) Int32(int32)                {}
func (s *stubTimeWriter) Int64(int64)                {}
func (s *stubTimeWriter) Float32(float32)            {}
func (s *stubTimeWriter) Float64(float64)            {}
func (s *stubTimeWriter) Decimal(decimal128.Num)     {}
func (s *stubTimeWriter) String(string)              {}
func (s *stubTimeWriter) StringBytes([]byte)         {}
func (s *stubTimeWriter) Bytes([]byte)               {}
func (s *stubTimeWriter) Date(int32)                 {}
func (s *stubTimeWriter) Time(v int64)               { s.timeVal = v; s.wrote = true }
func (s *stubTimeWriter) Timestamp(int64)            {}
func (s *stubTimeWriter) EndRow(rowmodel.Meta) error { return nil }
func (s *stubTimeWriter) Flush() error               { return nil }
func (s *stubTimeWriter) Drain(rowmodel.Meta) error  { return nil }
func (s *stubTimeWriter) Close() error               { return nil }

var _ arrowbatch.RowWriter = (*stubTimeWriter)(nil)

// TestParseTime verifies that the text path takes 24:00:00 as a full day,
// matching the binary path, and stays strict about every other value past
// the end of the day.
func TestParseTime(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    int64
		wantErr bool
	}{
		{name: "end of day at 24:00:00", input: "24:00:00", want: arrowtext.MicrosPerDay},
		{name: "ordinary time", input: "13:00:00.000005", want: arrowtext.MicrosPerHour*13 + 5},
		{name: "past the end of the day", input: "24:00:01", wantErr: true},
		{name: "minute out of range", input: "12:60:00", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &stubTimeWriter{}
			err := parseTime(w, []byte(tt.input))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !w.wrote || w.timeVal != tt.want {
				t.Fatalf("got %d, want %d", w.timeVal, tt.want)
			}
		})
	}
}
