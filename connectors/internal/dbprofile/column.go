// Package dbprofile translates SQL catalog measurements into column constraints.
package dbprofile

import (
	"strings"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// Column contains measurements reported by a catalog. Text lengths are
// independent because some databases constrain both bytes and characters.
type Column struct {
	Name, Type                                 string
	Nullable, Key                              bool
	Precision, Scale, Bytes, Characters, UTF16 int
}

// Add preserves protections even for columns with no additional value bounds.
func (c Column) Add(d *conform.Destination) {
	f := rowmodel.Field{Name: c.Name, Native: c.Type, Nullable: c.Nullable}
	if c.Key {
		d.PrimaryKey = append(d.PrimaryKey, c.Name)
	}
	base, _, _ := strings.Cut(strings.ToLower(c.Type), "(")
	switch base {
	case "decimal", "numeric", "number", "bignumeric":
		f.Logical, f.Precision, f.Scale = rowmodel.LogicalDecimal, c.Precision, c.Scale
	case "int8", "tinyint":
		d.Add(c.Name, conform.IntegerRange{Min: -128, Max: 127})
	case "uint8", "utinyint":
		d.Add(c.Name, conform.IntegerRange{Max: 255})
	case "uint16", "usmallint":
		d.Add(c.Name, conform.IntegerRange{Max: 65535})
	case "uint32", "uinteger":
		d.Add(c.Name, conform.IntegerRange{Max: 4294967295})
	case "uint64", "ubigint":
		d.Add(c.Name, conform.IntegerRange{Max: 1<<63 - 1})
	case "int16", "smallint", "short":
		f.Logical = rowmodel.LogicalInt16
	case "int32", "int", "integer":
		f.Logical = rowmodel.LogicalInt32
	case "int64", "bigint", "long":
		f.Logical = rowmodel.LogicalInt64
	case "real", "float32":
		f.Logical = rowmodel.LogicalFloat32
	case "float", "double", "double precision", "float64":
		f.Logical = rowmodel.LogicalFloat64
	case "binary", "varbinary", "bytea", "blob":
		f.Logical, f.Length = rowmodel.LogicalBytes, max(c.Bytes, 0)
	case "text", "varchar", "nvarchar", "nchar", "char", "character varying", "character", "string", "fixedstring":
		f.Logical = rowmodel.LogicalString
		if c.Characters > 0 || c.Bytes > 0 || c.UTF16 > 0 {
			d.Add(c.Name, conform.Text{MaxChars: max(c.Characters, 0), MaxBytes: max(c.Bytes, 0), MaxUTF16: max(c.UTF16, 0), NUL: true, InvalidUTF8: true})
		}
	case "time", "datetime2", "datetimeoffset", "datetime64", "timestamp_ntz", "timestamp_tz", "timestamp_ltz":
		if c.Scale >= 0 && c.Scale < 6 {
			f.Resolution = 1
			for i := c.Scale; i < 6; i++ {
				f.Resolution *= 10
			}
		}
	case "struct", "list", "array", "map", "tuple", "nested", "object":
		d.Add(c.Name, conform.Unsupported{Reason: "nested storage requires a typed nested schema"})
	}
	d.Fields = append(d.Fields, f)
}
