package bigquery

import (
	"context"

	"cloud.google.com/go/bigquery"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
)

// DestinationColumns reads the existing table before the runner plans its writes.
func (s *Sink) DestinationColumns(ctx context.Context, resource string) (conform.Destination, error) {
	d := conform.Destination{FoldNames: true}
	d.Resource = resource
	metadata, err := s.client.DatasetInProject(s.project, s.dataset).Table(resource).Metadata(ctx)
	if isHTTPCode(err, 404) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	addMetadata(&d, metadata)
	return d, nil
}

func addMetadata(d *conform.Destination, m *bigquery.TableMetadata) {
	if keys := m.TableConstraints; keys != nil && keys.PrimaryKey != nil {
		d.PrimaryKey = keys.PrimaryKey.Columns
	}
	for _, f := range m.Schema {
		c := dbprofile.Column{Name: f.Name, Nullable: !f.Required, Type: string(f.Type), Scale: 6}
		if f.Repeated || len(f.Schema) > 0 {
			d.Add(f.Name, conform.Unsupported{Reason: "nested BigQuery field"})
		}
		switch f.Type {
		case bigquery.IntegerFieldType:
			c.Type = "bigint"
		case bigquery.NumericFieldType, bigquery.BigNumericFieldType:
			c.Type = "decimal"
			c.Precision, c.Scale = int(f.Precision), int(f.Scale)
			if c.Precision == 0 {
				c.Precision, c.Scale = 38, 9
				if f.Type == bigquery.BigNumericFieldType {
					c.Precision, c.Scale = bigNumericPrecision, maxBigNumericScale
				}
			}
			if f.Type == bigquery.BigNumericFieldType {
				c.Type = "bignumeric"
			}
		case bigquery.StringFieldType:
			c.Characters = int(f.MaxLength)
		case bigquery.BytesFieldType:
			c.Type = "binary"
			c.Bytes = int(f.MaxLength)
		}
		c.Add(d)
	}
}
