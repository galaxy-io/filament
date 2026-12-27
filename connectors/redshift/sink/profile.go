package redshift

import (
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// maxVarcharBytes is the size of VARCHAR(MAX).
const maxVarcharBytes = 65535

type decimalText struct{ conform.Text }

func (t decimalText) ForField(_ string, field, _ rowmodel.Field) conform.Constraint {
	if target, _ := columnTypes(field); target != "VARCHAR(MAX)" {
		return nil
	}
	return t.Text
}

// typeProfile is what Redshift's types hold. A decimal of up to 38 digits is
// a DECIMAL with at most 37 fraction digits, and any other is text in a
// VARCHAR, so its digits and its NaN or infinity spelling survive as
// written. REAL and DOUBLE PRECISION hold every IEEE value. Dates and
// timestamps run from 4713 BC to 294276 AD and have no infinity. VARCHAR(MAX)
// holds 65535 bytes of valid UTF-8 with no NUL character, which also bounds a
// JSON document on its way into SUPER. A UUID lands in a VARCHAR(36).
var typeProfile = func() conform.Profile {
	special := conform.Float{NaN: true, Infinity: true}
	calendar := conform.Temporal{
		Min: new(time.Date(-4712, 1, 1, 0, 0, 0, 0, time.UTC)),
		Max: new(time.Date(294276, 12, 31, 23, 59, 59, 999_999_000, time.UTC)),
	}
	text := conform.Text{MaxBytes: maxVarcharBytes}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal:     {conform.Decimal{Int64At19: true, MaxPrecision: maxDecimalPrecision, MaxScale: maxDecimalPrecision - 1, Text: true}, decimalText{text}},
		rowmodel.LogicalInt16:       {conform.Number{}},
		rowmodel.LogicalInt32:       {conform.Number{}},
		rowmodel.LogicalInt64:       {conform.Number{}},
		rowmodel.LogicalFloat32:     {special, conform.Number{}},
		rowmodel.LogicalFloat64:     {special, conform.Number{}},
		rowmodel.LogicalDate:        {calendar},
		rowmodel.LogicalTime:        {conform.DayThroughMidnight},
		rowmodel.LogicalTimestamp:   {calendar},
		rowmodel.LogicalTimestampTZ: {calendar},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalJSON:        {text, conform.JSON{EscapedNUL: true}},
		rowmodel.LogicalUUID:        {conform.Text{MaxBytes: 36}},
		rowmodel.LogicalBytes:       {conform.Binary{MaxBytes: 16777216}},
	}}
}()
