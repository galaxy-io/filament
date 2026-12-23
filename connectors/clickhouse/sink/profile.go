package clickhouse

import (
	"math"
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// typeProfile is what ClickHouse's types hold as this sink loads them. A
// Decimal has a declared precision of up to 76 digits, so a decimal with
// none lands as Decimal(38,9), and it holds no NaN and no infinity. Float32
// and Float64 hold every IEEE value. Date32 and DateTime64 run from 1900 to
// 2299. The driver counts a DateTime64 in nanoseconds, which end in 2262,
// so that is where a timestamp stops. Neither type has an infinity. A time
// lands as its text and stops before 24:00. A String holds any bytes. UUID
// parses its value.
var typeProfile = func() conform.Profile {
	special := conform.Float{NaN: true, Infinity: true}
	first := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	stamp := conform.Temporal{Min: &first, Max: new(time.Unix(0, math.MaxInt64).UTC())}
	text := conform.Text{NUL: true, InvalidUTF8: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal: {conform.Decimal{
			MaxPrecision: 76, MaxScale: 76,
			DefaultPrecision: 38, DefaultScale: 9,
		}},
		rowmodel.LogicalInt16:       {conform.Number{}},
		rowmodel.LogicalInt32:       {conform.Number{}},
		rowmodel.LogicalInt64:       {conform.Number{}},
		rowmodel.LogicalFloat32:     {special, conform.Number{}},
		rowmodel.LogicalFloat64:     {special, conform.Number{}},
		rowmodel.LogicalDate:        {conform.Temporal{Min: &first, Max: new(time.Date(2299, 12, 31, 0, 0, 0, 0, time.UTC))}},
		rowmodel.LogicalTime:        {conform.Day, conform.Resolution{}},
		rowmodel.LogicalTimestamp:   {stamp, conform.Resolution{}},
		rowmodel.LogicalTimestampTZ: {stamp, conform.Resolution{}},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalJSON:        {text},
		rowmodel.LogicalUUID:        {conform.UUID{}},
		rowmodel.LogicalBytes:       {conform.Binary{}},
	}}
}()
