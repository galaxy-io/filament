// Package mariadb wires the mariadb source and sink onto the default registry.
// Both are the MySQL connector's source and sink set for a MariaDB server.
// Enable both with a single blank import:
//
//	import _ "github.com/galaxy-io/filament/connectors/mariadb"
package mariadb

import (
	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/registry"

	sink "github.com/galaxy-io/filament/connectors/mysql/sink"
	source "github.com/galaxy-io/filament/connectors/mysql/source"
)

func init() {
	registry.RegisterSource("mariadb", false, func() filament.Source { return source.NewMariaDB() })
	registry.RegisterSink("mariadb", false, func() filament.Sink { return sink.NewMariaDB() })
}
