package postgres

// An incremental cursor is a NOT NULL timestamp or integer column, or an
// expression over the table's columns of one of those types, such as
// COALESCE(updated_at, created_at). A configured column is recommended, else
// a conventionally named timestamp, else a table's only eligible column.
// Reads select an expression after the row as a text column the row does not
// carry, and take each row's cursor value from it.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/internal/sqlcursor"
	"github.com/galaxy-io/filament/rowmodel"
)

// CustomCursors reports that PlanIncremental takes a cursor expression and a
// start value.
func (s *Source) CustomCursors() bool { return true }

// CursorColumns reports every table column. NOT NULL timestamp and integer
// columns are eligible. The configured cursor is recommended, else a
// conventionally named timestamp, else the table's only eligible column.
func (s *Source) CursorColumns(ctx context.Context, table string) ([]filament.CursorColumn, error) {
	schema, err := s.Schema(ctx, table)
	if err != nil {
		return nil, err
	}
	return cursorColumnsFromSchema(schema, s.cursorColumns[table]), nil
}

func cursorColumnsFromSchema(schema rowmodel.Schema, explicit string) []filament.CursorColumn {
	pk := make(map[string]bool, len(schema.PrimaryKey))
	for _, name := range schema.PrimaryKey {
		pk[name] = true
	}
	configured := fieldIndex(schema.Fields, explicit)
	out := make([]filament.CursorColumn, 0, len(schema.Fields))
	for i, field := range schema.Fields {
		typed := isCursorType(field.Native)
		eligible := typed && !field.Nullable
		timestamp := isTimestampType(field.Native)
		rank := 0
		if timestamp {
			rank = sqlcursor.ConventionalRank(field.Name)
		}
		if i == configured {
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
			SchemaField: field, PrimaryKey: pk[field.Name], Eligible: eligible, Rank: rank,
			Configurable: true, SupportsLookback: eligible && timestamp, Warning: warning,
		})
	}
	filament.RecommendCursorColumn(out)
	return out
}

// fieldIndex finds the configured cursor column: the field named exactly
// name, else the only field whose name matches it ignoring case, else -1.
// PostgreSQL names are case-sensitive, so "UpdatedAt" and "updatedat" can
// both exist and an exact name must pick its own column.
func fieldIndex(fields []rowmodel.Field, name string) int {
	if name == "" {
		return -1
	}
	folded, matches := -1, 0
	for i, field := range fields {
		switch {
		case field.Name == name:
			return i
		case strings.EqualFold(field.Name, name):
			folded, matches = i, matches+1
		}
	}
	if matches != 1 {
		return -1
	}
	return folded
}

// isCursorType reports a type a watermark can follow: a timestamp or an integer.
func isCursorType(native string) bool { return isTimestampType(native) || isIntType(native) }

// ref is the SQL a read orders and filters by: the column of alias t, or the
// parenthesized expression.
func (c pkColumn) ref() string {
	if c.expr != "" {
		return "(" + c.expr + ")"
	}
	return "t." + pgx.Identifier{c.name}.Sanitize()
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

// dialect is how PostgreSQL spells a cursor expression and what it may use.
var dialect = sqlcursor.Dialect{
	Strings: "'",
	Names:   map[byte]byte{'"': '"'},
	Forbidden: map[byte]string{
		// E'...' strings, and plain ones when standard_conforming_strings is
		// off, escape a quote with a backslash.
		'\\': "a backslash escape could hide the end of a string",
	},
	Unquoted:      map[byte]string{'$': "dollar quotes and parameters are not expressions"},
	UnicodePrefix: true,
	Calls: []string{
		// keywords
		"and", "or", "not", "in", "is", "between", "like", "ilike", "similar",
		"case", "when", "then", "else", "as", "from", "at", "zone", "distinct",
		"any", "some", "all",
		// types
		"timestamp", "timestamptz", "date", "time", "timetz", "interval",
		"int", "int2", "int4", "int8", "integer", "smallint", "bigint",
		"numeric", "decimal", "real", "float4", "float8", "text", "varchar",
		"char", "character", "varying", "bpchar",
		// conditional
		"coalesce", "nullif", "greatest", "least",
		// conversion
		"cast", "to_timestamp", "to_date", "to_char", "to_number",
		// date and time. now(), random() and age(), whose one-argument
		// form reads the current date, stay out
		"extract", "date_part", "date_trunc", "date_bin", "make_date", "make_time",
		"make_timestamp", "make_timestamptz", "make_interval", "timezone",
		"isfinite", "justify_days", "justify_hours", "justify_interval",
		// arithmetic and text
		"abs", "ceil", "ceiling", "floor", "round", "trunc", "mod", "sign", "div",
		"length", "lower", "upper", "trim", "btrim",
	},
	Words: map[string]string{
		"select":            "a subquery could read another table",
		"table":             "a subquery could read another table",
		"uescape":           "a Unicode escape could hide a function name",
		"current_timestamp": "it reads the clock, so unchanged rows would move between runs",
		"current_date":      "it reads the clock, so unchanged rows would move between runs",
		"current_time":      "it reads the clock, so unchanged rows would move between runs",
		"localtimestamp":    "it reads the clock, so unchanged rows would move between runs",
		"localtime":         "it reads the clock, so unchanged rows would move between runs",
	},
	Literal: func(text string) error {
		if word := relativeStartWord(text); word != "" {
			return fmt.Errorf("cursor expression must not use the literal %q: it resolves to the time a run reads, so unchanged rows would move", word)
		}
		return nil
	},
}

// describeExpression returns the type of expr over the table. It prepares a
// probe in a read-only transaction, which parses and binds it without running
// it. The probe filters and orders by expr as a read does, so an aggregate or
// window function, which a WHERE clause rejects, fails here and not on the
// first run.
func (s *Source) describeExpression(ctx context.Context, qualified, expr string) (string, error) {
	if err := dialect.Check(expr); err != nil {
		return "", err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return "", fmt.Errorf("describe cursor expression: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	desc, err := tx.Prepare(ctx, "", expressionProbe(qualified, expr))
	if err != nil {
		return "", fmt.Errorf("cursor expression: %w", err)
	}
	if len(desc.Fields) != 1 {
		return "", errors.New("cursor expression must produce exactly one value")
	}
	var typ string
	if err := tx.QueryRow(ctx, "SELECT format_type($1::oid, NULL)", desc.Fields[0].DataTypeOID).Scan(&typ); err != nil {
		return "", fmt.Errorf("describe cursor expression: %w", err)
	}
	return typ, nil
}

// expressionProbe selects expr the way an incremental read uses it: in the
// select list, the WHERE clause and the ORDER BY.
func expressionProbe(qualified, expr string) string {
	ref := "(" + expr + ")"
	return "SELECT " + ref + " FROM " + qualified + " t WHERE " + ref + " IS NOT NULL ORDER BY " + ref
}

// normalizeStart validates a configured start value against the cursor's
// type and returns it in the server's text form, so a start of 2024-01-01 and
// the plan it produced compare equal on the next run.
func (s *Source) normalizeStart(ctx context.Context, cursor pkColumn, start string) (string, error) {
	if word := relativeStartWord(start); word != "" {
		return "", fmt.Errorf("cursor start %q is relative (%s); PostgreSQL resolves it again on every run, which would reset the checkpoint, so give an absolute value", start, word)
	}
	var out string
	q := fmt.Sprintf("SELECT ($1::%s)::text", cursor.typ)
	if err := s.pool.QueryRow(ctx, q, strings.TrimSpace(start)).Scan(&out); err != nil {
		return "", fmt.Errorf("cursor start %q is not a %s: %w", start, cursor.typ, err)
	}
	return out, nil
}

// relativeStartWords are the special date and time inputs PostgreSQL resolves
// against the clock each time it casts them.
var relativeStartWords = []string{"now", "today", "tomorrow", "yesterday"}

// relativeStartWord returns the relative special input in start, or "".
func relativeStartWord(start string) string {
	for _, field := range strings.FieldsFunc(strings.ToLower(start), func(r rune) bool {
		return r < 'a' || r > 'z'
	}) {
		if slices.Contains(relativeStartWords, field) {
			return field
		}
	}
	return ""
}
