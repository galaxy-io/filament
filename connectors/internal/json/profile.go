package jsonencoder

import (
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// TypeProfile is what the encoder's JSON text holds. A decimal is a number
// of any length, including exponent notation. The values
// JSON has no number for are written as strings: a float or decimal NaN or
// infinity, and a date or timestamp at any year, its infinity sentinels
// included. A time runs through 24:00. A string is valid UTF-8, and a JSON
// column is written into the row as it is, so it must be a document. A sink
// whose only encoding is this one declares it.
func TypeProfile() conform.Profile {
	special := conform.Float{NaN: true, Infinity: true}
	calendar := conform.Temporal{Infinity: true}
	text := conform.Text{NUL: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal:     {conform.Decimal{Unbounded: true, NaN: true, Infinity: true, AnyScale: true, Exponent: true}},
		rowmodel.LogicalFloat32:     {special},
		rowmodel.LogicalFloat64:     {special},
		rowmodel.LogicalDate:        {calendar},
		rowmodel.LogicalTime:        {conform.DayThroughMidnight},
		rowmodel.LogicalTimestamp:   {calendar},
		rowmodel.LogicalTimestampTZ: {calendar},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalUUID:        {text},
		rowmodel.LogicalJSON:        {text, conform.JSON{EscapedNUL: true}},
		rowmodel.LogicalBytes:       {conform.Binary{}},
	}}
}
