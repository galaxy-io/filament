package snowflake

import (
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// Filament creates unparameterized VARCHAR and BINARY columns. Existing
// tables can specify larger sizes. Use a conservative calendar for loads.
const (
	defaultTextChars   = 16 << 20
	defaultBinaryBytes = 8 << 20
	maxTextBytes       = 128 << 20
)

var typeProfile = func() conform.Profile {
	special := conform.Float{NaN: true, Infinity: true}
	calendar := conform.Temporal{
		Min: new(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)),
		Max: new(time.Date(9999, 12, 31, 23, 59, 59, 999_999_999, time.UTC)),
	}
	text := conform.Text{DefaultChars: defaultTextChars, MaxBytes: maxTextBytes, NUL: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal:     {conform.Decimal{MaxPrecision: maxNumberPrecision, MaxScale: maxNumberPrecision - 1, Text: true}},
		rowmodel.LogicalFloat32:     {special},
		rowmodel.LogicalFloat64:     {special},
		rowmodel.LogicalDate:        {calendar},
		rowmodel.LogicalTime:        {conform.Day, conform.Resolution{}},
		rowmodel.LogicalTimestamp:   {calendar, conform.Resolution{}},
		rowmodel.LogicalTimestampTZ: {calendar, conform.Resolution{}},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalUUID:        {text},
		rowmodel.LogicalJSON:        {conform.Text{NUL: true, MaxBytes: maxTextBytes}, conform.JSON{EscapedNUL: true}},
		rowmodel.LogicalBytes:       {conform.Binary{DefaultBytes: defaultBinaryBytes}},
	}}
}()
