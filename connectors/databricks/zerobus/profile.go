package zerobus

import (
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// typeProfile is what Delta's types hold. A decimal of up to 38 digits is a
// DECIMAL and any other is text in a STRING, so its digits and its NaN or
// infinity spelling survive as written. FLOAT and DOUBLE hold every IEEE
// value. DATE, TIMESTAMP and TIMESTAMP_NTZ run from year 1 to 9999 and have
// no infinity. Delta has no time of day, so a time lands as its text in a
// STRING. A STRING is valid UTF-8.
var typeProfile = func() conform.Profile {
	special := conform.Float{NaN: true, Infinity: true}
	calendar := conform.Temporal{
		Min: new(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)),
		Max: new(time.Date(9999, 12, 31, 23, 59, 59, 999_999_999, time.UTC)),
	}
	text := conform.Text{NUL: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal:     {conform.Decimal{MaxPrecision: 38, MaxScale: 38, Text: true}},
		rowmodel.LogicalInt16:       {conform.Number{}},
		rowmodel.LogicalInt32:       {conform.Number{}},
		rowmodel.LogicalInt64:       {conform.Number{}},
		rowmodel.LogicalFloat32:     {special, conform.Number{}},
		rowmodel.LogicalFloat64:     {special, conform.Number{}},
		rowmodel.LogicalDate:        {calendar},
		rowmodel.LogicalTime:        {conform.Day, conform.LandsAs{Logical: rowmodel.LogicalString}},
		rowmodel.LogicalTimestamp:   {calendar},
		rowmodel.LogicalTimestampTZ: {calendar},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalUUID:        {text},
		rowmodel.LogicalJSON:        {text},
		rowmodel.LogicalBytes:       {conform.Binary{}},
	}}
}()
