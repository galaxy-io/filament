package clickhouse

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
)

// DestinationColumns reads the existing table before the runner plans its writes.
func (s *Sink) DestinationColumns(ctx context.Context, resource string) (conform.Destination, error) {
	d := conform.Destination{FoldNames: false}
	d.Resource = resource
	if s.modeFor(resource) == filament.WriteReplace {
		return d, nil
	}
	rows, err := s.conn.Query(ctx, "SELECT name,type,is_in_primary_key FROM system.columns WHERE database=? AND table=?", s.database, resource)
	if err != nil {
		return d, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var c dbprofile.Column
		var key uint8
		if err := rows.Scan(&c.Name, &c.Type, &key); err != nil {
			return d, err
		}
		c.Key = key != 0
		c.Type = unwrap(c.Type, "LowCardinality")
		c.Nullable = strings.HasPrefix(c.Type, "Nullable(")
		c.Type = unwrap(c.Type, "Nullable")
		switch {
		case strings.HasPrefix(c.Type, "FixedString("):
			if _, err := fmt.Sscanf(c.Type, "FixedString(%d)", &c.Bytes); err != nil {
				return d, err
			}
		case strings.HasPrefix(c.Type, "Decimal("):
			if _, err := fmt.Sscanf(c.Type, "Decimal(%d, %d)", &c.Precision, &c.Scale); err != nil {
				return d, err
			}
		case strings.HasPrefix(c.Type, "DateTime64("):
			if _, err := fmt.Sscanf(c.Type, "DateTime64(%d", &c.Scale); err != nil {
				return d, err
			}
		case strings.HasPrefix(c.Type, "Enum"):
			labels, err := dbprofile.EnumLabels(c.Type)
			if err != nil {
				return d, err
			}
			d.Add(c.Name, conform.Enum{Labels: labels})
		}
		c.Add(&d)
		switch {
		case c.Type == "Date":
			d.Add(c.Name, conform.Temporal{Min: new(time.Unix(0, 0).UTC()), Max: new(time.Date(2149, 6, 6, 0, 0, 0, 0, time.UTC))})
		case c.Type == "DateTime" || strings.HasPrefix(c.Type, "DateTime("):
			d.Add(c.Name, conform.Temporal{Min: new(time.Unix(0, 0).UTC()), Max: new(time.Unix(1<<32-1, 0).UTC())})
			d.Fields[len(d.Fields)-1].Resolution = 1_000_000
		}
	}
	return d, rows.Err()
}

func unwrap(typ, name string) string {
	if inner, ok := strings.CutPrefix(typ, name+"("); ok {
		return strings.TrimSuffix(inner, ")")
	}
	return typ
}
