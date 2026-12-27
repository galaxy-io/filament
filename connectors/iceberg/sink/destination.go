package iceberg

import (
	"context"
	"errors"
	"slices"

	iceberg "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"

	conformance "github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
)

// DestinationColumns reads the existing table before the runner plans its writes.
func (s *Sink) DestinationColumns(ctx context.Context, resource string) (conformance.Destination, error) {
	d := conformance.Destination{FoldNames: false}
	d.Resource = resource
	tbl, err := s.cat.LoadTable(ctx, s.tableIdent(resource))
	if errors.Is(err, catalog.ErrNoSuchTable) || errors.Is(err, catalog.ErrNoSuchNamespace) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	schema := tbl.Schema()
	for _, f := range schema.Fields() {
		c := dbprofile.Column{Name: f.Name, Type: f.Type.Type(), Nullable: !f.Required, Key: slices.Contains(schema.IdentifierFieldIDs, f.ID), Scale: 6}
		switch typ := f.Type.(type) {
		case iceberg.DecimalType:
			c.Precision, c.Scale = typ.Precision(), typ.Scale()
		case iceberg.Float32Type:
			c.Type = "float32"
		}
		c.Add(&d)
	}
	return d, nil
}
