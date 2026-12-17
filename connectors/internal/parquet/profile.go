package parquet

import (
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// TypeProfile normalizes decimal scales into [0, precision] without rounding.
// Decimals wider than 38 digits travel as text. A float keeps NaN and the
// infinities, and a date, time or
// timestamp is a count with no calendar bound. Text and bytes are stored as
// they are.
func TypeProfile() conform.Profile {
	special := conform.Float{NaN: true, Infinity: true}
	calendar := conform.Temporal{Infinity: true}
	text := conform.Text{NUL: true, InvalidUTF8: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal:     {conform.Decimal{Unbounded: true, NaN: true, Infinity: true, Text: true}},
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
