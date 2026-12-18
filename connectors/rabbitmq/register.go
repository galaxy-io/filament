// Package rabbitmq registers the RabbitMQ Streams source, sink, and offset codec.
package rabbitmq

import (
	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/rabbitmq/sink"
	"github.com/galaxy-io/filament/connectors/rabbitmq/source"
	"github.com/galaxy-io/filament/registry"
)

func init() {
	registry.RegisterPositionCodec(source.PositionCodec, 0, source.OffsetCodec{})
	registry.RegisterSource("rabbitmq", false, func() filament.Source { return source.New() })
	registry.RegisterSink("rabbitmq", true, func() filament.Sink { return sink.New() })
}
