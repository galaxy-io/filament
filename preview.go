package filament

import (
	"context"

	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

// SchemaProbe is a worker-local, read-only resource preview.
type SchemaProbe struct {
	Source, Sink                       string
	SourceConfig, SinkConfig           Config
	Resource, Destination              string
	Columns, KeepLimits, RetainColumns []string
	CDC, AppendHistory                 bool
	Review                             schema.Review
	// Revision requests a structured result even when policy blocks the diff.
	Revision *SchemaRevision
}

// SchemaPreviewWorker is an optional read-only worker capability.
type SchemaPreviewWorker interface {
	PreviewSchema(context.Context, SchemaProbe) ([]string, error)
}

// SchemaInspector connects without creating the destination namespace or tables.
type SchemaInspector interface {
	SchemaPolicySink
	DestinationProfiler
	OpenInspection(context.Context, Config) error
	PreviewModels(context.Context, string, rowmodel.Schema, bool) (rowmodel.Schema, rowmodel.Schema, error)
}
