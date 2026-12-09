// Package postgres wires the postgres source and sink onto the default registry.
// Enable both with a single blank import:
//
//	import _ "github.com/galaxy-io/filament/connectors/postgres"
package postgres

import (
	"github.com/galaxy-io/filament"
	sink "github.com/galaxy-io/filament/connectors/postgres/sink"
	source "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/streamkit"
)

func init() {
	registry.RegisterPositionCodec(source.PositionCodec, 0, source.LSNCodec{})
	registry.RegisterPositionCodec(source.BaselineCodec, 0, streamkit.BaselineCursorCodec{Name: source.BaselineCodec})
	registry.RegisterSource("postgres", false, func() filament.Source { return source.New() })
	registry.RegisterSink("postgres", false, func() filament.Sink { return sink.New() })
}
