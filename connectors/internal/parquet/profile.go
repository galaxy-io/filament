package parquet

import (
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// TypeProfile is what a Parquet file holds, which is every value in the
// storage the engine carries it in. A decimal past 38 digits stays the text
// it travels as, a float keeps NaN and the infinities, and a date, time or
// timestamp is a count with no calendar bound. Text and bytes are stored as
// they are.
func TypeProfile() conform.Profile {
	special := conform.Float{NaN: true, Infinity: true}
	calendar := conform.Temporal{Infinity: true}
	text := conform.Text{NUL: true, InvalidUTF8: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal:     {conform.Decimal{Unbounded: true, NaN: true, Infinity: true, Text: true, AnyScale: true}},
		rowmodel.LogicalFloat32:     {special},
		rowmodel.LogicalFloat64:     {special},
		rowmodel.LogicalDate:        {calendar},
		rowmodel.LogicalTimestamp:   {calendar},
		rowmodel.LogicalTimestampTZ: {calendar},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalUUID:        {text},
		rowmodel.LogicalJSON:        {text},
		rowmodel.LogicalBytes:       {conform.Binary{}},
	}}
}
