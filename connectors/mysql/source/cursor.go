package mysql

// An incremental cursor is a NOT NULL datetime, timestamp or integer column,
// or an expression over the table's columns of one of those types, such as
// COALESCE(updated_at, created_at). A configured column is recommended, else
// a conventionally named timestamp, else a table's only eligible column.
// Reads select an expression after the row as a column the row does not
// carry, and take each row's cursor value from it.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/internal/sqlcursor"
	"github.com/galaxy-io/filament/rowmodel"
)

// CustomCursors reports that PlanIncremental takes a cursor expression and a
// start value.
func (s *Source) CustomCursors() bool { return true }

// CursorColumns reports every table column. NOT NULL datetime, timestamp and
// integer columns are eligible. The configured cursor is recommended, else a
// conventionally named timestamp, else the table's only eligible column.
func (s *Source) CursorColumns(ctx context.Context, table string) ([]filament.CursorColumn, error) {
	schema, err := s.Schema(ctx, table)
	if err != nil {
		return nil, err
	}
	explicit := ""
	if s.cursorColumns != nil {
		explicit = s.cursorColumns[table]
	}
	return cursorColumnsFromSchema(schema, explicit), nil
}

func cursorColumnsFromSchema(schema rowmodel.Schema, explicit string) []filament.CursorColumn {
	pk := make(map[string]bool, len(schema.PrimaryKey))
	for _, name := range schema.PrimaryKey {
		pk[name] = true
	}
	out := make([]filament.CursorColumn, 0, len(schema.Fields))
	for _, field := range schema.Fields {
		typed := isCursorType(field.Native)
		eligible := typed && !field.Nullable
		timestamp := isTimestampCursorType(field.Native)
		rank := 0
		if timestamp {
			rank = sqlcursor.ConventionalRank(field.Name)
		}
		if explicit != "" && strings.EqualFold(explicit, field.Name) {
			rank = 1
		}
		warning := ""
		switch {
		case typed && field.Nullable:
			warning = "Durable cursor columns must be NOT NULL"
		case eligible && !timestamp:
			warning = "Picks up new rows only. Use only if every insert and update gets a larger value"
		case eligible && sqlcursor.ConventionalRank(field.Name) == 0:
			warning = "Use only if this timestamp advances on every insert and update"
		}
		out = append(out, filament.CursorColumn{
			SchemaField:      field,
			PrimaryKey:       pk[field.Name],
			Eligible:         eligible,
			Rank:             rank,
			Configurable:     true,
			SupportsLookback: eligible && timestamp,
			Warning:          warning,
		})
	}
	filament.RecommendCursorColumn(out)
	return out
}

// isCursorType reports a type a watermark can follow: a datetime, a timestamp
// or an integer.
func isCursorType(native string) bool { return isTimestampCursorType(native) || isIntType(native) }

func isTimestampCursorType(native string) bool {
	t := baseType(native)
	return t == "datetime" || t == "timestamp"
}

// ref is the SQL a read orders and filters by: the column of alias t, or the
// parenthesized expression.
func (p pkColumn) ref() string {
	if p.expr != "" {
		return "(" + p.expr + ")"
	}
	return "t." + quoteIdent(p.name)
}

// expressionKey is the key column of a validated cursor expression.
func expressionKey(expr, typ string) pkColumn {
	return pkColumn{name: sqlcursor.KeyName(expr), typ: typ, expr: expr}
}

// keyColumns rebuilds a checkpoint's key columns, an expression cursor from
// its recorded text.
func keyColumns(names, types []string) []pkColumn {
	cols := make([]pkColumn, len(names))
	for i, name := range names {
		if expr, ok := sqlcursor.SplitKey(name); ok {
			cols[i] = expressionKey(expr, typeAt(types, i))
			continue
		}
		cols[i] = pkColumn{name: name, typ: typeAt(types, i)}
	}
	return cols
}

// dialect is how MySQL spells a cursor expression and what it may use. A
// read compares the expression against a high watermark taken in an earlier
// statement, and MySQL resolves NOW() and its kin per statement, so no call
// that reads the clock is listed.
var dialect = sqlcursor.Dialect{
	Strings:   `'"`,
	Names:     map[byte]byte{'`': '`'},
	Backslash: true,
	Unquoted: map[byte]string{
		'?': "placeholders are not expressions",
		'#': "comments are not expressions",
	},
	Calls: []string{
		// keywords
		"and", "or", "not", "xor", "in", "is", "between", "like", "case", "when",
		"then", "else", "as", "from", "interval", "distinct", "any", "some", "all",
		"div", "mod",
		// types
		"datetime", "timestamp", "date", "time", "signed", "unsigned", "integer",
		"int", "char", "decimal", "binary",
		// conditional
		"coalesce", "ifnull", "if", "nullif", "greatest", "least",
		// conversion
		"cast", "convert", "from_unixtime", "unix_timestamp", "str_to_date",
		"date_format", "convert_tz",
		// date and time
		"date_add", "date_sub", "adddate", "subdate", "addtime", "subtime",
		"timestampadd", "timestampdiff", "extract",
		// arithmetic and text
		"abs", "ceil", "ceiling", "floor", "round", "truncate", "sign",
		"length", "lower", "upper", "trim",
	},
	NoArgs: []string{"unix_timestamp"},
	Words: map[string]string{
		"select":            "a subquery could read another table",
		"table":             "a subquery could read another table",
		"current_timestamp": "it reads the clock, so unchanged rows would move between runs",
		"current_date":      "it reads the clock, so unchanged rows would move between runs",
		"current_time":      "it reads the clock, so unchanged rows would move between runs",
		"localtime":         "it reads the clock, so unchanged rows would move between runs",
		"localtimestamp":    "it reads the clock, so unchanged rows would move between runs",
		"utc_timestamp":     "it reads the clock, so unchanged rows would move between runs",
		"utc_date":          "it reads the clock, so unchanged rows would move between runs",
		"utc_time":          "it reads the clock, so unchanged rows would move between runs",
	},
}

// describeExpression returns the type of expr over the table, from the
// metadata of a read that returns no rows inside a read-only transaction. The
// probe filters and orders by expr as a read does, so an aggregate or window
// function, which a WHERE clause rejects, fails here and not on the first run.
func (s *Source) describeExpression(ctx context.Context, qualified, expr string) (string, error) {
	if err := dialect.Check(expr); err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", fmt.Errorf("describe cursor expression: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, expressionProbe(qualified, expr)+" LIMIT 0")
	if err != nil {
		return "", fmt.Errorf("cursor expression: %w", err)
	}
	defer func() { _ = rows.Close() }()
	types, err := rows.ColumnTypes()
	if err != nil {
		return "", fmt.Errorf("describe cursor expression: %w", err)
	}
	if len(types) != 1 {
		return "", errors.New("cursor expression must produce exactly one value")
	}
	return driverTypeDecl(types[0].DatabaseTypeName()), nil
}

// expressionProbe selects expr the way an incremental read uses it: in the
// select list, the WHERE clause and the ORDER BY.
func expressionProbe(qualified, expr string) string {
	ref := "(" + expr + ")"
	return "SELECT " + ref + " FROM " + qualified + " t WHERE " + ref + " IS NOT NULL ORDER BY " + ref
}

// driverTypeDecl turns the driver's type name, such as "UNSIGNED BIGINT", into
// the column declaration form the reader casts by, such as "bigint unsigned".
func driverTypeDecl(name string) string {
	t := strings.ToLower(strings.TrimSpace(name))
	if base, ok := strings.CutPrefix(t, "unsigned "); ok {
		return base + " unsigned"
	}
	return t
}

// normalizeStart validates a configured start value against the cursor's
// type and returns it in the server's text form, so a start of 2024-01-01 and
// the plan it produced compare equal on the next run.
func (s *Source) normalizeStart(ctx context.Context, cursor pkColumn, start string) (string, error) {
	start = strings.TrimSpace(start)
	if isIntType(cursor.typ) {
		if isUnsignedType(cursor.typ) {
			if _, err := strconv.ParseUint(start, 10, 64); err != nil {
				return "", fmt.Errorf("cursor start %q is not a %s", start, cursor.typ)
			}
		} else if _, err := strconv.ParseInt(start, 10, 64); err != nil {
			return "", fmt.Errorf("cursor start %q is not a %s", start, cursor.typ)
		}
		return start, nil
	}
	var out sql.NullString
	q := "SELECT CAST(" + castExpr(cursor.typ) + " AS CHAR)"
	if err := s.db.QueryRowContext(ctx, q, start).Scan(&out); err != nil {
		return "", fmt.Errorf("cursor start %q is not a %s: %w", start, cursor.typ, err)
	}
	if !out.Valid {
		return "", fmt.Errorf("cursor start %q is not a %s", start, cursor.typ)
	}
	return out.String, nil
}
