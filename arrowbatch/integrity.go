package arrowbatch

import (
	"encoding/binary"
	"hash/crc32"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
)

// crcTable uses the Castagnoli polynomial, which has hardware acceleration on
// both ARM64 and x86 (SSE4.2).
var crcTable = crc32.MakeTable(crc32.Castagnoli)

// CRC returns the CRC32C over a batch's rows and ops. It hashes each column's
// buffers as laid out (validity bitmap, offsets, values, over the batch's own row
// range), each prefixed with its length, and the row and column counts, so
// regrouping rows or columns changes the result. The pipeline writer computes it
// before Apply and the sink recomputes it over the same batch for the receipt; it
// guards the batch in memory, not a re-encoding of it.
func CRC(rows arrow.RecordBatch, ops Operations) uint32 {
	var buf [8]byte
	binary.LittleEndian.PutUint32(buf[:4], uint32(rows.NumRows())) //nolint:gosec // batch rows never near 4Gi
	binary.LittleEndian.PutUint32(buf[4:], uint32(rows.NumCols())) //nolint:gosec // column count
	crc := crc32.Update(0, crcTable, buf[:])
	for _, col := range rows.Columns() {
		crc = crcArray(crc, col)
	}
	for i := range ops.Len() {
		op := ops.At(i)
		buf[0] = byte(op)
		crc = crc32.Update(crc, crcTable, buf[:1])
	}
	return crc
}

// IntegrityCRC computes the in-memory integrity checksum for b.
func (b *Batch) IntegrityCRC() uint32 {
	crc := CRC(b.rows, b.ops)
	if p := b.Last.Position; p.Baseline != "" {
		crc = crcChunk(crc, []byte(p.Baseline))
		var seq [8]byte
		binary.LittleEndian.PutUint64(seq[:], p.Commit)
		crc = crcChunk(crc, seq[:])
	}
	for col, mask := range b.unchanged.columns {
		if mask != nil {
			var ordinal [8]byte
			binary.LittleEndian.PutUint64(ordinal[:], uint64(col))
			crc = crcChunk(crc, ordinal[:])
			crc = crcChunk(crc, mask)
		}
	}
	return crc
}

func crcArray(crc uint32, a arrow.Array) uint32 {
	data := a.Data()
	off, n := data.Offset(), data.Len()
	if a.NullN() > 0 {
		crc = crcChunk(crc, bitRange(data.Buffers()[0].Bytes(), off, n))
	}
	switch v := a.(type) {
	case *array.Boolean:
		crc = crcChunk(crc, bitRange(data.Buffers()[1].Bytes(), off, n))
	case *array.String:
		crc = crcChunk(crc, arrow.Int32Traits.CastToBytes(v.ValueOffsets()))
		crc = crcChunk(crc, v.ValueBytes())
	case *array.Binary:
		crc = crcChunk(crc, arrow.Int32Traits.CastToBytes(v.ValueOffsets()))
		crc = crcChunk(crc, v.ValueBytes())
	default:
		w := a.DataType().(arrow.FixedWidthDataType).Bytes()
		crc = crcChunk(crc, data.Buffers()[1].Bytes()[off*w:(off+n)*w])
	}
	return crc
}

// bitRange returns the bytes of a bitmap covering bits [off, off+n).
func bitRange(bits []byte, off, n int) []byte {
	if len(bits) == 0 {
		return nil
	}
	return bits[off/8 : (off+n+7)/8]
}

func crcChunk(crc uint32, p []byte) uint32 {
	var l [4]byte
	binary.LittleEndian.PutUint32(l[:], uint32(len(p))) //nolint:gosec // buffer sizes are far below 4GiB
	crc = crc32.Update(crc, crcTable, l[:])
	return crc32.Update(crc, crcTable, p)
}
