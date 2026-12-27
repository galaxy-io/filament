package motherduck

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
)

// DuckDB folds only ASCII letters when resolving identifiers. SQL lower
// would also merge distinct identifiers such as Ä and ä.
func identifierMatch(column, value string) string {
	const alphabet = ", 'ABCDEFGHIJKLMNOPQRSTUVWXYZ', 'abcdefghijklmnopqrstuvwxyz')"
	return "translate(" + column + alphabet + " = translate(" + value + alphabet
}

func (s *Sink) tableFilter(resource string) string {
	database := "current_database()"
	if s.database != "" {
		database = quoteLiteral(s.database)
	}
	return identifierMatch("schema_name", quoteLiteral(s.schema)) + " AND " +
		identifierMatch("table_name", quoteLiteral(resource)) + " AND " +
		identifierMatch("database_name", database)
}

// DestinationColumns reads the existing table before the runner plans its writes.
func (s *Sink) DestinationColumns(ctx context.Context, resource string) (conform.Destination, error) {
	d := conform.Destination{FoldNames: true}
	d.Resource = resource
	if s.modeFor(resource) == filament.WriteReplace {
		return d, nil
	}
	conn, err := s.take(ctx)
	if err != nil {
		return d, err
	}
	defer s.put(conn)
	query := `SELECT c.column_name,c.data_type,c.is_nullable,COALESCE(c.numeric_precision,0),COALESCE(c.numeric_scale,0),
 EXISTS (SELECT 1 FROM duckdb_constraints() k WHERE k.table_oid=c.table_oid AND k.database_oid=c.database_oid AND k.constraint_type='PRIMARY KEY' AND list_contains(k.constraint_column_names,c.column_name))
 FROM duckdb_columns() c WHERE ` + s.tableFilter(resource)
	rows, err := conn.conn.(driver.QueryerContext).QueryContext(ctx, query, nil)
	if err != nil {
		return d, err
	}
	defer func() { _ = rows.Close() }()
	values := make([]driver.Value, 6)
	for {
		err := rows.Next(values)
		if errors.Is(err, io.EOF) {
			return d, nil
		}
		if err != nil {
			return d, err
		}
		c := dbprofile.Column{Name: fmt.Sprint(values[0]), Type: fmt.Sprint(values[1]), Nullable: values[2] == true, Key: values[5] == true}
		if _, err := fmt.Sscan(fmt.Sprint(values[3]), &c.Precision); err != nil {
			return d, err
		}
		if _, err := fmt.Sscan(fmt.Sprint(values[4]), &c.Scale); err != nil {
			return d, err
		}
		switch {
		case strings.HasSuffix(c.Type, "[]"):
			d.Add(c.Name, conform.Unsupported{Reason: "nested DuckDB list"})
		case strings.HasPrefix(c.Type, "ENUM("):
			labels, err := dbprofile.EnumLabels(c.Type)
			if err != nil {
				return d, err
			}
			d.Add(c.Name, conform.Enum{Labels: labels})
		case c.Type == "FLOAT":
			c.Type = "float32"
		}
		c.Add(&d)
	}
}
