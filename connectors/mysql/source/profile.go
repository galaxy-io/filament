package mysql

import (
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/mysql/internal/mariadb"
	"github.com/galaxy-io/filament/rowmodel"
)

const maxTime = 838*time.Hour + 59*time.Minute + 59*time.Second

// typeProfile is what the source can emit, which is what the server's types hold.
// A sink that holds as much plans no check for the column. A DECIMAL has at
// most 65 digits, the server's fraction digits and no special value, and neither
// has a FLOAT or DOUBLE. A date or datetime stays within years 0 to 9999. A
// TIME is a signed duration up to 838:59:59. A JSON column always holds a
// document. Text may hold a NUL character, and a column in a legacy
// character set may reach the engine as bytes that are not UTF-8.
func (f flavor) typeProfile() conform.Profile {
	calendar := conform.Temporal{
		Min: new(time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)),
		Max: new(time.Date(9999, 12, 31, 23, 59, 59, 999_999_999, time.UTC)),
	}
	maxScale := 30
	if f == flavorMariaDB {
		maxScale = mariadb.MaxDecimalScale
	}
	text := conform.Text{NUL: true, InvalidUTF8: true}
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal:     {conform.Decimal{MaxPrecision: 65, MaxScale: maxScale}},
		rowmodel.LogicalFloat32:     {conform.Float{}},
		rowmodel.LogicalFloat64:     {conform.Float{}},
		rowmodel.LogicalDate:        {calendar},
		rowmodel.LogicalTime:        {conform.Time{Min: -maxTime, Max: maxTime}},
		rowmodel.LogicalTimestamp:   {calendar},
		rowmodel.LogicalTimestampTZ: {calendar},
		rowmodel.LogicalString:      {text},
		rowmodel.LogicalUnknown:     {text},
		rowmodel.LogicalJSON:        {text, conform.JSON{EscapedNUL: true}},
		rowmodel.LogicalBytes:       {conform.Binary{}},
	}}
}
