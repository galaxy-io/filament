package postgres

import (
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

func arrayBound(f rowmodel.Field, labels []string) conform.Constraint {
	e := conform.Elements{Logical: rowmodel.LogicalString, Decode: decodeArray}
	switch {
	case len(labels) > 0:
		e.Bound = conform.Enum{Labels: labels}
	case f.Length > 0:
		e.Bound = conform.Text{MaxChars: f.Length}
	case f.Precision > 0:
		e.Logical = rowmodel.LogicalDecimal
		e.Bound = conform.Decimal{ExtendedScale: true, FixedPrecision: f.Precision, FixedScale: f.Scale, NaN: true, TextStorage: true}
	default:
		return nil
	}
	return e
}

func decodeArray(mem memory.Allocator, v string) (arrow.Array, func(arrow.Array) (string, error), error) {
	m := pgtype.NewMap()
	var a pgtype.Array[pgtype.Text]
	if err := m.Scan(pgtype.TextArrayOID, pgtype.TextFormatCode, []byte(v), &a); err != nil {
		return nil, nil, err
	}
	b := array.NewStringBuilder(mem)
	defer b.Release()
	for _, value := range a.Elements {
		if value.Valid {
			b.Append(value.String)
		} else {
			b.AppendNull()
		}
	}
	encode := func(out arrow.Array) (string, error) {
		for i := range a.Elements {
			if out.IsNull(i) {
				a.Elements[i] = pgtype.Text{}
				continue
			}
			a.Elements[i] = pgtype.Text{String: out.ValueStr(i), Valid: true}
		}
		buf, err := m.Encode(pgtype.TextArrayOID, pgtype.TextFormatCode, a, nil)
		return string(buf), err
	}
	return b.NewArray(), encode, nil
}
