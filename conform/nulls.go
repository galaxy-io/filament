package conform

import (
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/bitutil"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// withNulls returns col with the given rows null, for the caller to release.
// The value buffers are shared with col: only the validity bitmap is new.
// Every row in rows must be valid in col. With no rows it returns col itself.
func withNulls(mem memory.Allocator, col arrow.Array, rows []int) arrow.Array {
	if len(rows) == 0 {
		col.Retain()
		return col
	}
	data := col.Data()
	offset, n := data.Offset(), data.Len()
	bitmap := memory.NewResizableBuffer(mem)
	defer bitmap.Release()
	bitmap.Resize(int(bitutil.BytesForBits(int64(offset + n))))
	bits := bitmap.Bytes()
	if old := data.Buffers()[0]; old != nil && old.Len() > 0 {
		copy(bits, old.Bytes())
	} else {
		bitutil.SetBitsTo(bits, 0, int64(offset+n), true)
	}
	for _, i := range rows {
		bitutil.ClearBit(bits, offset+i)
	}
	buffers := append([]*memory.Buffer{bitmap}, data.Buffers()[1:]...)
	nulls := n - bitutil.CountSetBits(bits, offset, n)
	out := array.NewData(data.DataType(), n, buffers, data.Children(), nulls, offset)
	defer out.Release()
	return array.MakeFromData(out)
}

// NullN on an Arrow array lazily writes to shared data for slices. Read the
// stored count directly and leave unknown counts uncached.
func nullCount(col arrow.Array) int {
	data := col.Data()
	if n := data.NullN(); n >= 0 {
		return n
	}
	if len(col.NullBitmapBytes()) == 0 {
		return 0
	}
	return col.Len() - bitutil.CountSetBits(col.NullBitmapBytes(), data.Offset(), col.Len())
}

// nulled is the alteration list of a step whose only action is to null.
func nulled(rule string, rows int) []Alteration {
	if rows == 0 {
		return nil
	}
	return []Alteration{{Rule: rule, Action: ActionNull, Values: int64(rows)}}
}
