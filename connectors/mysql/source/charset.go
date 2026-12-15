package mysql

// The binlog carries a text column's bytes in the column's own character set,
// while a query converts them to the connection's (utf8mb4). This file decodes
// the MySQL character sets for which golang.org/x/text agrees with the server,
// so change capture emits the same UTF-8 text the snapshot reads. Each entry
// was compared with the server's CONVERT over every byte of a single-byte set
// and every two-byte sequence of a multi-byte one. A character set that
// disagrees (big5, sjis, ujis, cp932, gb18030, and others) is absent: it streams
// its ASCII-only values as they are and fails a value with any other byte,
// naming the character set, rather than landing text the snapshot would not.

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/encoding/unicode/utf32"
)

// charset decodes one MySQL character set's bytes to UTF-8.
type charset struct {
	decode func(raw []byte) ([]byte, error)
	// asciiCompatible marks a character set that stores bytes below 0x80 as
	// themselves, so a value of only such bytes is already UTF-8. The wide
	// character sets (utf16, utf32) are not.
	asciiCompatible bool
}

// utf8Charsets store text that is already UTF-8, which binlogText checks.
var utf8Charsets = map[string]bool{"utf8mb4": true, "utf8mb3": true, "utf8": true}

// charsets maps a MySQL CHARACTER_SET_NAME to its decoder.
var charsets = buildCharsets()

func buildCharsets() map[string]charset {
	// MySQL maps every byte of latin1 and of the ISO 8859 sets to a character,
	// sending the ones the standard leaves undefined (0x80 to 0x9f) to the C1
	// controls of the same value. x/text leaves some of them undefined.
	c1 := func(m *charmap.Charmap, overrides map[byte]rune) charset {
		return singleByte(m, true, overrides)
	}
	// The Windows and DOS code pages leave their undefined bytes undefined,
	// as MySQL does. A few entries differ from x/text's.
	cp := func(m *charmap.Charmap, overrides map[byte]rune) charset {
		return singleByte(m, false, overrides)
	}
	return map[string]charset{
		// latin1 is Windows-1252, not ISO 8859-1.
		"latin1": c1(charmap.Windows1252, nil),
		"latin2": c1(charmap.ISO8859_2, nil),
		"latin5": c1(charmap.ISO8859_9, nil),
		"latin7": c1(charmap.ISO8859_13, nil),
		"greek":  c1(charmap.ISO8859_7, map[byte]rune{0xa1: 0x02bd, 0xa2: 0x02bc}),
		"hebrew": c1(charmap.ISO8859_8, map[byte]rune{0xaf: 0x203e}),

		"cp1250":   cp(charmap.Windows1250, nil),
		"cp1251":   cp(charmap.Windows1251, nil),
		"cp1256":   cp(charmap.Windows1256, nil),
		"cp1257":   cp(charmap.Windows1257, nil),
		"cp850":    cp(charmap.CodePage850, nil),
		"cp852":    cp(charmap.CodePage852, nil),
		"cp866":    cp(charmap.CodePage866, map[byte]rune{0xfc: 0x207f, 0xfd: 0x00b2}),
		"koi8r":    cp(charmap.KOI8R, nil),
		"koi8u":    cp(charmap.KOI8U, map[byte]rune{0x95: 0x2022, 0xae: 0x255d, 0xbe: 0x256c}),
		"macroman": cp(charmap.Macintosh, nil),
		"tis620":   tis620(),

		"gbk":    wide(simplifiedchinese.GBK, true, nil),
		"euckr":  wide(korean.EUCKR, true, nil),
		"gb2312": wide(simplifiedchinese.GBK, true, strings.NewReplacer("·", "・", "—", "―")),

		"utf16":   wide(unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM), false, nil),
		"ucs2":    wide(unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM), false, nil),
		"utf16le": wide(unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM), false, nil),
		"utf32":   wide(utf32.UTF32(utf32.BigEndian, utf32.IgnoreBOM), false, nil),
	}
}

// singleByte decodes through a 256-entry table taken from the character map. A
// byte the table leaves undefined fails. c1 fills an undefined byte below 0xa0
// with the C1 control of the same value, and overrides replace entries where
// MySQL's table differs from the map's.
func singleByte(m *charmap.Charmap, c1 bool, overrides map[byte]rune) charset {
	var table [256]rune
	for i := range table {
		b := byte(i)
		r := m.DecodeByte(b)
		if r == utf8.RuneError {
			r = -1
			if c1 && b >= 0x80 && b < 0xa0 {
				r = rune(b)
			}
		}
		table[i] = r
	}
	for b, r := range overrides {
		table[b] = r
	}
	return tableCharset(&table)
}

// tis620 is the Thai TIS 620 table, with the C1 controls of 0x80 to 0x9f that
// MySQL stores as themselves. Windows-874 differs on 0x80 to 0xa0.
func tis620() charset {
	var table [256]rune
	for i := range table {
		switch {
		case i < 0xa0:
			table[i] = rune(i)
		case i >= 0xa1 && i <= 0xda:
			table[i] = 0x0e01 + rune(i-0xa1)
		case i >= 0xdf && i <= 0xfb:
			table[i] = 0x0e3f + rune(i-0xdf)
		default:
			table[i] = -1
		}
	}
	return tableCharset(&table)
}

func tableCharset(table *[256]rune) charset {
	return charset{asciiCompatible: true, decode: func(raw []byte) ([]byte, error) {
		out := make([]byte, 0, len(raw)+len(raw)/2)
		for i, b := range raw {
			r := table[b]
			if r < 0 {
				return nil, fmt.Errorf("undefined byte at offset %d", i)
			}
			out = utf8.AppendRune(out, r)
		}
		return out, nil
	}}
}

// wide decodes through an x/text encoding, for the multi-byte and Unicode
// character sets. The decoders substitute U+FFFD for a byte sequence the
// character set does not define, so a result holding one is an error unless the
// value really holds U+FFFD, which then encodes back to the same bytes. fix, when
// set, rewrites the few characters where MySQL's mapping differs.
func wide(enc encoding.Encoding, asciiCompatible bool, fix *strings.Replacer) charset {
	decoders := sync.Pool{New: func() any { return enc.NewDecoder() }}
	return charset{asciiCompatible: asciiCompatible, decode: func(raw []byte) ([]byte, error) {
		d := decoders.Get().(*encoding.Decoder)
		defer decoders.Put(d)
		text, err := d.Bytes(raw)
		if err != nil {
			return nil, err
		}
		if bytes.ContainsRune(text, utf8.RuneError) {
			back, err := enc.NewEncoder().Bytes(text)
			if err != nil || !bytes.Equal(back, raw) {
				return nil, fmt.Errorf("invalid text of %d bytes", len(raw))
			}
		}
		if fix != nil {
			text = []byte(fix.Replace(string(text)))
		}
		return text, nil
	}}
}

// remapped lists, for a character set without a decoder, the bytes below 0x80
// that it stores as something other than ASCII, so a value holding one needs
// converting even though it looks like ASCII. swe7 keeps its national letters
// where ASCII has these punctuation marks.
var remapped = map[string]string{"swe7": "@[\\]^`{|}~"}

// asIs reports whether a value in a character set without a decoder is already
// UTF-8: it holds only ASCII bytes, which every such character set stores as
// ASCII apart from the ones remapped lists.
func asIs(name string, raw []byte) bool {
	return isASCII(raw) && !bytes.ContainsAny(raw, remapped[name])
}

// binlogText returns the binlog renderer for a text column stored in the named
// character set, or nil when its bytes need no check. A utf8 column must hold
// valid UTF-8, which fails loudly when the stream lags a conversion of the column
// and its older rows are read as the newer character set. A value in a character
// set without a decoder streams as it is while asIs holds, and fails once it
// holds anything else. The error is raised when a row is decoded, not here, so a
// snapshot and a schema read still work for any character set.
func binlogText(name string) func(any) ([]byte, error) {
	if name == "" || name == "ascii" {
		return nil
	}
	if utf8Charsets[name] {
		return func(v any) ([]byte, error) {
			raw := valueBytes(v)
			if !utf8.Valid(raw) {
				return nil, fmt.Errorf("value of %d bytes in a %s column is not valid UTF-8; if the column's character set changed since the row was logged, re-snapshot the table", len(raw), name)
			}
			return raw, nil
		}
	}
	cs, ok := charsets[name]
	if !ok {
		return func(v any) ([]byte, error) {
			raw := valueBytes(v)
			if asIs(name, raw) {
				return raw, nil
			}
			return nil, fmt.Errorf("character set %q is not supported by CDC, which receives text undecoded from the binlog; convert the column to utf8mb4", name)
		}
	}
	return func(v any) ([]byte, error) {
		raw := valueBytes(v)
		if cs.asciiCompatible && isASCII(raw) {
			return raw, nil
		}
		text, err := cs.decode(raw)
		if err != nil {
			return nil, fmt.Errorf("decode %s text: %w", name, err)
		}
		return text, nil
	}
}

func isASCII(b []byte) bool {
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
