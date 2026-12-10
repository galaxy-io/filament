package sqlserver

import (
	"bytes"
	"encoding/binary"
	"hash/maphash"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/arrowtext"
	"github.com/galaxy-io/filament/rowmodel"
)

var keySeed = maphash.MakeSeed()

// keyKind is how a key column's SQL Server type compares values, which the
// repeated key check must mirror.
type keyKind uint8

const (
	// keyExact compares the value as the sink encodes it.
	keyExact keyKind = iota
	// keyText is nvarchar under a binary collation: code points, trailing
	// spaces ignored, invalid UTF-8 replaced per byte as the encoder does.
	keyText
	// keyBinary is varbinary: trailing zero bytes ignored.
	keyBinary
	// keyUUID is uniqueidentifier: the 16 bytes, whatever the text's case.
	keyUUID
)

func keyKindOf(decl string, l rowmodel.LogicalType) keyKind {
	switch {
	case strings.HasPrefix(decl, "nvarchar("):
		return keyText
	case strings.HasPrefix(decl, "varbinary("):
		return keyBinary
	case decl == "uniqueidentifier" && l == rowmodel.LogicalUUID:
		return keyUUID
	}
	return keyExact
}

// repeatedKeys reports whether any key may appear in more than one row of the
// batch, by the destination's equality. A hash collision reports a repeat that
// is not there, which only costs the fold a collapse it did not need. A key
// type the hash does not model always reports a repeat.
func (tbl *table) repeatedKeys(b *arrowbatch.Batch) bool {
	n := b.NumRows()
	if n < 2 || len(tbl.keyIdx) == 0 {
		return false
	}
	if !tbl.hashKeys {
		return true
	}
	cols := make([]arrow.Array, len(tbl.keyIdx))
	for i, k := range tbl.keyIdx {
		cols[i] = b.Rows().Column(k)
	}
	seen := make(map[uint64]struct{}, n)
	var h maphash.Hash
	h.SetSeed(keySeed)
	for r := range n {
		h.Reset()
		for i, col := range cols {
			if col.IsNull(r) {
				_ = h.WriteByte(0)
				continue
			}
			_ = h.WriteByte(1)
			hashKey(&h, tbl.keyKinds[i], col, r)
			// Separates columns so ("ab","c") and ("a","bc") differ.
			_ = h.WriteByte(0xff)
		}
		sum := h.Sum64()
		if _, ok := seen[sum]; ok {
			return true
		}
		seen[sum] = struct{}{}
	}
	return false
}

func hashKey(h *maphash.Hash, kind keyKind, col arrow.Array, r int) {
	var buf [8]byte
	word := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		_, _ = h.Write(buf[:])
	}
	switch kind {
	case keyText:
		if c, ok := col.(*array.Decimal128); ok {
			// The column's text is the coefficient at the column's one scale,
			// so equal coefficients are equal text. Formatting could panic on
			// a scale outside -38 through 38.
			decimalKey(word, c, r)
			return
		}
		s := textValue(col, r)
		s = strings.TrimRight(s, " ")
		if utf8.ValidString(s) {
			_, _ = h.WriteString(s)
			return
		}
		for _, ru := range s { // each invalid byte yields one U+FFFD
			_, _ = h.WriteString(string(ru))
		}
		return
	case keyBinary:
		var v []byte
		if c, ok := col.(interface{ Value(int) []byte }); ok {
			v = c.Value(r)
		} else {
			v = []byte(col.ValueStr(r))
		}
		_, _ = h.Write(bytes.TrimRight(v, "\x00"))
		return
	case keyUUID:
		s := textValue(col, r)
		if u, err := parseUUID(s); err == nil {
			_, _ = h.Write(u[:])
		} else {
			_, _ = h.WriteString(s) // the load rejects it
		}
		return
	}
	switch c := col.(type) {
	case *array.Int64:
		word(uint64(c.Value(r))) //nolint:gosec // bit pattern for hashing
	case *array.Int32:
		word(uint64(c.Value(r))) //nolint:gosec // bit pattern for hashing
	case *array.Int16:
		word(uint64(c.Value(r))) //nolint:gosec // bit pattern for hashing
	case *array.Decimal128:
		decimalKey(word, c, r)
	case *array.Float64:
		word(floatKey(c.Value(r)))
	case *array.Float32:
		word(floatKey(float64(c.Value(r))))
	case *array.Timestamp:
		// datetime2(6) and datetimeoffset(6) keep microseconds.
		v := int64(c.Value(r))
		switch c.DataType().(*arrow.TimestampType).Unit {
		case arrow.Second:
			v *= 1_000_000
		case arrow.Millisecond:
			v *= 1000
		case arrow.Nanosecond:
			v = arrowtext.FloorDiv(v, 1000)
		}
		word(uint64(v)) //nolint:gosec // bit pattern for hashing
	case *array.Time64:
		// time(6) keeps microseconds.
		v := int64(c.Value(r))
		if c.DataType().(*arrow.Time64Type).Unit == arrow.Nanosecond {
			v = arrowtext.FloorDiv(v, 1000)
		}
		word(uint64(v)) //nolint:gosec // bit pattern for hashing
	default:
		_, _ = h.WriteString(col.ValueStr(r))
	}
}

// decimalKey hashes row r's coefficient, which at the column's fixed scale is
// its value.
func decimalKey(word func(uint64), c *array.Decimal128, r int) {
	v := c.Value(r)
	word(uint64(v.HighBits())) //nolint:gosec // bit pattern for hashing
	word(v.LowBits())
}

// floatKey is v's bit pattern, with -0 and 0 one key.
func floatKey(v float64) uint64 {
	if v == 0 {
		v = 0
	}
	return math.Float64bits(v)
}

func textValue(col arrow.Array, r int) string {
	if c, ok := col.(interface{ Value(int) string }); ok {
		return c.Value(r)
	}
	return col.ValueStr(r)
}
