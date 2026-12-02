package sqlserver

import (
	"bytes"
	"fmt"
	"maps"
	"math"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestColumnType(t *testing.T) {
	for _, tc := range []struct {
		field rowmodel.Field
		want  string
	}{
		{rowmodel.Field{Logical: rowmodel.LogicalString}, "nvarchar(max)"},
		{rowmodel.Field{Logical: rowmodel.LogicalBytes}, "varbinary(max)"},
		{rowmodel.Field{Logical: rowmodel.LogicalDecimal, Precision: 15, Scale: 2}, "decimal(15,2)"},
		{rowmodel.Field{Logical: rowmodel.LogicalDecimal}, "nvarchar(max)"},
		{rowmodel.Field{Logical: rowmodel.LogicalDecimal, Precision: 50, Scale: 2}, "nvarchar(max)"},
		{rowmodel.Field{Logical: rowmodel.LogicalDecimal, Precision: 2, Scale: 2}, "decimal(2,2)"},
		{rowmodel.Field{Logical: rowmodel.LogicalDecimal, Precision: 2, Scale: 3}, "nvarchar(max)"},
		{rowmodel.Field{Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: -2}, "nvarchar(max)"},
		{rowmodel.Field{Logical: rowmodel.LogicalTimestampTZ}, "datetimeoffset(6)"},
		{rowmodel.Field{Logical: rowmodel.LogicalUUID}, "uniqueidentifier"},
		{rowmodel.Field{Logical: rowmodel.LogicalJSON}, "nvarchar(max)"},
	} {
		if got := columnType(tc.field, false); got != tc.want {
			t.Errorf("columnType(%s) = %q, want %q", tc.field.Logical, got, tc.want)
		}
	}
}

func TestColumnTypeSameEngine(t *testing.T) {
	for _, tc := range []struct {
		native  string
		logical rowmodel.LogicalType
		want    string
	}{
		{"varchar(44)", rowmodel.LogicalString, "nvarchar(44)"},
		{"nvarchar(100)", rowmodel.LogicalString, "nvarchar(100)"},
		{"char(10)", rowmodel.LogicalString, "nvarchar(10)"},
		{"nchar(10)", rowmodel.LogicalString, "nchar(10)"},
		{"varchar(5000)", rowmodel.LogicalString, "nvarchar(max)"},
		{"text", rowmodel.LogicalString, "nvarchar(max)"},
		{"varbinary(16)", rowmodel.LogicalBytes, "varbinary(16)"},
		{"binary(8)", rowmodel.LogicalBytes, "binary(8)"},
		{"decimal(10,2)", rowmodel.LogicalDecimal, "nvarchar(max)"}, // logical decimal without precision
	} {
		f := rowmodel.Field{Logical: tc.logical, Native: tc.native}
		if got := columnType(f, true); got != tc.want {
			t.Errorf("columnType(%s, same engine) = %q, want %q", tc.native, got, tc.want)
		}
		if got, plain := columnType(f, true), columnType(f, false); !strings.HasSuffix(plain, "(max)") && got != plain {
			t.Errorf("%s: same engine changed a bounded type %q to %q", tc.native, plain, got)
		}
	}
}

func TestKeyColumnTypes(t *testing.T) {
	str := func(n string) rowmodel.Field { return rowmodel.Field{Name: n, Logical: rowmodel.LogicalString} }
	bin := func(n string) rowmodel.Field { return rowmodel.Field{Name: n, Logical: rowmodel.LogicalBytes} }
	i64 := func(n string) rowmodel.Field { return rowmodel.Field{Name: n, Logical: rowmodel.LogicalInt64} }
	uid := func(n string) rowmodel.Field { return rowmodel.Field{Name: n, Logical: rowmodel.LogicalUUID} }
	wide := rowmodel.Field{Name: "w", Logical: rowmodel.LogicalDecimal, Precision: 50}
	text := func(n int) string { return fmt.Sprintf("nvarchar(%d) COLLATE %s", n, keyCollation) }
	native := func(f rowmodel.Field, decl string) rowmodel.Field { f.Native = decl; return f }
	for _, tc := range []struct {
		name   string
		fields []rowmodel.Field
		pk     []string
		want   map[string]string
		same   bool // the schema comes from a SQL Server source
	}{
		{"one string", []rowmodel.Field{str("a")}, []string{"a"}, map[string]string{"a": text(450)}, false},
		{"one binary", []rowmodel.Field{bin("a")}, []string{"a"}, map[string]string{"a": "varbinary(900)"}, false},
		{"two strings share", []rowmodel.Field{str("a"), str("b")}, []string{"a", "b"}, map[string]string{"a": text(225), "b": text(225)}, false},
		{
			"fixed keys take their size",
			[]rowmodel.Field{i64("n"), uid("u"), str("a"), bin("b")},
			[]string{"n", "u", "a", "b"},
			map[string]string{"n": "bigint", "u": "uniqueidentifier", "a": text(219), "b": "varbinary(438)"},
			false,
		},
		{"wide decimal is text", []rowmodel.Field{wide}, []string{"w"}, map[string]string{"w": text(450)}, false},
		{"no variable keys", []rowmodel.Field{i64("n")}, []string{"n"}, map[string]string{"n": "bigint"}, false},
		{
			"known widths that fit are kept",
			[]rowmodel.Field{native(str("a"), "nvarchar(400)"), native(str("b"), "varchar(50)")},
			[]string{"a", "b"},
			map[string]string{"a": text(400), "b": text(50)},
			true,
		},
		{
			"known widths are ignored for other engines",
			[]rowmodel.Field{native(str("a"), "nvarchar(400)"), native(str("b"), "varchar(50)")},
			[]string{"a", "b"},
			map[string]string{"a": text(225), "b": text(225)},
			false,
		},
		{
			"columns without a width share the rest",
			[]rowmodel.Field{i64("n"), native(str("a"), "nchar(100)"), native(bin("b"), "binary(16)"), str("c"), bin("d")},
			[]string{"n", "a", "b", "c", "d"},
			map[string]string{"n": "bigint", "a": text(100), "b": "varbinary(16)", "c": text(169), "d": "varbinary(338)"},
			true,
		},
		{
			"known widths too wide fall back to shares",
			[]rowmodel.Field{native(str("a"), "nvarchar(400)"), native(str("b"), "nvarchar(100)")},
			[]string{"a", "b"},
			map[string]string{"a": text(225), "b": text(225)},
			true,
		},
		{
			"known widths that leave too little fall back to shares",
			[]rowmodel.Field{native(bin("a"), "varbinary(899)"), str("b")},
			[]string{"a", "b"},
			map[string]string{"a": "varbinary(450)", "b": text(225)},
			true,
		},
	} {
		got, err := keyColumnTypes(tc.fields, tc.pk, tc.same)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !maps.Equal(got, tc.want) {
			t.Errorf("%s: keyColumnTypes = %v, want %v", tc.name, got, tc.want)
		}
		// Every declared size fits the clustered index key.
		total := 0
		for _, f := range tc.fields {
			decl := got[f.Name]
			var n int
			switch {
			case strings.HasPrefix(decl, "nvarchar("):
				_, _ = fmt.Sscanf(decl, "nvarchar(%d)", &n)
				n *= 2
			case strings.HasPrefix(decl, "varbinary("):
				_, _ = fmt.Sscanf(decl, "varbinary(%d)", &n)
			default:
				n = fixedSize(f)
			}
			total += n
		}
		if total > maxKeyBytes {
			t.Errorf("%s: key declares %d bytes", tc.name, total)
		}
	}
	if _, err := keyColumnTypes([]rowmodel.Field{str("a")}, []string{"missing"}, false); err == nil {
		t.Error("missing key column accepted")
	}
}

func TestDeclaration(t *testing.T) {
	for _, tc := range []struct {
		typ                 string
		maxLen, prec, scale int
		collation, want     string
	}{
		{"nvarchar", 900, 0, 0, keyCollation, "nvarchar(450) COLLATE " + keyCollation},
		{"nvarchar", -1, 0, 0, "SQL_Latin1_General_CP1_CI_AS", "nvarchar(max) COLLATE SQL_Latin1_General_CP1_CI_AS"},
		{"varchar", 50, 0, 0, "Japanese_CI_AS", "varchar(50) COLLATE Japanese_CI_AS"},
		{"varbinary", -1, 0, 0, "", "varbinary(max)"},
		{"decimal", 9, 15, 2, "", "decimal(15,2)"},
		{"datetime2", 8, 27, 6, "", "datetime2(6)"},
		{"bigint", 8, 19, 0, "", "bigint"},
		{"UNIQUEIDENTIFIER", 16, 0, 0, "", "uniqueidentifier"},
	} {
		if got := declaration(tc.typ, tc.maxLen, tc.prec, tc.scale, tc.collation); got != tc.want {
			t.Errorf("declaration(%s) = %q, want %q", tc.typ, got, tc.want)
		}
	}
	// The sink's own key types read back as the declarations it creates, which
	// is what lets repeatedKeys trust its hash.
	keys, _ := keyColumnTypes([]rowmodel.Field{{Name: "a", Logical: rowmodel.LogicalString}}, []string{"a"}, false)
	if got := declaration("nvarchar", 900, 0, 0, keyCollation); got != keys["a"] {
		t.Errorf("live %q != created %q", got, keys["a"])
	}
}

func TestUUIDWireOrder(t *testing.T) {
	got, err := uuidWire("00112233-4455-6677-8899-aabbccddeeff")
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0x33, 0x22, 0x11, 0x00, 0x55, 0x44, 0x77, 0x66, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	if !bytes.Equal(got, want) {
		t.Fatalf("uuidWire = % x, want % x", got, want)
	}
	for _, bad := range []string{"", "00112233445566778899aabbccddeeff", "0011223-44455-6677-8899-aabbccddeeff", "zz112233-4455-6677-8899-aabbccddeeff"} {
		if _, err := uuidWire(bad); err == nil {
			t.Errorf("uuidWire(%q) accepted", bad)
		}
	}
}

func TestValueForOutOfRange(t *testing.T) {
	mem := memory.NewGoAllocator()

	ts := array.NewTimestampBuilder(mem, &arrow.TimestampType{Unit: arrow.Microsecond})
	ts.AppendValues([]arrow.Timestamp{0, arrow.Timestamp(-62135596800000000 - 1), arrow.Timestamp(1<<62 - 1)}, nil)
	tsCol := ts.NewArray()
	tsConv := valueFor(arrow.Field{Type: tsCol.DataType()}, rowmodel.LogicalTimestamp)
	if v, _ := tsConv(tsCol, 0); !v.(time.Time).Equal(time.Unix(0, 0)) {
		t.Errorf("epoch = %v", v)
	}
	for i := 1; i < 3; i++ {
		if v, _ := tsConv(tsCol, i); v != nil {
			t.Errorf("out of range timestamp %d = %v, want nil", i, v)
		}
	}

	// Out of range in the input's own unit: scaling first would wrap 1<<58
	// seconds to 0, the epoch.
	secs := array.NewTimestampBuilder(mem, &arrow.TimestampType{Unit: arrow.Second})
	secs.AppendValues([]arrow.Timestamp{0, 1 << 58, -(1 << 58)}, nil)
	secsCol := secs.NewArray()
	secsConv := valueFor(arrow.Field{Type: secsCol.DataType()}, rowmodel.LogicalTimestamp)
	if v, _ := secsConv(secsCol, 0); !v.(time.Time).Equal(time.Unix(0, 0)) {
		t.Errorf("epoch seconds = %v", v)
	}
	for i := 1; i < 3; i++ {
		if v, _ := secsConv(secsCol, i); v != nil {
			t.Errorf("out of range seconds %d = %v, want nil", i, v)
		}
	}
	// Every int64 nanosecond is in range, the largest included.
	ns := array.NewTimestampBuilder(mem, &arrow.TimestampType{Unit: arrow.Nanosecond})
	ns.AppendValues([]arrow.Timestamp{math.MaxInt64}, nil)
	nsCol := ns.NewArray()
	if v, _ := valueFor(arrow.Field{Type: nsCol.DataType()}, rowmodel.LogicalTimestamp)(nsCol, 0); v == nil {
		t.Error("largest nanosecond timestamp = nil")
	}

	f := array.NewFloat64Builder(mem)
	f.AppendValues([]float64{1.5, nan()}, nil)
	fCol := f.NewArray()
	fConv := valueFor(arrow.Field{Type: fCol.DataType()}, rowmodel.LogicalFloat64)
	if v, _ := fConv(fCol, 1); v != nil {
		t.Errorf("NaN = %v, want nil", v)
	}

	dt := &arrow.Decimal128Type{Precision: 10, Scale: 2}
	d := array.NewDecimal128Builder(mem, dt)
	d.Append(decimal128.FromI64(-12345))
	dCol := d.NewArray()
	if v, _ := valueFor(arrow.Field{Type: dt}, rowmodel.LogicalDecimal)(dCol, 0); v != "-123.45" {
		t.Errorf("decimal = %v, want -123.45", v)
	}
}

func nan() float64 { var z float64; return z / z }

func TestFoldStatements(t *testing.T) {
	stage, dedupe, fold, foldDelete := foldStatements("[dbo].[t]", []string{"[id]", "[name]"}, []int{0}, []string{"bigint", "nvarchar(max)"}, []bool{false, false})
	// The temp table names columns by position, whatever the destination's are.
	if !strings.HasPrefix(stage, "CREATE TABLE #filament_stage ([c0] bigint NOT NULL, [c1] nvarchar(max) NULL, [_filament_op] tinyint NOT NULL") {
		t.Errorf("stage DDL = %s", stage)
	}
	if !strings.Contains(dedupe, "PARTITION BY s.[c0] ORDER BY s.[_filament_ord] DESC") {
		t.Errorf("dedupe does not keep the last row: %s", dedupe)
	}
	if strings.Contains(fold, "DELETE") {
		t.Errorf("upsert fold deletes: %s", fold)
	}
	for _, part := range []string{"ON t.[id] = s.[c0]", "UPDATE SET t.[name] = s.[c1]", "INSERT ([id], [name]) VALUES (s.[c0], s.[c1])"} {
		if !strings.Contains(fold, part) {
			t.Errorf("upsert fold lacks %q:\n%s", part, fold)
		}
	}
	// Deletes run first, and the MERGE skips them, so a key whose last row is
	// a delete stays gone.
	del := strconv.Itoa(int(rowmodel.OpDelete))
	if d, m := strings.Index(foldDelete, "DELETE t FROM"), strings.Index(foldDelete, "MERGE"); d < 0 || d > m {
		t.Errorf("merge fold does not delete before it upserts:\n%s", foldDelete)
	}
	if strings.Count(foldDelete, "s.[_filament_op] <> "+del) != 2 {
		t.Errorf("merge fold does not skip deletes in both MERGE branches:\n%s", foldDelete)
	}
	// A table of keys only has nothing to update.
	_, _, keysOnly, _ := foldStatements("[dbo].[k]", []string{"[id]"}, []int{0}, []string{"bigint"}, []bool{false})
	if strings.Contains(keysOnly, "UPDATE") || strings.Contains(keysOnly, "IDENTITY_INSERT") {
		t.Errorf("keys-only fold updates: %s", keysOnly)
	}
	// Identity columns insert with IDENTITY_INSERT on and are never updated.
	_, _, ident, _ := foldStatements("[dbo].[i]", []string{"[k]", "[seq]", "[v]"}, []int{0}, []string{"bigint", "bigint", "int"}, []bool{false, true, false})
	on, merge, off := strings.Index(ident, "SET IDENTITY_INSERT [dbo].[i] ON;"), strings.Index(ident, "MERGE"), strings.Index(ident, "SET IDENTITY_INSERT [dbo].[i] OFF;")
	if on < 0 || on > merge || off < merge || strings.Contains(ident, "t.[seq] =") || !strings.Contains(ident, "UPDATE SET t.[v] = s.[c2]") {
		t.Errorf("identity fold:\n%s", ident)
	}
	// Fixed-width columns stage as variable width, except in the key.
	wide, _, _, _ := foldStatements("[dbo].[w]", []string{"[k]", "[b]", "[c]", "[n]"}, []int{0},
		[]string{"char(10) COLLATE Latin1_General_BIN2", "binary(8000)", "char(5) COLLATE Greek_CI_AS", "nchar(3)"}, []bool{false, false, false, false})
	if !strings.Contains(wide, "[c0] char(10) COLLATE Latin1_General_BIN2 NOT NULL, [c1] varbinary(8000) NULL, [c2] varchar(5) COLLATE Greek_CI_AS NULL, [c3] nvarchar(3) NULL") {
		t.Errorf("wide stage DDL = %s", wide)
	}
}

func TestRepeatedKeys(t *testing.T) {
	mem := memory.NewGoAllocator()
	// batch builds a one-column batch of keys of the given Arrow type.
	batch := func(dt arrow.DataType, values ...any) *arrowbatch.Batch {
		rb := array.NewRecordBuilder(mem, arrow.NewSchema([]arrow.Field{{Name: "k", Type: dt}}, nil))
		defer rb.Release()
		for _, v := range values {
			switch b := rb.Field(0).(type) {
			case *array.StringBuilder:
				b.Append(v.(string))
			case *array.BinaryBuilder:
				b.Append(v.([]byte))
			case *array.Int64Builder:
				b.Append(v.(int64))
			case *array.Float32Builder:
				b.Append(v.(float32))
			case *array.Float64Builder:
				b.Append(v.(float64))
			case *array.TimestampBuilder:
				b.Append(arrow.Timestamp(v.(int64)))
			case *array.Time64Builder:
				b.Append(arrow.Time64(v.(int64)))
			case *array.Decimal128Builder:
				b.Append(decimal128.FromI64(v.(int64)))
			}
		}
		return arrowbatch.NewBatch(rb.NewRecordBatch(), arrowbatch.Operations{})
	}
	tbl := func(kind keyKind, hash bool) *table {
		return &table{keyIdx: []int{0}, keyKinds: []keyKind{kind}, hashKeys: hash}
	}
	nsTS := &arrow.TimestampType{Unit: arrow.Nanosecond}
	for _, tc := range []struct {
		name string
		tbl  *table
		b    *arrowbatch.Batch
		want bool
	}{
		{"distinct text", tbl(keyText, true), batch(arrow.BinaryTypes.String, "a", "b", "A"), false},
		{"repeated text", tbl(keyText, true), batch(arrow.BinaryTypes.String, "a", "b", "a"), true},
		{"trailing spaces are one key", tbl(keyText, true), batch(arrow.BinaryTypes.String, "a", "a  "), true},
		{"leading spaces differ", tbl(keyText, true), batch(arrow.BinaryTypes.String, "a", " a"), false},
		{"each invalid byte is U+FFFD", tbl(keyText, true), batch(arrow.BinaryTypes.String, "a\xff", "a\xfe", "a\uFFFD"), true},
		{"two invalid bytes are two U+FFFD", tbl(keyText, true), batch(arrow.BinaryTypes.String, "a\xff\xff", "a\uFFFD"), false},
		{"trailing zero bytes are one key", tbl(keyBinary, true), batch(arrow.BinaryTypes.Binary, []byte{1}, []byte{1, 0, 0}), true},
		{"leading zero bytes differ", tbl(keyBinary, true), batch(arrow.BinaryTypes.Binary, []byte{1}, []byte{0, 1}), false},
		{"uuid case is one key", tbl(keyUUID, true), batch(arrow.BinaryTypes.String, "aaaaaaaa-0000-0000-0000-000000000001", "AAAAAAAA-0000-0000-0000-000000000001"), true},
		{"float -0 is 0", tbl(keyExact, true), batch(arrow.PrimitiveTypes.Float64, 0.0, math.Copysign(0, -1)), true},
		{"nanoseconds within a microsecond are one key", tbl(keyExact, true), batch(nsTS, int64(1_000_001), int64(1_000_999)), true},
		{"negative nanoseconds in one microsecond", tbl(keyExact, true), batch(nsTS, int64(-1), int64(-999)), true},
		// Flooring puts -1ns before 0, truncating would merge them.
		{"negative nanoseconds floor", tbl(keyExact, true), batch(nsTS, int64(-1), int64(0)), false},
		{"distinct ints", tbl(keyExact, true), batch(arrow.PrimitiveTypes.Int64, int64(1), int64(2)), false},
		// A scale Arrow cannot format: the key hashes its coefficient.
		{"decimal text keys beyond Arrow's scales repeat", tbl(keyText, true), batch(&arrow.Decimal128Type{Precision: 2, Scale: -40}, int64(7), int64(7)), true},
		{"decimal text keys beyond Arrow's scales differ", tbl(keyText, true), batch(&arrow.Decimal128Type{Precision: 2, Scale: -40}, int64(7), int64(8)), false},
		{"unmodeled key type always collapses", tbl(keyText, false), batch(arrow.BinaryTypes.String, "a", "b"), true},
		{"one row never repeats", tbl(keyText, false), batch(arrow.BinaryTypes.String, "a"), false},
	} {
		if got := tc.tbl.repeatedKeys(tc.b); got != tc.want {
			t.Errorf("%s: repeatedKeys = %v, want %v", tc.name, got, tc.want)
		}
		tc.b.Release()
	}

	// Columns do not run together.
	two := &table{keyIdx: []int{0, 1}, keyKinds: []keyKind{keyText, keyText}, hashKeys: true}
	rb := array.NewRecordBuilder(mem, arrow.NewSchema([]arrow.Field{{Name: "a", Type: arrow.BinaryTypes.String}, {Name: "b", Type: arrow.BinaryTypes.String}}, nil))
	rb.Field(0).(*array.StringBuilder).AppendValues([]string{"ab", "a"}, nil)
	rb.Field(1).(*array.StringBuilder).AppendValues([]string{"c", "bc"}, nil)
	b := arrowbatch.NewBatch(rb.NewRecordBatch(), arrowbatch.Operations{})
	rb.Release()
	if two.repeatedKeys(b) {
		t.Error(`("ab","c") and ("a","bc") collide`)
	}
	b.Release()
}

func TestQuoteIdent(t *testing.T) {
	if got := quoteIdent("a]b"); got != "[a]]b]" {
		t.Fatalf("quoteIdent = %s", got)
	}
	if validIdentifier(strings.Repeat("x", 129)) || validIdentifier("") || !validIdentifier("orders") {
		t.Fatal("validIdentifier bounds")
	}
}

func TestFitDecimal(t *testing.T) {
	big20 := decimal128.FromBigInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil))
	for _, tc := range []struct {
		name           string
		v              decimal128.Num
		from, to, prec int32
		want           string // the value at scale to, or "" for an error
	}{
		{"same scale", decimal128.FromI64(12345), 2, 2, 10, "123.45"},
		{"more places", decimal128.FromI64(12345), 2, 4, 10, "123.4500"},
		{"exact fewer places", decimal128.FromI64(12300), 2, 0, 10, "123"},
		{"lost places", decimal128.FromI64(12345), 2, 0, 10, ""},
		{"negative", decimal128.FromI64(-12345), 2, 3, 10, "-123.450"},
		{"too many digits for the column", decimal128.FromI64(12345), 0, 0, 4, ""},
		{"overflows 128 bits", big20, 0, 20, 38, ""},
		{"zero across 39 places", decimal128.Num{}, -1, 38, 38, "0." + strings.Repeat("0", 38)},
		{"non-zero across 39 places", decimal128.FromI64(1), -1, 38, 38, ""},
		// Errors for scales Arrow cannot format return instead of panicking.
		{"scale -40 into decimal(38,0)", decimal128.FromI64(5), -40, 0, 38, ""},
		{"scale 40 losing places", decimal128.FromI64(5), 40, 5, 38, ""},
	} {
		got, err := fitDecimal(tc.v, tc.from, tc.to, tc.prec)
		switch {
		case tc.want == "" && err == nil:
			t.Errorf("%s: fitDecimal = %s, want an error", tc.name, got.ToString(tc.to))
		case tc.want != "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want != "" && got.ToString(tc.to) != tc.want:
			t.Errorf("%s: fitDecimal = %s, want %s", tc.name, got.ToString(tc.to), tc.want)
		}
	}
}
