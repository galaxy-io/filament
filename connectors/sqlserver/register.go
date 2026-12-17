// Package sqlserver registers the Microsoft SQL Server and Azure SQL sources
// and sinks with the default registry. Each pair runs the same reader or
// writer and differs only in the connection settings it accepts. Enable them with a blank import:
//
//	import _ "github.com/galaxy-io/filament/connectors/sqlserver"
package sqlserver

import (
	"github.com/galaxy-io/filament"
	sink "github.com/galaxy-io/filament/connectors/sqlserver/sink"
	source "github.com/galaxy-io/filament/connectors/sqlserver/source"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/streamkit"
)

func init() {
	registry.RegisterSource("sqlserver", true, func() filament.Source { return source.New() })
	registry.RegisterSource("azuresql", true, func() filament.Source { return source.NewAzureSQL() })
	registry.RegisterSink("sqlserver", true, func() filament.Sink { return sink.New() })
	registry.RegisterSink("azuresql", true, func() filament.Sink { return sink.NewAzureSQL() })
	registry.RegisterPositionCodec(source.PositionCodec, 0, source.LSNCodec{})
	registry.RegisterPositionCodec(source.BaselineCodec, 0, streamkit.BaselineCursorCodec{Name: source.BaselineCodec})
}
