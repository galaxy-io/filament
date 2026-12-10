package alchemy

import (
	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/registry"
)

// Name is the connector's registered name.
const Name = "alchemy"

func init() {
	registry.RegisterSource(Name, false, func() filament.Source { return New() })
}
