package postgres

import (
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// maxFieldBytes is the largest value Postgres stores in one field.
const maxFieldBytes = 1<<30 - 1

// typeProfile is what the source can emit, which is what Postgres's types
// hold. A sink that holds as much plans no check for the column. numeric
// arrives as plain digits, with NaN and the infinities, and since Postgres
// 15 with a scale outside its precision. Text never has a NUL character,
// but a database in the SQL_ASCII encoding can hold bytes that are not
// UTF-8. json keeps the text it was given, which is always a document and
// may spell the escape \u0000.
var typeProfile = func() conform.Profile {
	special := conform.Float{NaN: true, Infinity: true}
	first := time.Date(-4713, 11, 24, 0, 0, 0, 0, time.UTC)
	stamp := conform.Temporal{
		Min:      &first,
		Max:      new(time.Date(294276, 12, 31, 23, 59, 59, 999_999_000, time.UTC)),
		Infinity: true,
	}
	text := conform.Text{MaxBytes: maxFieldBytes, InvalidUTF8: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal: {conform.Decimal{MaxPrecision: 1000, MaxScale: 1000, Unbounded: true, NaN: true, Infinity: true, InfinityUnboundedOnly: true, AnyScale: true}},
		rowmodel.LogicalFloat32: {special},
		rowmodel.LogicalFloat64: {special},
		rowmodel.LogicalDate: {conform.Temporal{
			Min:      &first,
			Max:      new(time.Date(5874897, 12, 31, 0, 0, 0, 0, time.UTC)),
			Infinity: true,
		}},
		rowmodel.LogicalTime:        {conform.DayThroughMidnight},
		rowmodel.LogicalTimestamp:   {stamp},
		rowmodel.LogicalTimestampTZ: {stamp},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalJSON:        {text, conform.JSON{EscapedNUL: true}},
		rowmodel.LogicalUUID:        {conform.UUID{}},
		rowmodel.LogicalBytes:       {conform.Binary{MaxBytes: maxFieldBytes}},
	}}
}()
