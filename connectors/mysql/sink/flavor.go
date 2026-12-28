package mysql

import (
	"fmt"
	"strings"

	"github.com/galaxy-io/filament/connectors/mysql/internal/mariadb"
	"github.com/galaxy-io/filament/rowmodel"
)

// flavor is the server a sink writes, for the places where a server that speaks
// MySQL's protocol differs from MySQL. The zero value is MySQL.
type flavor uint8

const (
	flavorMySQL flavor = iota
	flavorMariaDB
)

// name is the connector's name and the engine of the schemas whose column types
// the server takes as they are.
func (f flavor) name() string {
	if f == flavorMariaDB {
		return mariadb.Name
	}
	return "mysql"
}

// sinkErrorf prefixes a sink error with the connector's name.
func (f flavor) sinkErrorf(format string, args ...any) error {
	return fmt.Errorf(f.name()+" sink: "+format, args...)
}

// maxDecimalScale is the most fraction digits a decimal column can declare.
func (f flavor) maxDecimalScale() int {
	if f == flavorMariaDB {
		return mariadb.MaxDecimalScale
	}
	return 30
}

// columnTypeFrom picks the destination column type of a field of a schema from
// engine, and reports whether the source's declaration decided it rather than
// the logical type. MySQL and MariaDB take most of each other's declarations as
// written.
func (f flavor) columnTypeFrom(engine string, field rowmodel.Field) (typ string, declared bool) {
	native := strings.ToLower(field.Native)
	switch {
	case native == "":
		return columnType(field), false
	case engine == f.name():
		return field.Native, true
	case engine == mariadb.Name:
		// Types MySQL lacks. A uuid and a vector follow their logical types.
		switch {
		case native == "inet4":
			return "varchar(15)", true
		case native == "inet6":
			return "varchar(45)", true
		case native == "uuid", native == "xmltype", strings.HasPrefix(native, "vector"):
			return columnType(field), false
		}
		return field.Native, true
	case engine == flavorMySQL.name():
		switch {
		case native == "geomcollection":
			return "geometrycollection", true
		case strings.HasPrefix(native, "vector"):
			// MariaDB before 11.7 has no vector type.
			return "longblob", true
		}
		return field.Native, true
	default:
		return columnType(field), false
	}
}
