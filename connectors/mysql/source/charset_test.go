package mysql

import (
	"encoding/hex"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// binlogStrings runs one binlog row through a decoder built from cols and
// returns its text columns; a nil entry is a null.
func binlogStrings(t *testing.T, cols []column, row []any) ([]*string, error) {
	t.Helper()
	dec := newRowDecoder(flavorMySQL, "t", cols, nil)
	c := &collect{}
	b := arrowbatch.NewBuilder(arrowbatch.Schema(dec.schema), nil, arrowbatch.Options{MaxRows: 1}, c)
	if err := dec.appendBinlogRow(b, row); err != nil {
		return nil, err
	}
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	defer c.chunks[0].Release()
	out := make([]*string, len(cols))
	for i := range cols {
		col := c.chunks[0].Rows().Column(i).(*array.String)
		if col.IsNull(0) {
			continue
		}
		v := col.Value(0)
		out[i] = &v
	}
	return out, nil
}

// varchar is one varchar column in the named character set.
func varchar(charset string) []column {
	return []column{{name: "v", dataType: "varchar", fullType: "varchar(8)", charset: charset}}
}

func deref(s *string) string {
	if s == nil {
		return "<null>"
	}
	return *s
}

// The expectations below were taken from the server: each value is what
// CONVERT(CAST(bytes AS CHAR CHARACTER SET x) USING utf8mb4) returns.
func TestBinlogTextDecodesCharset(t *testing.T) {
	tests := []struct {
		name, dataType, charset string
		value                   any
		want                    string
	}{
		{"latin1 accent", "varchar", "latin1", []byte("caf\xe9"), "café"},
		{"latin1 as string", "varchar", "latin1", "caf\xe9", "café"},
		// MySQL's latin1 is Windows-1252: 0x80 is the euro sign, not a control.
		{"latin1 is windows-1252", "char", "latin1", []byte{0x80, 0x93, 0x94}, "€“”"},
		// The five bytes Windows-1252 leaves undefined are the C1 controls.
		{"latin1 undefined bytes", "varchar", "latin1", []byte{0x81, 0x8d, 0x8f, 0x90, 0x9d}, "\u0081\u008d\u008f\u0090\u009d"},
		{"latin1 text", "longtext", "latin1", []byte("na\xefve"), "naïve"},
		{"latin1 ascii", "varchar", "latin1", []byte("plain"), "plain"},
		{"latin1 empty", "varchar", "latin1", []byte{}, ""},
		{"latin2", "varchar", "latin2", []byte{0xb1, 0xe6, 0x80}, "ąć\u0080"},
		{"latin5", "varchar", "latin5", []byte{0xfd, 0xf0}, "ığ"},
		{"latin7", "varchar", "latin7", []byte{0xe0, 0x9f}, "ą\u009f"},
		{"greek", "varchar", "greek", []byte{0xe1, 0xa1, 0xa2, 0x90}, "αʽʼ\u0090"},
		{"hebrew", "varchar", "hebrew", []byte{0xf9, 0xaf}, "ש‾"},
		{"cp1250", "varchar", "cp1250", []byte{0xe8}, "č"},
		{"cp1251", "varchar", "cp1251", []byte{0xcf, 0xf0, 0xe8, 0xe2, 0xe5, 0xf2}, "Привет"},
		{"cp1256", "varchar", "cp1256", []byte{0xc7}, "ا"},
		{"cp1257", "varchar", "cp1257", []byte{0xe0}, "ą"},
		{"cp850", "varchar", "cp850", []byte{0x82}, "é"},
		{"cp852", "varchar", "cp852", []byte{0xd8}, "ě"},
		// MySQL's cp866 and koi8u differ from x/text's at a few bytes.
		{"cp866", "varchar", "cp866", []byte{0xaf, 0xfc, 0xfd}, "пⁿ²"},
		{"koi8r", "varchar", "koi8r", []byte{0xf0, 0xd2, 0xc9, 0xd7, 0xc5, 0xd4}, "Привет"},
		{"koi8u", "varchar", "koi8u", []byte{0x95, 0xae, 0xbe, 0xa4}, "•╝╬є"},
		{"macroman", "varchar", "macroman", []byte{0x8e}, "é"},
		{"tis620", "varchar", "tis620", []byte{0xa1, 0xdf, 0x85}, "ก฿\u0085"},
		{"gbk", "varchar", "gbk", []byte{0xc4, 0xe3, 0xba, 0xc3}, "你好"},
		{"gb2312", "varchar", "gb2312", []byte{0xc4, 0xe3, 0xba, 0xc3}, "你好"},
		// gb2312 maps these two where GBK maps U+00B7 and U+2014.
		{"gb2312 punctuation", "varchar", "gb2312", []byte{0xa1, 0xa4, 0xa1, 0xaa}, "・―"},
		{"gbk punctuation", "varchar", "gbk", []byte{0xa1, 0xa4, 0xa1, 0xaa}, "·—"},
		{"euckr", "varchar", "euckr", []byte{0xc7, 0xd1, 0xb1, 0xdb}, "한글"},
		{"utf16", "varchar", "utf16", []byte{0x00, 0x63, 0x00, 0xe9}, "cé"},
		{"ucs2", "varchar", "ucs2", []byte{0x4f, 0x60, 0x59, 0x7d}, "你好"},
		{"utf16le", "varchar", "utf16le", []byte{0x63, 0x00, 0xe9, 0x00}, "cé"},
		{"utf32", "varchar", "utf32", []byte{0x00, 0x00, 0x00, 0x63, 0x00, 0x00, 0x00, 0xe9}, "cé"},
		// A real U+FFFD is not mistaken for an undefined byte.
		{"utf16 replacement character", "varchar", "utf16", []byte{0xff, 0xfd}, "�"},
		// Already UTF-8 on the wire.
		{"utf8mb4", "varchar", "utf8mb4", []byte("café 😀"), "café 😀"},
		{"utf8mb3", "varchar", "utf8mb3", []byte("café"), "café"},
		{"utf8 alias", "text", "utf8", []byte("café"), "café"},
		{"ascii", "varchar", "ascii", []byte("plain"), "plain"},
		// A column information_schema reports no character set for is left alone.
		{"no charset", "varchar", "", []byte("café"), "café"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := binlogStrings(t, []column{{name: "v", dataType: tt.dataType, fullType: tt.dataType, charset: tt.charset}}, []any{tt.value})
			if err != nil {
				t.Fatal(err)
			}
			if got[0] == nil || *got[0] != tt.want {
				t.Errorf("got %q, want %q", deref(got[0]), tt.want)
			}
		})
	}
}

func TestBinlogTextNull(t *testing.T) {
	got, err := binlogStrings(t, varchar("latin1"), []any{nil})
	if err != nil {
		t.Fatal(err)
	}
	if got[0] != nil {
		t.Errorf("got %q, want null", *got[0])
	}
}

// TestBinlogTextMixedColumns checks that the character set applies per column
// and leaves non-text columns untouched.
func TestBinlogTextMixedColumns(t *testing.T) {
	cols := []column{
		{name: "id", dataType: "int", fullType: "int"},
		{name: "name", dataType: "varchar", fullType: "varchar(20)", charset: "latin1"},
		{name: "note", dataType: "text", fullType: "text", charset: "ascii"},
		{name: "size", dataType: "enum", fullType: "enum('small','large')", charset: "latin1"},
	}
	dec := newRowDecoder(flavorMySQL, "t", cols, nil)
	if dec.types[0].binlog != nil || dec.types[2].binlog != nil {
		t.Error("int and ascii columns must not get a character-set renderer")
	}
	if dec.types[1].binlog == nil {
		t.Error("latin1 column must get a character-set renderer")
	}
	// An enum takes its members from the declaration, which is already UTF-8.
	text, err := dec.types[3].binlog(int64(2))
	if err != nil || string(text) != "large" {
		t.Errorf("enum = %q, %v, want large", text, err)
	}
}

func TestBinlogTextBinaryColumnsStayRaw(t *testing.T) {
	for _, dataType := range []string{"binary", "varbinary", "blob", "bit", "json", "enum", "set", "int"} {
		before := typeFor(dataType, dataType)
		after := withCharset(before, dataType, "latin1")
		if (before.binlog == nil) != (after.binlog == nil) {
			t.Errorf("%s column's binlog renderer changed by a character set", dataType)
		}
	}
}

func TestBinlogTextInvalidBytes(t *testing.T) {
	tests := []struct {
		charset string
		value   []byte
	}{
		{"gbk", []byte{0xc4}},         // truncated double-byte character
		{"gbk", []byte{0xff, 0xff}},   // undefined lead byte
		{"utf16", []byte{0x00}},       // odd length
		{"utf16", []byte{0xd8, 0x00}}, // lone surrogate
		{"cp1251", []byte{0x98}},      // undefined in Windows-1251
		{"tis620", []byte{0xa0}},      // undefined in TIS 620
		{"tis620", []byte{0xdb}},
		{"utf32", []byte{0, 0, 0xd8}},      // truncated
		{"utf8mb4", []byte("caf\xe9")},     // a latin1 value read as utf8mb4
		{"utf8mb3", []byte{0xc3}},          // truncated sequence
		{"utf8", []byte{0xed, 0xa0, 0x80}}, // encoded surrogate
	}
	for _, tt := range tests {
		_, err := binlogStrings(t, varchar(tt.charset), []any{tt.value})
		if err == nil {
			t.Errorf("%s %x: decoded without an error", tt.charset, tt.value)
			continue
		}
		if !strings.Contains(err.Error(), `column "v"`) {
			t.Errorf("%s %x: error %q does not name the column", tt.charset, tt.value, err)
		}
		// The error is logged and stored, so it must not carry the value.
		if len(tt.value) > 1 && strings.Contains(strings.ToLower(err.Error()), hex.EncodeToString(tt.value)) {
			t.Errorf("%s %x: error %q carries the value", tt.charset, tt.value, err)
		}
	}
}

// TestBinlogTextUnsupportedCharset checks that a value in a character set
// without a decoder streams while it is ASCII, as it did before character sets
// were read, and otherwise fails naming the column and the character set. The
// snapshot and Schema, which never read the binlog, work for any character set.
func TestBinlogTextUnsupportedCharset(t *testing.T) {
	dec := newRowDecoder(flavorMySQL, "t", []column{
		{name: "id", dataType: "int", fullType: "int"},
		{name: "label", dataType: "varchar", fullType: "varchar(8)", charset: "cp932"},
	}, nil)
	if len(dec.schema.Fields) != 2 || dec.schema.Fields[1].Logical != rowmodel.LogicalString {
		t.Fatalf("schema = %+v", dec.schema.Fields)
	}

	label := func(charset string, value []byte) ([]*string, error) {
		return binlogStrings(t, []column{{name: "label", dataType: "varchar", fullType: "varchar(8)", charset: charset}}, []any{value})
	}
	for _, charset := range []string{"cp932", "big5", "sjis", "ujis", "eucjpms", "gb18030", "dec8"} {
		if got, err := label(charset, []byte("abc")); err != nil || got[0] == nil || *got[0] != "abc" {
			t.Errorf("ascii %s value = %v, %v, want abc", charset, got, err)
		}
		_, err := label(charset, []byte{0x93, 0xfa})
		if err == nil {
			t.Errorf("%s: decoded a non-ASCII value without an error", charset)
			continue
		}
		for _, want := range []string{`column "label"`, strconv.Quote(charset)} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q lacks %s", charset, err, want)
			}
		}
	}
	// swe7 stores national letters where ASCII has brackets and braces, so a
	// value holding one needs converting and the rest is ASCII.
	if got, err := label("swe7", []byte("abc")); err != nil || got[0] == nil || *got[0] != "abc" {
		t.Errorf("swe7 plain value = %v, %v, want abc", got, err)
	}
	if got, err := label("swe7", []byte{}); err != nil || got[0] == nil || *got[0] != "" {
		t.Errorf("swe7 empty value = %v, %v, want an empty string", got, err)
	}
	for _, value := range []string{"a[b", "{x}", "a~", "a@b", "`"} {
		if _, err := label("swe7", []byte(value)); err == nil {
			t.Errorf("swe7 value %q decoded without an error", value)
		}
	}
}

func TestCharsetTableDecodersExist(t *testing.T) {
	for name, cs := range charsets {
		if cs.decode == nil {
			t.Errorf("%s has no decoder", name)
		}
		if utf8Charsets[name] {
			t.Errorf("%s is both validated as UTF-8 and decoded", name)
		}
	}
}
