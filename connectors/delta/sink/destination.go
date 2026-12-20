package delta

import (
	"context"
	"encoding/json"

	"github.com/apache/arrow-go/v18/arrow"

	conformance "github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/delta/internal/deltalog"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
)

// DestinationColumns reports the columns of resource's table, so the
// pipeline fits values to an existing table before they are written. A table
// that doesn't exist yet reports none. Delta column names ignore case.
func (s *Sink) DestinationColumns(ctx context.Context, resource string) (conformance.Destination, error) {
	d := conformance.Destination{FoldNames: true}
	d.Resource = resource
	s.mu.Lock()
	logStore := s.logStore
	s.mu.Unlock()
	if logStore == nil {
		return d, errorf("DestinationColumns called before Open")
	}
	if err := checkSegment(resource); err != nil {
		return d, errorf("resource %q: %w", resource, err)
	}
	snap, err := deltalog.NewTable(logStore, s.tableRoot(resource)).Load(ctx)
	if err != nil {
		return d, errorf("%s: read table: %w", resource, err)
	}
	if !snap.Exists() {
		return d, nil
	}
	for _, f := range snap.Schema.Fields {
		destinationColumn(f).Add(&d)
	}
	return d, nil
}

// destinationColumn describes a table column the way dbprofile reads it.
// Delta's float has 4 bytes and its byte is signed, where dbprofile reads a
// plain float as 8 bytes. Timestamps hold microseconds.
func destinationColumn(f deltalog.SchemaField) dbprofile.Column {
	c := dbprofile.Column{Name: f.Name, Nullable: f.Nullable, Scale: 6}
	name, ok := f.Primitive()
	if !ok {
		// struct, array or map: dbprofile marks them unsupported.
		var nested struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(f.Type, &nested)
		c.Type = nested.Type
		if c.Type == "" {
			c.Type = "nested"
		}
		return c
	}
	c.Type = name
	switch name {
	case "float":
		c.Type = "float32"
	case "byte":
		c.Type = "tinyint"
	}
	if t, ok := arrowType(name); ok {
		if dec, ok := t.(*arrow.Decimal128Type); ok {
			c.Type, c.Precision, c.Scale = "decimal", int(dec.Precision), int(dec.Scale)
		}
	}
	return c
}
