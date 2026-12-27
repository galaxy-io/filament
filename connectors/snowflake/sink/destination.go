package snowflake

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
)

// DestinationColumns reads the existing table before the runner plans its writes.
func (s *Sink) DestinationColumns(ctx context.Context, resource string) (conform.Destination, error) {
	d := conform.Destination{FoldNames: false}
	d.Resource = resource
	columns, err := s.columnSet(ctx, resource)
	if err != nil || len(columns) == 0 {
		return d, err
	}
	// DESCRIBE returns the declared fractional precision as well as key membership.
	rows, err := s.db.QueryContext(ctx, "DESCRIBE TABLE "+qualified(s.database, s.schema, resource)) //nolint:gosec // quoted identifiers
	if err != nil {
		return d, err
	}
	defer func() { _ = rows.Close() }()
	names, err := rows.Columns()
	if err != nil {
		return d, err
	}
	var name, typ, nullable, key string
	required := map[string]*string{"name": &name, "type": &typ, "null?": &nullable, "primary key": &key}
	values := make([]any, len(names))
	for i, n := range names {
		values[i] = new(any)
		if field, ok := required[strings.ToLower(n)]; ok {
			values[i] = field
			delete(required, strings.ToLower(n))
		}
	}
	if len(required) > 0 {
		return d, fmt.Errorf("incomplete Snowflake column description")
	}
	for rows.Next() {
		if err := rows.Scan(values...); err != nil {
			return d, err
		}
		c := dbprofile.Column{Name: name, Nullable: nullable == "Y", Key: key == "Y"}
		if err := describeColumn(&d, c, typ); err != nil {
			return d, err
		}
	}
	return d, rows.Err()
}

func describeColumn(d *conform.Destination, c dbprofile.Column, typ string) error {
	base, mod, has := strings.Cut(typ, "(")
	c.Type = base
	c.Scale = 9
	switch base {
	case "NUMBER", "VARCHAR", "TEXT", "BINARY", "TIME", "TIMESTAMP_TZ", "TIMESTAMP_NTZ", "TIMESTAMP_LTZ":
	default:
		c.Add(d)
		return nil
	}
	if has {
		modifier, _, closed := strings.Cut(mod, ")")
		if !closed {
			return fmt.Errorf("unterminated Snowflake type for column %q", c.Name)
		}
		size, scale, pair := strings.Cut(modifier, ",")
		n, err := strconv.Atoi(strings.TrimSpace(size))
		if err != nil {
			return fmt.Errorf("invalid Snowflake size for column %q", c.Name)
		}
		switch base {
		case "NUMBER":
			c.Precision, c.Scale = n, 0
			if pair {
				c.Scale, err = strconv.Atoi(strings.TrimSpace(scale))
				if err != nil {
					return err
				}
			}
		case "VARCHAR", "TEXT":
			c.Characters = n
		case "BINARY":
			c.Bytes = n
		case "TIME", "TIMESTAMP_TZ", "TIMESTAMP_NTZ", "TIMESTAMP_LTZ":
			c.Scale = n
		}
	}
	c.Add(d)
	if c.Characters > 0 {
		d.Fields[len(d.Fields)-1].Length = c.Characters
	}
	return nil
}
