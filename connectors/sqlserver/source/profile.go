package sqlserver

import (
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// typeProfile is what the source can emit, which is what SQL Server's types
// hold. A sink that holds as much plans no check for the column. A decimal
// has at most 38 digits and no special value, and neither has a real or
// float. date, datetime2 and datetimeoffset stay within years 1 to 9999 and
// a time stops before 24:00. A uniqueidentifier is always a UUID. Text may
// hold a NUL character. JSON is read from a text column, so nothing vouches
// for it being a document and the profile makes no claim about it.
var typeProfile = func() conform.Profile {
	calendar := conform.Temporal{
		Min: new(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)),
		Max: new(time.Date(9999, 12, 31, 23, 59, 59, 999_999_999, time.UTC)),
	}
	text := conform.Text{NUL: true, InvalidUTF8: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal:     {conform.Decimal{MaxPrecision: 38, MaxScale: 38}},
		rowmodel.LogicalFloat32:     {conform.Float{}},
		rowmodel.LogicalFloat64:     {conform.Float{}},
		rowmodel.LogicalDate:        {calendar},
		rowmodel.LogicalTime:        {conform.Day},
		rowmodel.LogicalTimestamp:   {calendar},
		rowmodel.LogicalTimestampTZ: {calendar},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalJSON:        {text},
		rowmodel.LogicalUUID:        {conform.UUID{}},
		rowmodel.LogicalBytes:       {conform.Binary{}},
	}}
}()
