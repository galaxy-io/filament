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
