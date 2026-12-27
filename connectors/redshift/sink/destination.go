package redshift

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
)

// DestinationColumns reads the existing table before the runner plans its writes.
func (s *Sink) DestinationColumns(ctx context.Context, resource string) (conform.Destination, error) {
	d := conform.Destination{FoldNames: true}
	d.Resource = resource
	rows, err := s.pool.Query(ctx, `SELECT c.column_name,c.data_type,c.is_nullable='YES',COALESCE(c.character_maximum_length,0),
 COALESCE(c.numeric_precision,0),COALESCE(c.numeric_scale,0),k.column_name IS NOT NULL
 FROM information_schema.columns c LEFT JOIN (
 SELECT u.table_schema,u.table_name,u.column_name FROM information_schema.key_column_usage u JOIN information_schema.table_constraints t
 ON t.constraint_schema=u.constraint_schema AND t.constraint_name=u.constraint_name AND t.table_name=u.table_name
 WHERE t.constraint_type='PRIMARY KEY') k ON c.table_schema=k.table_schema AND c.table_name=k.table_name AND c.column_name=k.column_name
 WHERE c.table_schema=$1 AND c.table_name=$2`, s.schema, resource)
	if err != nil {
		return d, err
	}
	defer rows.Close()
	for rows.Next() {
		var c dbprofile.Column
		if err := rows.Scan(&c.Name, &c.Type, &c.Nullable, &c.Bytes, &c.Precision, &c.Scale, &c.Key); err != nil {
			return d, err
		}
		addColumn(&d, c)
	}
	return d, rows.Err()
}

func addColumn(d *conform.Destination, c dbprofile.Column) {
	switch strings.ToLower(c.Type) {
	case "character", "char", "bpchar":
		d.Add(c.Name, conform.Text{Charset: ascii{}, MaxBytes: c.Bytes, NUL: true})
		c.Bytes = 0
	}
	c.Add(d)
}

// Only Redshift CHAR requires single-byte UTF-8.
type ascii struct{}

func (ascii) Prefix(v string, maxBytes int) int {
	for i := 0; i < len(v); i++ {
		if v[i] >= utf8.RuneSelf {
			return -1
		}
	}
	if maxBytes > 0 {
		return min(len(v), maxBytes)
	}
	return len(v)
}
