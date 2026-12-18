package bigquery

import (
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

type decimalStorage struct{ conform.Decimal }

func (d decimalStorage) ForField(_ string, field, live rowmodel.Field) conform.Constraint {
	// A wide portable decimal lands as STRING. Only unparameterized
	// BIGNUMERIC uses the partial 77th digit.
	if live.Name != "" {
		field = live
	}
	d.Int256At77 = columnType(field) == "BIGNUMERIC"
	return d.Decimal
}

// typeProfile is what BigQuery's types hold. A decimal of up to 38 digits is
// a NUMERIC or BIGNUMERIC and any other is text in a STRING, so its digits
// and its NaN or infinity spelling survive as written. FLOAT64 holds every
// IEEE value. DATE, DATETIME and TIMESTAMP run from year 1 to 9999 and have
// no infinity, and a TIME stops before 24:00. A STRING is valid UTF-8, and a
// JSON column parses its document.
var typeProfile = func() conform.Profile {
	special := conform.Float{NaN: true, Infinity: true}
	calendar := conform.Temporal{
		Min: new(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)),
		Max: new(time.Date(9999, 12, 31, 23, 59, 59, 999_999_999, time.UTC)),
	}
	text := conform.Text{NUL: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal:     {decimalStorage{conform.Decimal{KeepNative: true, MaxPrecision: bigNumericPrecision, MaxScale: maxDecimalPrecision, Text: true}}},
		rowmodel.LogicalFloat32:     {special},
		rowmodel.LogicalFloat64:     {special},
		rowmodel.LogicalDate:        {calendar},
		rowmodel.LogicalTime:        {conform.Day},
		rowmodel.LogicalTimestamp:   {calendar},
		rowmodel.LogicalTimestampTZ: {calendar},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalArray:       {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalUUID:        {text},
		rowmodel.LogicalJSON:        {text, conform.JSON{EscapedNUL: true}},
		rowmodel.LogicalBytes:       {conform.Binary{}},
	}}
}()
