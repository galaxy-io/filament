package sqlserver

// A custom cursor replaces the table's cursor column with an expression over
// its columns, such as COALESCE(updated_at, created_at), and may start the
// first run at a value instead of a backfill.
//
// The checkpoint names an expression cursor exprPrefix + the expression, so
// a changed expression reads as a changed cursor and resets the watermark,
// and a resumed read rebuilds its SQL from the checkpoint alone. Reads select
// the expression ahead of the row as a column the row does not carry, and
// take each row's cursor value from it.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/galaxy-io/filament/connectors/internal/sqlcursor"
)

// CustomCursors reports that PlanIncremental takes a cursor expression and a
// start value.
func (s *Source) CustomCursors() bool { return true }

// expressionKey is the key column of a validated cursor expression.
func expressionKey(expr, decl string) keyColumn {
	return keyColumn{name: sqlcursor.KeyName(expr), decl: decl, expr: expr}
}

// ref is the SQL a read orders and filters by: the column of alias t, or the
// parenthesized expression.
func (k keyColumn) ref() string {
	if k.expr != "" {
		return "(" + k.expr + ")"
	}
	return "t." + quoteIdent(k.name)
}

// dialect is how T-SQL spells a cursor expression and what it may use. A
// read compares the expression against a high watermark taken in an earlier
// statement, so no call whose value moves between statements is listed, and
// a user-defined function, which T-SQL calls by a schema-qualified name, is
// refused with every other call not listed.
var dialect = sqlcursor.Dialect{
	Strings: "'",
	Names:   map[byte]byte{'"': '"', '[': ']'},
	Unquoted: map[byte]string{
		'@': "variables and @@ functions such as @@DBTS read server state",
	},
	Calls: []string{
		// keywords
		"and", "or", "not", "in", "is", "between", "like", "case", "when", "then",
		"else", "as", "any", "some", "all",
		// types
		"datetime", "datetime2", "datetimeoffset", "smalldatetime", "date", "time",
		"int", "bigint", "smallint", "tinyint", "decimal", "numeric", "float", "real",
		"binary", "varbinary", "char", "varchar", "nchar", "nvarchar",
		// conditional
		"coalesce", "isnull", "nullif", "iif", "greatest", "least",
		// conversion
		"cast", "convert", "try_cast", "try_convert",
		// date and time
		"dateadd", "datediff", "datediff_big", "datepart", "datetrunc", "eomonth",
		"datefromparts", "datetime2fromparts", "datetimefromparts",
		"datetimeoffsetfromparts", "smalldatetimefromparts", "timefromparts",
		"switchoffset", "todatetimeoffset",
		// arithmetic and text
		"abs", "ceiling", "floor", "round", "sign", "len", "lower", "upper",
		"trim", "ltrim", "rtrim",
	},
	Words: map[string]string{
		"select":            "a subquery could read another table",
		"current_timestamp": "it reads the clock, so unchanged rows would move between runs",
		"current_date":      "it reads the clock, so unchanged rows would move between runs",
	},
}

// describeExpression asks the server for the type of expr over the table,
// which parses and binds it without reading a row.
func (s *Source) describeExpression(ctx context.Context, t *table, expr string) (string, error) {
	if err := dialect.Check(expr); err != nil {
		return "", err
	}
	const q = `SELECT system_type_name, error_message FROM sys.dm_exec_describe_first_result_set(@p1, NULL, 0)`
	// The probe filters and orders by expr as a read does, so an aggregate or
	// window function, which a WHERE clause rejects, fails here and not on
	// the first run.
	ref := "(" + expr + ")"
	probe := "SELECT " + ref + " AS c FROM " + t.qualified + " t WHERE " + ref + " IS NOT NULL ORDER BY " + ref
	rows, err := s.db.QueryContext(ctx, q, probe) //nolint:gosec // probe is a parameter the server parses, never runs
	if err != nil {
		return "", fmt.Errorf("describe cursor expression: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var decls []string
	for rows.Next() {
		var decl, msg sql.NullString
		if err := rows.Scan(&decl, &msg); err != nil {
			return "", fmt.Errorf("describe cursor expression: %w", err)
		}
		if msg.Valid {
			return "", fmt.Errorf("cursor expression: %s", msg.String)
		}
		decls = append(decls, strings.ToLower(decl.String))
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("describe cursor expression: %w", err)
	}
	if len(decls) != 1 || decls[0] == "" {
		return "", errors.New("cursor expression must produce exactly one value")
	}
	return decls[0], nil
}

// normalizeStart validates a configured start value against the cursor's
// type and returns it in checkpoint text, the form a read writes, so a start
// of 2024-01-01 and the plan it produced compare equal on the next run. A
// rowversion takes hex (0x00000000000007D1) or a decimal integer.
func (s *Source) normalizeStart(ctx context.Context, k keyColumn, start string) (string, error) {
	start = strings.TrimSpace(start)
	var arg any = start
	target := k.decl
	if isBinaryDecl(k.decl) {
		b, err := parseBinaryStart(start)
		if err != nil {
			return "", err
		}
		arg, target = b, "binary(8)"
	}
	rows, err := queryKeys(ctx, s.db, "SELECT CAST(@p1 AS "+target+")", arg)
	if err != nil {
		return "", fmt.Errorf("cursor start %q is not a %s: %w", start, k.decl, err)
	}
	if len(rows) != 1 || len(rows[0]) != 1 {
		return "", fmt.Errorf("cursor start %q is not a %s", start, k.decl)
	}
	return rows[0][0], nil
}

func parseBinaryStart(start string) ([]byte, error) {
	var n *big.Int
	if h, ok := strings.CutPrefix(strings.ToLower(start), "0x"); ok {
		if len(h)%2 == 1 {
			h = "0" + h
		}
		b, err := hex.DecodeString(h)
		if err != nil || len(b) > 8 {
			return nil, fmt.Errorf("cursor start %q is not an 8-byte hex rowversion", start)
		}
		n = new(big.Int).SetBytes(b)
	} else if v, ok := new(big.Int).SetString(start, 10); ok && v.Sign() >= 0 && v.BitLen() <= 64 {
		n = v
	} else {
		return nil, fmt.Errorf("cursor start %q is not a rowversion; use hex such as 0x00000000000007D1 or an integer", start)
	}
	return n.FillBytes(make([]byte, 8)), nil
}
