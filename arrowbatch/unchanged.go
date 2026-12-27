package arrowbatch

import (
	"fmt"

	"github.com/apache/arrow-go/v18/arrow/bitutil"

	"github.com/galaxy-io/filament/rowmodel"
)

// Unchanged is an immutable set of inherited update fields. Its zero value
// means all fields are present. It owns no Arrow data and can outlive Batch.
type Unchanged struct {
	columns [][]byte
	bytes   int64
}

// Unchanged returns the field masks, including for a sink spilling the rows.
func (b *Batch) Unchanged() Unchanged { return b.unchanged }

// HasPartialUpdates reports whether any update inherits fields.
func (b *Batch) HasPartialUpdates() bool { return b.unchanged.columns != nil }

// IsUnchanged reports whether a null placeholder means inherit, not SQL NULL.
func (b *Batch) IsUnchanged(row, column int) bool { return b.unchanged.At(row, column) }

// HasColumn reports whether any row inherits this field.
func (u Unchanged) HasColumn(column int) bool {
	return column >= 0 && column < len(u.columns) && len(u.columns[column]) > 0
}

// At reports whether the field at row, column is inherited.
func (u Unchanged) At(row, column int) bool {
	if row < 0 || column < 0 || column >= len(u.columns) {
		return false
	}
	mask := u.columns[column]
	return row/8 < len(mask) && bitutil.BitIsSet(mask, row)
}

func (b *Builder) markUnchanged(meta rowmodel.Meta) error {
	if meta.Op != rowmodel.OpUpdate {
		return fmt.Errorf("batch: only updates may inherit fields")
	}
	if b.unchanged.columns == nil {
		b.unchanged.columns = make([][]byte, len(b.cols))
	}
	for _, i := range meta.Unchanged {
		if i < 0 || i >= len(b.cols) || !b.cols[i].IsNull(b.rows) || b.unchanged.At(b.rows, i) {
			return fmt.Errorf("batch: invalid unchanged column %d at row %d", i, b.rows)
		}
		mask := b.unchanged.columns[i]
		if n := b.rows/8 + 1 - len(mask); n > 0 {
			mask = append(mask, make([]byte, n)...)
			b.unchanged.columns[i] = mask
			b.bytes += int64(n)
			b.unchanged.bytes += int64(n)
		}
		bitutil.SetBit(mask, b.rows)
	}
	return nil
}
