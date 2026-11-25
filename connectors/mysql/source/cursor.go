package mysql

// An incremental cursor is a NOT NULL datetime, timestamp or integer column,
// or an expression over the table's columns of one of those types, such as
// COALESCE(updated_at, created_at). The source recommends no column by name.
// A table with exactly one eligible column uses it, and any other table needs
// the pipeline resource cursor.
//
// The checkpoint names an expression cursor exprPrefix + the expression, so a
// changed expression reads as a changed cursor and resets the watermark, and a
// resumed read rebuilds its SQL from the checkpoint alone. Reads select the
// expression after the row as a column the row does not carry, and take each
// row's cursor value from it.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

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
// statement separator, comment or placeholder outside quotes, or a
// parenthesis that closes the wrapping one. The server then parses the
// expression when it describes it, so what remains is an expression or an
// error.
func checkExpression(expr string) error {
	if expr == "" {
		return errors.New("cursor expression is empty")
	}
	if len(expr) > maxExpressionLen {
		return fmt.Errorf("cursor expression is longer than %d characters", maxExpressionLen)
	}
	// MySQL separates tokens with whitespace exprWords does not know, such
	// as form feed, which would hide a call. An expression needs none of it.
	if err := checkControlChars(expr); err != nil {
		return err
	}
	depth := 0
	var quote byte // the open quote character, 0 outside one
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if quote != 0 {
			switch {
			case c == '\\' && quote != '`':
				i++ // a backslash escapes the next character inside a string
			case c == quote && i+1 < len(expr) && expr[i+1] == quote:
				i++ // a doubled quote escapes itself
			case c == quote:
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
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
		case '?':
			return errors.New("cursor expression must not contain '?'")
		case '#':
			return errors.New("cursor expression must not contain a comment")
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
	return checkExpressionScope(expr)
}

// checkExpressionScope keeps an expression to the table's own columns and to
// values that hold from one statement to the next.
func checkExpressionScope(expr string) error {
	for _, w := range exprWords(expr) {
		switch {
		case w.text == "select" || w.text == "table":
			// A subquery could read another table under the source's login.
			return errors.New("cursor expression must not contain a subquery; use the table's own columns")
		case slices.Contains(movingFunctions, w.text) || w.text == "unix_timestamp" && w.emptyCall:
			return fmt.Errorf("cursor expression must not use %s: its value changes while a run reads, which would skip rows", strings.ToUpper(w.text))
		}
	}
	return nil
}

// movingFunctions return a different value from one statement to the next.
// A read compares the expression against a high watermark taken in an
// earlier statement, so a value that moved would drop rows from the read.
var movingFunctions = []string{
	"now", "current_timestamp", "localtime", "localtimestamp", "sysdate",
	"curdate", "current_date", "curtime", "current_time",
	"utc_timestamp", "utc_date", "utc_time", "rand", "uuid", "uuid_short",
}

// exprWord is a bare word of an expression outside quotes, lowercased. call
// reports a '(' after it, and emptyCall a call without arguments.
type exprWord struct {
	text            string
	call, emptyCall bool
}

// exprWords lists the bare words of an expression checkExpression accepted.
func exprWords(expr string) []exprWord {
	var words []exprWord
	isStart := func(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80 }
	isPart := func(c byte) bool { return isStart(c) || c >= '0' && c <= '9' || c == '$' }
	skipSpace := func(j int) int {
		for j < len(expr) && (expr[j] == ' ' || expr[j] == '\t' || expr[j] == '\n' || expr[j] == '\r') {
			j++
		}
		return j
	}
	for i := 0; i < len(expr); {
		c := expr[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			i = skipQuoted(expr, i)
		case isStart(c) && (i == 0 || !isPart(expr[i-1])):
			j := i
			for j < len(expr) && isPart(expr[j]) {
				j++
			}
			w := exprWord{text: strings.ToLower(expr[i:j])}
			if k := skipSpace(j); k < len(expr) && expr[k] == '(' {
				w.call = true
				if k = skipSpace(k + 1); k < len(expr) && expr[k] == ')' {
					w.emptyCall = true
				}
			}
			words = append(words, w)
			i = j
		default:
			i++
		}
	}
	return words
}

// skipQuoted returns the index just past the quoted run that opens at i. A
// doubled quote escapes itself, and a backslash escapes the next character
// inside a string.
func skipQuoted(expr string, i int) int {
	quote := expr[i]
	for j := i + 1; j < len(expr); j++ {
		switch {
		case expr[j] == '\\' && quote != '`':
			j++
		case expr[j] == quote && j+1 < len(expr) && expr[j+1] == quote:
			j++
		case expr[j] == quote:
			return j + 1
		}
	}
	return len(expr)
}

// checkKeyNames rejects a column whose name starts with exprPrefix, which a
// checkpoint would read back as an expression.
func checkKeyNames(cols []pkColumn) error {
	for _, c := range cols {
		if c.expr == "" && strings.HasPrefix(c.name, exprPrefix) {
			return fmt.Errorf("column %q cannot be a cursor or key column: checkpoints reserve the %q prefix for cursor expressions", c.name, exprPrefix)
		}
	}
	return nil
}

// describeExpression returns the type of expr over the table, from the
// metadata of a read that returns no rows inside a read-only transaction. The
// probe filters and orders by expr as a read does, so an aggregate or window
// function, which a WHERE clause rejects, fails here and not on the first run.
func (s *Source) describeExpression(ctx context.Context, qualified, expr string) (string, error) {
	if err := checkExpression(expr); err != nil {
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

// checkControlChars rejects control characters other than tab, newline and
// carriage return.
func checkControlChars(expr string) error {
	for i := 0; i < len(expr); i++ {
		if c := expr[i]; c < 0x20 && c != '\t' && c != '\n' && c != '\r' || c == 0x7f {
			return errors.New("cursor expression must not contain control characters")
		}
	}
	return nil
}
