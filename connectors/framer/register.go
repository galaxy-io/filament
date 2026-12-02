package framer

import (
	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/registry"
)

// The composition root supplies the inbox through stream.Sources.
func init() {
	registry.RegisterSource("framer", true, func() filament.Source { return New() })
}
