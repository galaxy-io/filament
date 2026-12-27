package iceberg

import (
	"context"
	"fmt"
	"math"
	"os"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/bitutil"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/arrow/scalar"
	"github.com/apache/iceberg-go/table"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// Keep fixed-width scalars and offsets in memory. Variable-width values
// can grow to gigabytes and spill to a file private to this commit.
type inheritedFields struct {
	file    *os.File
	size    int64
	batches map[int]map[int]inheritedRow
}
type (
	inheritedRow   map[int]*inheritedValue
	inheritedValue struct {
		fixed  scalar.Scalar // fixed-width values own no references to the input arrays
		offset int64
		length int // -1 is SQL NULL
	}
)

func (f *inheritedFields) close() {
	if f.file != nil {
		_ = f.file.Close()
		_ = os.Remove(f.file.Name())
	}
}

type predecessor struct {
	fields  inheritedRow
	keys    []any
	deleted bool
}

// resolve starts from the surviving rows so a later overwrite or delete
// never incurs a lookup. Then replay assignments to just their missing fields.
func (m *mutation) resolve(ctx context.Context, it *iceTable) error {
	rb := m.rb
	need := map[string]*predecessor{}
	f := &m.inherited
	err := m.collectPredecessors(ctx, it, need)
	if err != nil || len(need) == 0 {
		return err
	}
	f.file, err = os.CreateTemp("", "iceberg-inherited-*")
	if err != nil {
		return err
	}
	bi := 0
	err = rb.stream(func(rows arrow.RecordBatch, ops []rowmodel.Operation) error {
		mask := rb.masks[bi]
		bi++
		for i := range int(rows.NumRows()) {
			p := need[keyOf(rows, rb.keyIdx, i)]
			if p == nil {
				continue
			}
			if len(ops) > 0 && ops[i] == rowmodel.OpDelete {
				p.deleted = true
				for c := range p.fields {
					p.fields[c] = nil
				}
				continue
			}
			for c := range p.fields {
				if !mask.At(i, c) {
					v, err := f.save(rows.Column(c), i)
					if err != nil {
						return err
					}
					p.fields[c] = v
				}
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	missing := map[string]*predecessor{}
	for key, p := range need {
		for c, v := range p.fields {
			if v != nil {
				continue
			}
			if p.deleted {
				return fmt.Errorf("column %q cannot inherit across a delete", rb.schema.Field(c).Name)
			}
			missing[key] = p
			break
		}
		if len(missing) >= 1024 {
			if err := m.lookup(ctx, it, missing); err != nil {
				return err
			}
		}
	}
	if len(missing) > 0 {
		return m.lookup(ctx, it, missing)
	}
	return nil
}

// collectPredecessors records the columns needed by the final mutation of each key.
func (m *mutation) collectPredecessors(ctx context.Context, it *iceTable, need map[string]*predecessor) error {
	rb := m.rb
	indexes := make([]int, len(rb.keyIdx))
	for i := range indexes {
		indexes[i] = i
	}
	f := &m.inherited
	f.batches = make(map[int]map[int]inheritedRow)
	return rb.streamKeys(func(bi int, keys arrow.RecordBatch) error {
		mask, ok := rb.masks[bi]
		if !ok {
			return nil
		}
		for i := range int(keys.NumRows()) {
			if !bitutil.BitIsSet(m.last[bi], i) {
				continue
			}
			var fields inheritedRow
			for c := range rb.schema.NumFields() {
				if !mask.At(i, c) {
					continue
				}
				field := rb.schema.Field(c)
				dst, ok := it.schema.FindFieldByName(field.Name)
				model, err := arrowbatch.FieldOf(field)
				if !ok || err != nil || !dst.Type.Equals(logicalToIceType(model)) || model.Logical == rowmodel.LogicalUUID {
					return fmt.Errorf("unsupported inherited column %q (%s)", field.Name, field.Type)
				}
				if fields == nil {
					fields = make(inheritedRow)
				}
				fields[c] = nil
			}
			if len(fields) == 0 {
				continue
			}
			if f.batches[bi] == nil {
				f.batches[bi] = make(map[int]inheritedRow)
			}
			f.batches[bi][i] = fields
			p := &predecessor{fields: fields, keys: make([]any, len(indexes))}
			for n := range indexes {
				lit, err := keyLiteral(keys.Column(n), i)
				if err != nil {
					return err
				}
				if raw, ok := lit.([]byte); ok {
					lit = slices.Clone(raw)
				}
				p.keys[n] = lit
			}
			need[keyOf(keys, indexes, i)] = p
		}
		return ctx.Err()
	})
}

// lookup scans a bounded group of keys at the snapshot used by the commit.
// The Iceberg scan applies prior equality and position deletes.
func (m *mutation) lookup(ctx context.Context, it *iceTable, missing map[string]*predecessor) error {
	keys := m.rb.policy.Keys
	columns := slices.Clone(keys)
	literals := make([][]any, 0, len(missing))
	for _, p := range missing {
		literals = append(literals, p.keys)
		for c, v := range p.fields {
			name := m.rb.schema.Field(c).Name
			if v == nil && !slices.Contains(columns, name) {
				columns = append(columns, name)
			}
		}
	}
	filter, err := keysExpr(it, keys, literals)
	if err != nil {
		return err
	}
	scan := it.tbl.Scan(table.WithRowFilter(filter), table.WithSelectedFields(columns...))
	schema, records, err := scan.ToArrowRecords(ctx)
	if err != nil {
		return err
	}
	indexes := make([]int, len(keys))
	for n, k := range keys {
		ids := schema.FieldIndices(k)
		if len(ids) != 1 {
			return fmt.Errorf("missing or ambiguous lookup key %q", k)
		}
		indexes[n] = ids[0]
	}
	for rows, err := range records {
		if err != nil {
			return err
		}
		err = m.readPrior(rows, indexes, missing)
		rows.Release()
		if err != nil {
			return err
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("no previous Iceberg row for %d update(s); resync this table", len(missing))
	}
	return nil
}

func (m *mutation) readPrior(rows arrow.RecordBatch, indexes []int, missing map[string]*predecessor) error {
	for i := range int(rows.NumRows()) {
		key := keyOf(rows, indexes, i)
		p := missing[key]
		if p == nil {
			return fmt.Errorf("unexpected or duplicate previous Iceberg row")
		}
		for c, v := range p.fields {
			if v != nil {
				continue
			}
			name := m.rb.schema.Field(c).Name
			ids := rows.Schema().FieldIndices(name)
			if len(ids) != 1 {
				return fmt.Errorf("missing or ambiguous inherited field %q", name)
			}
			value, err := m.inherited.save(rows.Column(ids[0]), i)
			if err != nil {
				return err
			}
			p.fields[c] = value
		}
		delete(missing, key)
	}
	return nil
}

func (f *inheritedFields) save(col arrow.Array, i int) (*inheritedValue, error) {
	if col.IsNull(i) {
		return &inheritedValue{length: -1}, nil
	}
	var data []byte
	switch a := col.(type) {
	case *array.String:
		data = []byte(a.Value(i))
	case *array.LargeString:
		data = []byte(a.Value(i))
	case *array.Binary:
		data = a.Value(i)
	case *array.LargeBinary:
		data = a.Value(i)
	case *array.Boolean, *array.Int16, *array.Int32, *array.Int64, *array.Float32, *array.Float64, *array.Decimal128, *array.Date32, *array.Time64, *array.Timestamp:
		v, err := scalar.GetScalar(col, i)
		if err != nil {
			return nil, err
		}
		return &inheritedValue{fixed: v, length: 16}, nil
	default:
		return nil, fmt.Errorf("unsupported inherited type %s", col.DataType())
	}
	v := &inheritedValue{offset: f.size, length: len(data)}
	n, err := f.file.Write(data)
	f.size += int64(n)
	return v, err
}

// live bounds rehydration independently of the original (often tiny) WAL
// batch. Use single-row slices for large inherited values.
func (f *inheritedFields) live(ctx context.Context, rows arrow.RecordBatch, keep []bool, resolved map[int]inheritedRow, target *arrow.Schema, yield func(arrow.RecordBatch, error) bool) error {
	for start := 0; start < len(keep); {
		end := start
		var size int64
		cols := map[int]bool{}
		for end < len(keep) && size < writeChunkBytes {
			for c, v := range resolved[end] {
				size += int64(max(0, v.length))
				cols[c] = true
			}
			end++
		}
		part := rows.NewSlice(int64(start), int64(end))
		out, err := f.fill(part, start, resolved, cols)
		part.Release()
		if err != nil {
			return err
		}
		err = yieldChunks(ctx, out, keep[start:end], target, yield)
		out.Release()
		if err != nil {
			return err
		}
		start = end
	}
	return nil
}

func (f *inheritedFields) fill(rows arrow.RecordBatch, start int, resolved map[int]inheritedRow, cols map[int]bool) (arrow.RecordBatch, error) {
	fields := slices.Clone(rows.Columns())
	owned := make([]arrow.Array, 0, len(cols))
	defer func() {
		for _, a := range owned {
			a.Release()
		}
	}()
	for c := range cols {
		col, err := f.fillColumn(fields[c], c, start, resolved)
		if err != nil {
			return nil, err
		}
		fields[c] = col
		owned = append(owned, col)
	}
	return array.NewRecordBatch(rows.Schema(), fields, rows.NumRows()), nil
}

func (f *inheritedFields) fillColumn(col arrow.Array, c, start int, resolved map[int]inheritedRow) (arrow.Array, error) {
	b := array.NewBuilder(memory.DefaultAllocator, col.DataType())
	defer b.Release()
	for i := range col.Len() {
		v := resolved[start+i][c]
		if v == nil {
			if col.IsNull(i) {
				b.AppendNull()
				continue
			}
			switch a := col.(type) {
			case *array.String:
				b.(*array.StringBuilder).Append(a.Value(i))
			case *array.Binary:
				b.(*array.BinaryBuilder).Append(a.Value(i))
			default:
				value, err := scalar.GetScalar(col, i)
				if err != nil {
					return nil, err
				}
				if err := scalar.Append(b, value); err != nil {
					return nil, err
				}
			}
			continue
		}
		if v.length < 0 {
			b.AppendNull()
			continue
		}
		if v.fixed != nil {
			if err := appendFixed(b, v.fixed); err != nil {
				return nil, err
			}
			continue
		}
		data := make([]byte, v.length)
		if _, err := f.file.ReadAt(data, v.offset); err != nil {
			return nil, err
		}
		switch a := b.(type) {
		case *array.StringBuilder:
			a.Append(string(data))
		case *array.BinaryBuilder:
			a.Append(data)
		default:
			return nil, fmt.Errorf("cannot inherit bytes into %s", b.Type())
		}
	}
	return b.NewArray(), nil
}

// Undo the storage conversions in conform when a value comes from a prior
// Iceberg file. Values inherited from the current write already match.
func appendFixed(b array.Builder, v scalar.Scalar) error {
	if x, ok := v.(*scalar.Int32); ok && b.Type().ID() == arrow.INT16 {
		if x.Value < math.MinInt16 || x.Value > math.MaxInt16 {
			return fmt.Errorf("inherited integer outside int16 range")
		}
		b.(*array.Int16Builder).Append(int16(x.Value))
		return nil
	}
	if x, ok := v.(*scalar.Decimal128); ok && b.Type().ID() == arrow.STRING {
		b.(*array.StringBuilder).Append(x.Value.ToString(x.DataType().(*arrow.Decimal128Type).Scale))
		return nil
	}
	return scalar.Append(b, v)
}
