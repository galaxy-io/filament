// Package delta registers the Delta Lake sink.
package delta

import (
	"github.com/galaxy-io/filament"
	sink "github.com/galaxy-io/filament/connectors/delta/sink"
	"github.com/galaxy-io/filament/registry"
)

// init registers the delta sink on the process-wide default registry. A
// consumer enables it with a blank import:
//
//	import _ "github.com/galaxy-io/filament/connectors/delta"
func init() {
	registry.RegisterSink("delta", false, func() filament.Sink { return sink.New() })
}
