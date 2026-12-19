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

// columnTypeFrom picks the destination column type of a field of a schema from
// engine. MySQL and MariaDB take most of each other's declarations as written.
func (f flavor) columnTypeFrom(engine string, field rowmodel.Field) string {
	native := strings.ToLower(field.Native)
	switch {
	case engine == f.name():
		return columnType(field, true)
	case engine == mariadb.Name:
		// Types MySQL lacks. A uuid and a vector follow their logical types.
		switch {
		case native == "inet4":
			return "varchar(15)"
		case native == "inet6":
			return "varchar(45)"
		case native == "uuid", native == "xmltype", strings.HasPrefix(native, "vector"):
			return columnType(field, false)
		}
		return columnType(field, true)
	case engine == flavorMySQL.name():
		switch {
		case native == "geomcollection":
			return "geometrycollection"
		case strings.HasPrefix(native, "vector"):
			// MariaDB before 11.7 has no vector type.
			return "longblob"
		}
		return columnType(field, true)
	default:
		return columnType(field, false)
	}
}
