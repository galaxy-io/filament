package postgres

// An incremental cursor is a NOT NULL timestamp or integer column, or an
// expression over the table's columns of one of those types, such as
// COALESCE(updated_at, created_at). The source recommends no column by name.
// A table with exactly one eligible column uses it, and any other table needs
// the pipeline resource cursor.
//
// The checkpoint names an expression cursor exprPrefix + the expression, so a
// changed expression reads as a changed cursor and resets the watermark, and a
// resumed read rebuilds its SQL from the checkpoint alone. Reads select the
// expression after the row as a text column the row does not carry, and take
// each row's cursor value from it.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/rowmodel"
)

// exprPrefix marks a checkpoint key column that is an expression.
const exprPrefix = "expr:"

// metaCursorStart is the checkpoint meta key of a configured start value, in
// checkpoint text. A plan whose cursor has not advanced reads after it.
const metaCursorStart = "cursor_start"

// maxExpressionLen bounds a cursor expression.
const maxExpressionLen = 1000

// CustomCursors reports that PlanIncremental takes a cursor expression and a
// start value.
func (s *Source) CustomCursors() bool { return true }

// cursorNamePriority lists conventional names for a timestamp that advances
// on every change, most preferred first. A timestamp with one of them is
// recommended as the cursor.
var cursorNamePriority = []string{
	"updated_at", "modified_at", "last_modified_at", "last_updated_at", "updated", "modified",
}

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
	out := make([]filament.CursorColumn, 0, len(schema.Fields))
	for _, field := range schema.Fields {
		typed := isCursorType(field.Native)
		eligible := typed && !field.Nullable
		timestamp := isTimestampType(field.Native)
		rank := 0
		if timestamp {
			rank = conventionalRank(field.Name)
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
		case eligible && conventionalRank(field.Name) == 0:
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

// conventionalRank ranks a conventional cursor name from 2, after the
// configured cursor, and returns 0 for any other name.
func conventionalRank(name string) int {
	for i, candidate := range cursorNamePriority {
		if strings.EqualFold(name, candidate) {
			return i + 2
		}
	}
	return 0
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
	return pkColumn{name: exprPrefix + expr, typ: typ, expr: expr}
}

// keyColumns rebuilds a checkpoint's key columns, an expression cursor from
// its recorded text.
func keyColumns(names, types []string) []pkColumn {
	cols := make([]pkColumn, len(names))
	for i, name := range names {
		if expr, ok := strings.CutPrefix(name, exprPrefix); ok {
			cols[i] = expressionKey(expr, typeAt(types, i))
			continue
		}
		cols[i] = pkColumn{name: name, typ: typeAt(types, i)}
	}
	return cols
}

// checkExpression rejects text that is not a single scalar expression: a
// statement separator, comment, dollar quote or parameter outside quotes, or
// a parenthesis that closes the wrapping one. The server then parses the
// expression when it describes it, so what remains is an expression or an
// error.
func checkExpression(expr string) error {
	if expr == "" {
		return errors.New("cursor expression is empty")
	}
	if len(expr) > maxExpressionLen {
		return fmt.Errorf("cursor expression is longer than %d characters", maxExpressionLen)
	}
	depth := 0
	var quote byte // the open quote character, 0 outside one
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if quote != 0 {
			if c == quote {
				if i+1 < len(expr) && expr[i+1] == quote {
					i++ // a doubled quote escapes itself
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return errors.New("cursor expression closes a parenthesis it did not open")
			}
		case ';':
			return errors.New("cursor expression must not contain ';'")
		case '$':
			return errors.New("cursor expression must not contain '$'")
		case '-', '/':
			if i+1 < len(expr) && (expr[i:i+2] == "--" || expr[i:i+2] == "/*") {
				return errors.New("cursor expression must not contain a comment")
			}
		}
	}
	if quote != 0 {
		return errors.New("cursor expression has an unterminated quote or identifier")
	}
	if depth != 0 {
		return errors.New("cursor expression has an unclosed parenthesis")
	}
	return nil
}

// describeExpression returns the type of expr over the table. It prepares a
// probe in a read-only transaction, which parses and binds it without running
// it. The probe filters and orders by expr as a read does, so an aggregate or
// window function, which a WHERE clause rejects, fails here and not on the
// first run.
func (s *Source) describeExpression(ctx context.Context, qualified, expr string) (string, error) {
	if err := checkExpression(expr); err != nil {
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
	var out string
	q := fmt.Sprintf("SELECT ($1::%s)::text", cursor.typ)
	if err := s.pool.QueryRow(ctx, q, strings.TrimSpace(start)).Scan(&out); err != nil {
		return "", fmt.Errorf("cursor start %q is not a %s: %w", start, cursor.typ, err)
	}
	return out, nil
}
