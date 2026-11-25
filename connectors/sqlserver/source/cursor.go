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
	"slices"
	"strings"
)

// CustomCursors reports that PlanIncremental takes a cursor expression and a
// start value.
func (s *Source) CustomCursors() bool { return true }

// exprPrefix marks a checkpoint key column that is an expression.
const exprPrefix = "expr:"

// metaCursorStart is the checkpoint meta key of a configured start value, in
// checkpoint text. A plan whose cursor has not advanced reads after it.
const metaCursorStart = "cursor_start"

// maxExpressionLen bounds a cursor expression.
const maxExpressionLen = 1000

// expressionKey is the key column of a validated cursor expression.
func expressionKey(expr, decl string) keyColumn {
	return keyColumn{name: exprPrefix + expr, decl: decl, expr: expr}
}

// ref is the SQL a read orders and filters by: the column of alias t, or the
// parenthesized expression.
func (k keyColumn) ref() string {
	if k.expr != "" {
		return "(" + k.expr + ")"
	}
	return "t." + quoteIdent(k.name)
}

// checkExpression rejects text that is not a single scalar expression: a
// statement separator or comment outside quotes, or a parenthesis that closes
// the wrapping one. The server then parses the expression when it describes
// it, so what remains is an expression or an error.
func checkExpression(expr string) error {
	if expr == "" {
		return errors.New("cursor expression is empty")
	}
	if len(expr) > maxExpressionLen {
		return fmt.Errorf("cursor expression is longer than %d characters", maxExpressionLen)
	}
	depth := 0
	var quote byte // the closing character of the open quote, 0 outside one
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if quote != 0 {
			if c == quote {
				if i+1 < len(expr) && expr[i+1] == quote {
					i++ // doubled closing character escapes itself
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '[':
			quote = ']'
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return errors.New("cursor expression closes a parenthesis it did not open")
			}
		case ';':
			return errors.New("cursor expression must not contain ';'")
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

// checkExpressionScope keeps an expression to the table's own columns and
// built-in functions, as the documentation defines it. A subquery or a
// rowset function could read another table or server under the source's
// login, and so could a user-defined function, which T-SQL always calls by a
// schema-qualified name. A function whose value moves from one statement to
// the next is refused too: a read compares the expression against a high
// watermark taken in an earlier statement, so a moved value would drop rows.
func checkExpressionScope(expr string) error {
	// T-SQL separates tokens with whitespace exprWords does not know, such
	// as form feed, which would hide a call. An expression needs none of it.
	for i := 0; i < len(expr); i++ {
		if c := expr[i]; c < 0x20 && c != '\t' && c != '\n' && c != '\r' || c == 0x7f {
			return errors.New("cursor expression must not contain control characters")
		}
	}
	for _, w := range exprWords(expr) {
		switch {
		case !w.quoted && (w.text == "select" || strings.HasPrefix(w.text, "open") && w.call):
			return errors.New("cursor expression must not contain a subquery or rowset function; use the table's own columns")
		case w.call && (w.qualified || w.quoted):
			// A built-in is called by its bare name, so a qualified or
			// delimited call names a user-defined function.
			return errors.New("cursor expression must not call a schema-qualified or delimited function; use built-in functions over the table's own columns")
		case !w.quoted && strings.HasPrefix(w.text, "@"):
			// @@DBTS and the other @@ functions report server state that
			// moves between statements, and a variable has no value here.
			return fmt.Errorf("cursor expression must not use %s", strings.ToUpper(w.text))
		case !w.quoted && slices.Contains(movingFunctions, w.text):
			return fmt.Errorf("cursor expression must not use %s: its value changes while a run reads, which would skip rows", strings.ToUpper(w.text))
		}
	}
	return nil
}

// movingFunctions return a different value from one statement to the next.
var movingFunctions = []string{
	"getdate", "getutcdate", "sysdatetime", "sysutcdatetime", "sysdatetimeoffset",
	"current_timestamp", "newid", "newsequentialid", "rand", "crypt_gen_random",
	"min_active_rowversion",
}

// exprWord is a name of an expression outside string literals: a bare word
// lowercased, or a bracketed or double-quoted name as written, with quoted
// set. call reports a '(' after it, and qualified a '.' before it, so the
// name is a later part of a multi-part name.
type exprWord struct {
	text                    string
	quoted, call, qualified bool
}

// exprWords lists the names of an expression checkExpression accepted.
func exprWords(expr string) []exprWord {
	var words []exprWord
	isStart := func(c byte) bool {
		return c == '_' || c == '@' || c == '#' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
	}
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
		case c == '\'':
			i, afterDot = skipQuoted(expr, i, '\''), false
			continue
		case c == '.':
			i, afterDot = i+1, true
			continue
		case c == '"' || c == '[':
			end := byte('"')
			if c == '[' {
				end = ']'
			}
			j := skipQuoted(expr, i, end)
			w = exprWord{text: expr[i+1 : max(j-1, i+1)], quoted: true}
			i = j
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
		k := i
		for k < len(expr) && isSpace(expr[k]) {
			k++
		}
		w.call = k < len(expr) && expr[k] == '('
		words = append(words, w)
	}
	return words
}

// skipQuoted returns the index just past the quoted run that opens at i and
// closes with end, where a doubled end escapes itself.
func skipQuoted(expr string, i int, end byte) int {
	for j := i + 1; j < len(expr); j++ {
		if expr[j] != end {
			continue
		}
		if j+1 < len(expr) && expr[j+1] == end {
			j++
			continue
		}
		return j + 1
	}
	return len(expr)
}

// checkKeyNames rejects a cursor or key column whose name starts with
// exprPrefix, which a checkpoint would read back as an expression.
func checkKeyNames(cursor keyColumn, pks []column) error {
	names := []string{}
	if cursor.expr == "" {
		names = append(names, cursor.name)
	}
	for _, c := range pks {
		names = append(names, c.name)
	}
	for _, name := range names {
		if strings.HasPrefix(name, exprPrefix) {
			return fmt.Errorf("column %q cannot be a cursor or key column: checkpoints reserve the %q prefix for cursor expressions", name, exprPrefix)
		}
	}
	return nil
}

// describeExpression asks the server for the type of expr over the table,
// which parses and binds it without reading a row.
func (s *Source) describeExpression(ctx context.Context, t *table, expr string) (string, error) {
	if err := checkExpression(expr); err != nil {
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
