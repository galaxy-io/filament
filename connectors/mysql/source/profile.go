package mysql

import (
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// typeProfile is what the source can emit, which is what MySQL's types hold.
// A sink that holds as much plans no check for the column. A DECIMAL has at
// most 65 digits and 30 fraction digits and no special value, and neither
// has a FLOAT or DOUBLE. A date or datetime stays within years 0 to 9999. A
// TIME outside the day is nulled and counted by the source, so what it emits
// stops before 24:00. A JSON column always holds a
// document. Text may hold a NUL character, and a column in a legacy
// character set may reach the engine as bytes that are not UTF-8.
var typeProfile = func() conform.Profile {
	calendar := conform.Temporal{
		Min: new(time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)),
		Max: new(time.Date(9999, 12, 31, 23, 59, 59, 999_999_999, time.UTC)),
	}
	text := conform.Text{NUL: true, InvalidUTF8: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal:     {conform.Decimal{MaxPrecision: 65, MaxScale: 30}},
		rowmodel.LogicalFloat32:     {conform.Float{}},
		rowmodel.LogicalFloat64:     {conform.Float{}},
		rowmodel.LogicalDate:        {calendar},
		rowmodel.LogicalTime:        {conform.Day},
		rowmodel.LogicalTimestamp:   {calendar},
		rowmodel.LogicalTimestampTZ: {calendar},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalJSON:        {text, conform.JSON{EscapedNUL: true}},
		rowmodel.LogicalBytes:       {conform.Binary{}},
	}}
}()
