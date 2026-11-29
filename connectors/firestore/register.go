// Package firestore registers the Google Cloud Firestore source with the
// default registry. Enable it with a blank import:
//
//	import _ "github.com/galaxy-io/filament/connectors/firestore"
package firestore

import (
	"github.com/galaxy-io/filament"
	source "github.com/galaxy-io/filament/connectors/firestore/source"
	"github.com/galaxy-io/filament/registry"
)

func init() {
	registry.RegisterSource("firestore", true, func() filament.Source { return source.New() })
}
