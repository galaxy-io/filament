package sqlserver

import (
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// typeProfile is what SQL Server's types hold. A decimal of up to 38 digits
// is a decimal and any other is text in an nvarchar, so its digits and its
// NaN or infinity spelling survive as written. real and float hold no NaN
// and no infinity. date, datetime2 and datetimeoffset run from year 1 to
// 9999 and a time stops before 24:00. nvarchar holds any character, NUL
// included, but only valid text. uniqueidentifier parses its value.
var typeProfile = func() conform.Profile {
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
		rowmodel.LogicalFloat32:     {conform.Float{}, conform.Number{}},
		rowmodel.LogicalFloat64:     {conform.Float{}, conform.Number{}},
		rowmodel.LogicalDate:        {calendar},
		rowmodel.LogicalTime:        {conform.Day, conform.Resolution{}},
		rowmodel.LogicalTimestamp:   {calendar, conform.Resolution{}},
		rowmodel.LogicalTimestampTZ: {calendar, conform.Resolution{}},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalJSON:        {text},
		rowmodel.LogicalUUID:        {conform.UUID{}},
		rowmodel.LogicalBytes:       {conform.Binary{}},
	}}
}()
