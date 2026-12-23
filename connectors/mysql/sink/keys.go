package mysql

import (
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// maxExactKeys is the most key columns mergeDirect handles. Wider keys fold
// through the temp table.
const maxExactKeys = 4

// intKey is one row's key, its integer columns in key order.
type intKey [maxExactKeys]int64

// exactKeys reports whether every primary key column is an integer both in
// the batches and in the live table. Go then compares keys exactly as MySQL
// does, which mergeDirect relies on. Text keys compare by collation, and
// other types by rules such as a decimal's scale, so those fold in SQL.
func exactKeys(fields []rowmodel.Field, keyIdx []int, live map[string]string) bool {
	if len(keyIdx) == 0 || len(keyIdx) > maxExactKeys {
		return false
	}
	for _, i := range keyIdx {
		switch fields[i].Logical {
		case rowmodel.LogicalInt16, rowmodel.LogicalInt32, rowmodel.LogicalInt64:
		default:
			return false
		}
		switch strings.ToLower(live[fields[i].Name]) {
		case "tinyint", "smallint", "mediumint", "int", "bigint":
		default:
			return false
		}
	}
	return true
}

// lastRows splits the rows that are their key's last change, in batch order,
// into deletes and the rest. Every other row is superseded by a later one for
// the same key. It needs exactKeys.
func (tbl *table) lastRows(b *arrowbatch.Batch) (deletes, upserts []int) {
	n := b.NumRows()
	cols := make([]arrow.Array, len(tbl.keyIdx))
	for i, k := range tbl.keyIdx {
		cols[i] = b.Rows().Column(k)
	}
	key := func(r int) intKey {
		var k intKey
		for i, col := range cols {
			switch c := col.(type) {
			case *array.Int64:
				k[i] = c.Value(r)
			case *array.Int32:
				k[i] = int64(c.Value(r))
			case *array.Int16:
				k[i] = int64(c.Value(r))
			}
		}
		return k
	}
	last := make(map[intKey]int, n)
	for r := range n {
		last[key(r)] = r
	}
	for r := range n {
		if last[key(r)] != r {
			continue
		}
		if b.Op(r) == rowmodel.OpDelete {
			deletes = append(deletes, r)
		} else {
			upserts = append(upserts, r)
		}
	}
	return deletes, upserts
}
