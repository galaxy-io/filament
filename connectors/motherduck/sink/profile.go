package motherduck

import (
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// typeProfile is what DuckDB's types hold as this sink loads them. A decimal
// of up to 38 digits is a DECIMAL and any other is text in a VARCHAR, so its
// digits and its NaN or infinity spelling survive as written. FLOAT and
// DOUBLE hold every IEEE value. A DATE holds any day the engine carries. The
// appender takes a timestamp from year -290307 on. Dates preserve
// infinity, while timestamp infinities land as null. A TIME stops before
// 24:00. A VARCHAR is valid UTF-8, and the appender ends one at its first
// NUL character, so text lands without them. UUID parses its value.
var typeProfile = func() conform.Profile {
	special := conform.Float{NaN: true, Infinity: true}
	stamp := conform.Temporal{Min: new(time.Date(-290307, 1, 1, 0, 0, 0, 0, time.UTC))}
	text := conform.Text{}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal:     {conform.Decimal{MaxPrecision: 38, MaxScale: 38, Text: true}},
		rowmodel.LogicalInt16:       {conform.Number{}},
		rowmodel.LogicalInt32:       {conform.Number{}},
		rowmodel.LogicalInt64:       {conform.Number{}},
		rowmodel.LogicalFloat32:     {special, conform.Number{}},
		rowmodel.LogicalFloat64:     {special, conform.Number{}},
		rowmodel.LogicalDate:        {conform.Temporal{Infinity: true}},
		rowmodel.LogicalTime:        {conform.Day},
		rowmodel.LogicalTimestamp:   {stamp},
		rowmodel.LogicalTimestampTZ: {stamp},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalJSON:        {text},
		rowmodel.LogicalUUID:        {conform.UUID{}},
		rowmodel.LogicalBytes:       {conform.Binary{}},
	}}
}()
