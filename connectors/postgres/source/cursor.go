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
	"slices"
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
	configured := fieldIndex(schema.Fields, explicit)
	out := make([]filament.CursorColumn, 0, len(schema.Fields))
	for i, field := range schema.Fields {
		typed := isCursorType(field.Native)
		eligible := typed && !field.Nullable
		timestamp := isTimestampType(field.Native)
		rank := 0
		if timestamp {
			rank = conventionalRank(field.Name)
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
	// E'...' strings, and plain ones when standard_conforming_strings is
	// off, escape a quote with a backslash, which the quote scan below does
	// not follow. A cursor expression has no use for one.
	if strings.ContainsRune(expr, '\\') {
		return errors.New("cursor expression must not contain '\\'")
	}
	// PostgreSQL separates tokens with form feed and vertical tab too, which
	// would hide a call from exprWords. An expression needs neither.
	if err := checkControlChars(expr); err != nil {
		return err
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
		case '&':
			// U&"name" UESCAPE '!' spells an identifier exprWords cannot
			// follow to a call, and U&'...' needs no place in a cursor.
			if i > 0 && (expr[i-1] == 'u' || expr[i-1] == 'U') && (i == 1 || !isIdentPart(expr[i-2])) {
				return errors.New("cursor expression must not contain Unicode escapes (U&)")
			}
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

// checkExpressionScope keeps an expression to the table's own columns and a
// row's own value. SELECT and TABLE start a subquery, and built-in functions
// such as table_to_xml or query_to_xml read other tables without one, either
// under the source's login. So a call must name an allowed function,
// unquoted and unqualified.
func checkExpressionScope(expr string) error {
	for _, w := range exprWords(expr) {
		switch {
		case !w.quoted && (w.text == "select" || w.text == "table"):
			return errors.New("cursor expression must not contain a subquery; use the table's own columns")
		case !w.quoted && w.text == "uescape":
			return errors.New("cursor expression must not contain Unicode escapes (UESCAPE)")
		case !w.quoted && slices.Contains(runClockWords, w.text):
			return fmt.Errorf("cursor expression must not use %s: its value depends on when a run reads, so unchanged rows would move", strings.ToUpper(w.text))
		case w.call && (w.quoted || w.qualified || !slices.Contains(allowedCalls, w.text)):
			return fmt.Errorf("cursor expression must not call %s; use date, time, conditional and arithmetic functions over the table's own columns", w.text)
		}
	}
	for _, literal := range exprLiterals(expr) {
		if word := relativeStartWord(literal); word != "" {
			return fmt.Errorf("cursor expression must not use the literal %q: it resolves to the time a run reads, so unchanged rows would move", word)
		}
	}
	return nil
}

// runClockWords read the clock without parentheses. Like now(), each gives
// a run's own time, so a row's cursor would change from one run to the next.
var runClockWords = []string{"current_timestamp", "current_date", "current_time", "localtimestamp", "localtime"}

// isIdentPart reports a byte that continues a bare identifier.
func isIdentPart(c byte) bool {
	return c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

// exprLiterals lists the contents of an expression's string literals.
func exprLiterals(expr string) []string {
	var out []string
	for i := 0; i < len(expr); {
		switch expr[i] {
		case '"':
			i = skipQuoted(expr, i, '"')
		case '\'':
			end := skipQuoted(expr, i, '\'')
			out = append(out, strings.ReplaceAll(expr[i+1:max(end-1, i+1)], "''", "'"))
			i = end
		default:
			i++
		}
	}
	return out
}

// allowedCalls are the words a cursor expression may follow with '(': the
// keywords that can precede a parenthesis, type names in a cast, and
// built-in functions that compute a value from their arguments alone. A
// row's cursor must stay the same from one run to the next, so functions
// that read the clock, now() included, stay out, as do random() and
// age(), whose one-argument form reads the current date.
var allowedCalls = []string{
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
	// date and time
	"extract", "date_part", "date_trunc", "date_bin", "make_date", "make_time",
	"make_timestamp", "make_timestamptz", "make_interval", "timezone",
	"isfinite", "justify_days", "justify_hours", "justify_interval",
	// arithmetic and text
	"abs", "ceil", "ceiling", "floor", "round", "trunc", "mod", "sign", "div",
	"length", "lower", "upper", "trim", "btrim",
}

// exprWord is an identifier or keyword of an expression outside string
// literals: bare ones lowercased, as the server folds them, and quoted ones
// as written. call reports a '(' after it, so the word names a function,
// and qualified a '.' before it, so it is the last part of a dotted name.
type exprWord struct {
	text                    string
	quoted, call, qualified bool
}

// exprWords lists the words of an expression checkExpression accepted.
func exprWords(expr string) []exprWord {
	var words []exprWord
	isStart := func(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80 }
	isPart := func(c byte) bool { return isStart(c) || c >= '0' && c <= '9' || c == '$' }
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
	afterDot := false // the last token was a '.'
	for i := 0; i < len(expr); {
		c := expr[i]
		var w exprWord
		switch {
		case isSpace(c):
			i++
			continue
		case c == '.':
			i, afterDot = i+1, true
			continue
		case c == '\'':
			i, afterDot = skipQuoted(expr, i, '\''), false
			continue
		case c == '"':
			end := skipQuoted(expr, i, '"')
			w = exprWord{text: strings.ReplaceAll(expr[i+1:max(end-1, i+1)], `""`, `"`), quoted: true}
			i = end
		case isStart(c) && (i == 0 || !isPart(expr[i-1])):
			j := i
			for j < len(expr) && isPart(expr[j]) {
				j++
			}
			w, i = exprWord{text: strings.ToLower(expr[i:j])}, j
		default:
			i, afterDot = i+1, false
			continue
		}
		w.qualified, afterDot = afterDot, false
		j := i
		for j < len(expr) && isSpace(expr[j]) {
			j++
		}
		w.call = j < len(expr) && expr[j] == '('
		words = append(words, w)
	}
	return words
}

// skipQuoted returns the index just past the quoted run that opens at i,
// where a doubled quote escapes itself.
func skipQuoted(expr string, i int, quote byte) int {
	for j := i + 1; j < len(expr); j++ {
		if expr[j] != quote {
			continue
		}
		if j+1 < len(expr) && expr[j+1] == quote {
			j++
			continue
		}
		return j + 1
	}
	return len(expr)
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
