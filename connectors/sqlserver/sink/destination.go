package sqlserver

import (
	"context"
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
)

// DestinationColumns reads the existing table before the runner plans its writes.
func (s *Sink) DestinationColumns(ctx context.Context, resource string) (conform.Destination, error) {
	d := conform.Destination{FoldNames: false}
	d.Resource = resource
	q := `SELECT c.name,TYPE_NAME(c.system_type_id),c.max_length,c.precision,c.scale,c.is_nullable,
 CAST(CASE WHEN EXISTS(SELECT 1 FROM sys.indexes i JOIN sys.index_columns k ON i.object_id=k.object_id AND i.index_id=k.index_id
 WHERE i.is_primary_key=1 AND k.object_id=c.object_id AND k.column_id=c.column_id) THEN 1 ELSE 0 END AS bit),
 CAST(CASE WHEN 'a' COLLATE DATABASE_DEFAULT='A' COLLATE DATABASE_DEFAULT THEN 1 ELSE 0 END AS bit)
 FROM sys.columns c WHERE c.object_id=OBJECT_ID(@p1)`
	rows, err := s.db.QueryContext(ctx, q, quoteIdent(s.schema)+"."+quoteIdent(resource))
	if err != nil {
		return d, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var c dbprofile.Column
		var size int
		if err := rows.Scan(&c.Name, &c.Type, &size, &c.Precision, &c.Scale, &c.Nullable, &c.Key, &d.FoldNames); err != nil {
			return d, err
		}
		switch c.Type {
		case "nvarchar", "nchar":
			c.UTF16 = size / 2
		case "varchar", "char", "binary", "varbinary":
			c.Bytes = size
		case "datetime":
			d.Add(c.Name, conform.Temporal{
				Min: new(time.Date(1753, 1, 1, 0, 0, 0, 0, time.UTC)),
				Max: new(time.Date(9999, 12, 31, 23, 59, 59, 997_000_000, time.UTC)),
			})
		case "smalldatetime":
			d.Add(c.Name, conform.Temporal{
				Min: new(time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)),
				Max: new(time.Date(2079, 6, 6, 23, 59, 29, 998_000_000, time.UTC)),
			})
		case "tinyint":
			c.Type = "uint8"
		}
		c.Add(&d)
	}
	return d, rows.Err()
}
