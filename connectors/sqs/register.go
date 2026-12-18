// Package sqs registers the Amazon SQS sink connector.
package sqs

import (
	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/sqs/sink"
	"github.com/galaxy-io/filament/registry"
)

func init() {
	registry.RegisterSink("sqs", true, func() filament.Sink { return sink.New() })
}
