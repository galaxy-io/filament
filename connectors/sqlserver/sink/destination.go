package sqlserver

import (
	"context"
	"fmt"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
)

// Legacy varchar collations use single-byte or double-byte Windows code pages.
var codePages = map[int]encoding.Encoding{
	437: charmap.CodePage437, 850: charmap.CodePage850, 874: charmap.Windows874,
	932: japanese.ShiftJIS, 936: simplifiedchinese.GBK, 949: korean.EUCKR, 950: traditionalchinese.Big5,
	1250: charmap.Windows1250,
	1251: charmap.Windows1251,
	1252: charmap.Windows1252,
	1253: charmap.Windows1253,
	1254: charmap.Windows1254,
	1255: charmap.Windows1255,
	1256: charmap.Windows1256,
	1257: charmap.Windows1257,
	1258: charmap.Windows1258,
}

type varcharCharset struct{ encoding.Encoding }

// Prefix measures stateless SQL Server code pages, which preserve ASCII.
func (p varcharCharset) Prefix(v string, maxBytes int) int {
	var enc *encoding.Encoder
	var src [utf8.UTFMax]byte
	var dst [8]byte
	single, _ := p.Encoding.(*charmap.Charmap)
	used, limit := 0, len(v)
	for i, r := range v {
		width := 1
		switch {
		case r < utf8.RuneSelf:
		case single != nil:
			if _, ok := single.EncodeRune(r); !ok {
				return -1
			}
		default:
			if enc == nil {
				enc = p.NewEncoder()
			}
			n := utf8.EncodeRune(src[:], r)
			w, _, err := enc.Transform(dst[:], src[:n], true)
			if err != nil {
				return -1
			}
			width = w
		}
		used += width
		// Validate the entire value even after finding the fitting prefix.
		if maxBytes > 0 && used > maxBytes && limit == len(v) {
			limit = i
		}
	}
	return limit
}

// DestinationColumns reads the existing table before the runner plans its writes.
func (s *Sink) DestinationColumns(ctx context.Context, resource string) (conform.Destination, error) {
	d := conform.Destination{FoldNames: false}
	d.Resource = resource
	q := `SELECT c.name,COALESCE(TYPE_NAME(c.system_type_id),TYPE_NAME(c.user_type_id)),
 COALESCE(CONVERT(int,COLLATIONPROPERTY(c.collation_name,'CodePage')),0),c.max_length,c.precision,c.scale,c.is_nullable,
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
		var size, codePage int
		if err := rows.Scan(&c.Name, &c.Type, &codePage, &size, &c.Precision, &c.Scale, &c.Nullable, &c.Key, &d.FoldNames); err != nil {
			return d, err
		}
		switch c.Type {
		case "nvarchar", "nchar":
			c.UTF16 = size / 2
		case "varchar", "char", "text":
			if c.Type == "text" {
				// sys.columns reports the in-row pointer size for legacy text.
				size = 1<<31 - 1
			}
			if codePage == 65001 {
				c.Bytes = size
				break
			}
			charset, ok := codePages[codePage]
			if !ok {
				d.Add(c.Name, conform.Unsupported{Reason: fmt.Sprintf("unsupported SQL Server code page %d", codePage)})
				break
			}
			d.Add(c.Name, conform.Text{NUL: true, MaxBytes: max(size, 0), Charset: varcharCharset{charset}})
		case "binary", "varbinary":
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
