// Package mysql wires the mysql source and sink onto the default registry.
// Enable both with a single blank import:
//
//	import _ "github.com/galaxy-io/filament/connectors/mysql"
package mysql

import (
	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/streamkit"

	sink "github.com/galaxy-io/filament/connectors/mysql/sink"
	source "github.com/galaxy-io/filament/connectors/mysql/source"
)

func init() {
	registry.RegisterPositionCodec(source.PositionCodec, 0, source.GTIDCodec{})
	registry.RegisterPositionCodec(source.BaselineCodec, 0, streamkit.BaselineCursorCodec{Name: source.BaselineCodec})
	registry.RegisterSource("mysql", false, func() filament.Source { return source.New() })
	registry.RegisterSink("mysql", false, func() filament.Sink { return sink.New() })
}
