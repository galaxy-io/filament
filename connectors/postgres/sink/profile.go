package postgres

import (
	"maps"
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// maxFieldBytes is the largest value Postgres stores in one field.
const maxFieldBytes = 1<<30 - 1

type jsonStorage struct{ conform.JSON }

func (j jsonStorage) ForField(sourceEngine string, field, live rowmodel.Field) conform.Constraint {
	native := live.Native
	if live.Name == "" {
		native = columnType(field, sourceEngine == engine)
	}
	if native == "json" {
		return conform.JSON{EscapedNUL: true, UnpairedSurrogates: true}
	}
	return j.JSON
}

// typeProfile is what Postgres's types hold. numeric takes a declared
// precision of up to 1000 digits or none at all, and holds NaN and, since
// Postgres 14, the infinities in unconstrained numeric. The text of a wide
// decimal must be plain digits. real and double precision hold every IEEE
// value. Dates and timestamps start at Julian day zero and hold the infinity
// sentinels. A timestamp ends in 294276 AD, past what the engine's
// microsecond storage reaches, so only its lower bound can be crossed. A
// time runs through 24:00. Text is valid UTF-8 with no NUL character, jsonb
// parses its document and refuses the escape \u0000, and uuid parses its
// value.
var typeProfile = func() conform.Profile {
	special := conform.Float{NaN: true, Infinity: true}
	first := time.Date(-4713, 11, 24, 0, 0, 0, 0, time.UTC)
	stamp := conform.Temporal{
		Min:      &first,
		Max:      new(time.Date(294276, 12, 31, 23, 59, 59, 999_999_000, time.UTC)),
		Infinity: true,
	}
	text := conform.Text{MaxBytes: maxFieldBytes}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalInt16:   {conform.Number{}},
		rowmodel.LogicalInt32:   {conform.Number{}},
		rowmodel.LogicalInt64:   {conform.Number{}},
		rowmodel.LogicalDecimal: {conform.Decimal{ExtendedScale: true, MaxPrecision: 1000, MaxScale: 1000, Unbounded: true, NaN: true, Infinity: true, InfinityUnboundedOnly: true}},
		rowmodel.LogicalFloat32: {special, conform.Number{}},
		rowmodel.LogicalFloat64: {special, conform.Number{}},
		rowmodel.LogicalDate: {conform.Temporal{
			Min:      &first,
			Max:      new(time.Date(5874897, 12, 31, 0, 0, 0, 0, time.UTC)),
			Infinity: true,
		}},
		rowmodel.LogicalTime:        {conform.DayThroughMidnight, conform.Resolution{}},
		rowmodel.LogicalTimestamp:   {stamp, conform.Resolution{}},
		rowmodel.LogicalTimestampTZ: {stamp, conform.Resolution{}},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalJSON:        {text, jsonStorage{conform.JSON{MaxIntegerDigits: 131072, MaxFractionDigits: 16383}}},
		rowmodel.LogicalUUID:        {conform.UUID{}},
		rowmodel.LogicalBytes:       {conform.Binary{MaxBytes: maxFieldBytes}},
	}}
}()

// numericInfinityVersion is the first server_version_num whose numeric holds
// the infinities.
const numericInfinityVersion = 140000

// TypeProfile is what the server the sink is connected to holds. Before
// Postgres 14 numeric has no infinity, so one lands as null. It answers with
// the spec's profile until the sink is open.
func (t *Sink) TypeProfile() conform.Profile {
	return profileFor(t.serverVersion)
}

func profileFor(serverVersion int) conform.Profile {
	if serverVersion == 0 || serverVersion >= numericInfinityVersion {
		return typeProfile
	}
	types := maps.Clone(typeProfile.Types)
	numeric := types[rowmodel.LogicalDecimal][0].(conform.Decimal)
	numeric.Infinity = false
	types[rowmodel.LogicalDecimal] = []conform.Constraint{numeric}
	return conform.Profile{Types: types}
}
