// Package sqlcursor holds what the SQL sources share about incremental
// cursors: validating a cursor expression for a dialect, the checkpoint
// encoding of an expression cursor, reusing a previous plan, and the
// conventional cursor column names.
//
// An expression must read only its table's own columns and give an
// unchanged row the same value on every read. Validation scans the
// expression once into tokens and then checks them against the dialect. A
// call is allowed only by a bare name the dialect lists, so a subquery, a
// function that reads other tables or the clock, and a user-defined function
// are all refused without listing them. The server then parses what remains
// when the source describes it, so the result is an expression or an error.
package sqlcursor

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
)

// ExprPrefix marks a checkpoint key column that is an expression. A changed
// expression reads as a changed cursor and resets the watermark, and a
// resumed read rebuilds its SQL from the checkpoint alone.
const ExprPrefix = "expr:"

// MetaStart is the checkpoint meta key of a configured start value, in
// checkpoint text. A plan whose cursor has not advanced reads after it.
const MetaStart = "cursor_start"

// MaxExpressionLen bounds a cursor expression.
const MaxExpressionLen = 1000

// KeyName is the checkpoint key column name of an expression cursor.
func KeyName(expr string) string { return ExprPrefix + expr }

// SplitKey returns the expression a checkpoint key column name records, or
// false for a column.
func SplitKey(name string) (string, bool) { return strings.CutPrefix(name, ExprPrefix) }

// CheckKeyNames rejects a cursor or key column whose name starts with
// ExprPrefix, which a checkpoint would read back as an expression.
func CheckKeyNames(names ...string) error {
	for _, name := range names {
		if strings.HasPrefix(name, ExprPrefix) {
			return fmt.Errorf("column %q cannot be a cursor or key column: checkpoints reserve the %q prefix for cursor expressions", name, ExprPrefix)
		}
	}
	return nil
}

// Settings validates one resource's cursor configuration and returns its
// cursor column and trimmed expression, at most one of them set.
func Settings(resource string, config filament.ResourceCursorConfig) (field, expr string, err error) {
	expr = strings.TrimSpace(config.Expression)
	switch {
	case config.Field != "" && expr != "":
		return "", "", fmt.Errorf("incremental %q takes a cursor field or an expression, not both", resource)
	case config.LookbackSeconds < 0:
		return "", "", fmt.Errorf("incremental %q lookback must be non-negative", resource)
	}
	return config.Field, expr, nil
}

// ReusePlan keeps the previous plan when it follows the same cursor and
// start value: a watermark, or a backfill still in progress. A changed start
// value resets the watermark, as a changed cursor does.
func ReusePlan(resource string, prev filament.Checkpoint, cols, types []string, start string) (filament.Checkpoint, bool) {
	old, ok := checkpoint.ParseKeyset(prev)
	if !ok {
		return nil, false
	}
	if old.Mode == checkpoint.ModeIncremental && slices.Equal(old.Cols, cols) &&
		slices.Equal(old.Types, types) && len(old.Shards) == 1 && old.Meta[MetaStart] == start {
		return old.ToCheckpoint(resource), true
	}
	if old.Mode == checkpoint.ModeIncrementalBackfill && start == "" {
		if promoted, valid := checkpoint.PromoteIncrementalBackfill(prev); valid {
			target, _ := checkpoint.ParseKeyset(promoted)
			if slices.Equal(target.Cols, cols) && slices.Equal(target.Types, types) && len(old.Shards) > 0 {
				return old.ToCheckpoint(resource), true
			}
		}
	}
	return nil, false
}

// conventionalNames are names for a timestamp that advances on every change,
// most preferred first.
var conventionalNames = []string{
	"updated_at", "modified_at", "last_modified_at", "last_updated_at", "updated", "modified",
	"modifieddate", "lastmodified", "updatedon", "modifiedon",
}

// AfterConventional is a rank just below every conventional name's, for a
// source that recommends another kind of column after them.
var AfterConventional = len(conventionalNames) + 2

// ConventionalRank ranks a conventional cursor name from 2, after the
// configured cursor, and returns 0 for any other name.
func ConventionalRank(name string) int {
	for i, candidate := range conventionalNames {
		if strings.EqualFold(name, candidate) {
			return i + 2
		}
	}
	return 0
}

// Dialect describes how a database spells an expression and what a cursor
// expression in it may use.
type Dialect struct {
	// Strings opens a string literal with each of its bytes, and Names maps
	// the byte that opens a delimited name to the one that closes it.
	Strings string
	Names   map[byte]byte
	// Backslash escapes the next byte inside a string or a name other than
	// a backtick one, as MySQL does.
	Backslash bool
	// WordStart lists bytes besides letters and '_' that start a bare word,
	// such as SQL Server's '@'.
	WordStart string
	// Forbidden lists bytes refused anywhere, and Unquoted bytes refused
	// outside quotes, each with the reason.
	Forbidden map[byte]string
	Unquoted  map[byte]string
	// UnicodePrefix refuses PostgreSQL's U& prefix, whose UESCAPE clause
	// can separate a delimited function name from its parenthesis.
	UnicodePrefix bool
	// Calls lists the lowercased bare words allowed before '(': keywords,
	// type names in a cast, and functions of their arguments alone.
	Calls []string
	// NoArgs lists calls refused without arguments, such as MySQL's
	// UNIX_TIMESTAMP(), which reads the clock.
	NoArgs []string
	// Words lists lowercased bare words refused anywhere, each with the
	// reason: a subquery, or a keyword that reads the clock.
	Words map[string]string
	// Literal checks a string literal's text, nil for none.
	Literal func(string) error
}

// Check returns why expr is not a cursor expression in d, or nil.
func (d Dialect) Check(expr string) error {
	switch {
	case expr == "":
		return errors.New("cursor expression is empty")
	case len(expr) > MaxExpressionLen:
		return fmt.Errorf("cursor expression is longer than %d characters", MaxExpressionLen)
	}
	// Databases separate tokens with bytes the scan does not, such as form
	// feed, which would hide a call. An expression needs none of them.
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if c < 0x20 && c != '\t' && c != '\n' && c != '\r' || c == 0x7f {
			return errors.New("cursor expression must not contain control characters")
		}
		if reason, ok := d.Forbidden[c]; ok {
			return fmt.Errorf("cursor expression must not contain %q: %s", c, reason)
		}
	}
	tokens, err := d.scan(expr)
	if err != nil {
		return err
	}
	for _, t := range tokens {
		if err := d.checkToken(t); err != nil {
			return err
		}
	}
	return nil
}

func (d Dialect) checkToken(t token) error {
	if t.kind != wordToken && t.call {
		// A built-in is called by its plain name. Before '(' a delimited
		// name is a user-defined function, and so is a string where a
		// setting such as ANSI_QUOTES reads it as a name.
		return fmt.Errorf("cursor expression must not call the delimited name %q; use built-in functions by their plain names", t.text)
	}
	switch t.kind {
	case stringToken:
		if d.Literal != nil {
			return d.Literal(t.text)
		}
	case wordToken:
		if reason, ok := d.Words[t.text]; ok {
			return fmt.Errorf("cursor expression must not use %s: %s", strings.ToUpper(t.text), reason)
		}
		if t.call && t.noArgs && slices.Contains(d.NoArgs, t.text) {
			return fmt.Errorf("cursor expression must not call %s() without arguments: it reads the clock", strings.ToUpper(t.text))
		}
		if t.call && (t.qualified || !slices.Contains(d.Calls, t.text)) {
			return fmt.Errorf("cursor expression must not call %s; use the table's own columns with built-in conditional, conversion, date, time and arithmetic functions", t.text)
		}
	}
	return nil
}

type tokenKind int

const (
	wordToken   tokenKind = iota // a bare word, lowercased
	nameToken                    // a delimited name, as written
	stringToken                  // a string literal's text
)

// token is one word, delimited name or string of an expression. call
// reports a '(' after it, noArgs a ')' right after that, and qualified a '.'
// before it.
type token struct {
	kind                    tokenKind
	text                    string
	call, noArgs, qualified bool
}

// scan splits expr into tokens and rejects what is not a single expression:
// a statement separator or comment outside quotes, an unterminated quote,
// or a parenthesis that closes the wrapping one or stays open.
func (d Dialect) scan(expr string) ([]token, error) {
	var tokens []token
	depth := 0
	afterDot := false
	for i := 0; i < len(expr); {
		c := expr[i]
		var t token
		switch {
		case isSpace(c):
			i++
			continue
		case strings.IndexByte(d.Strings, c) >= 0:
			end, text, ok := d.quoted(expr, i, c)
			if !ok {
				return nil, errors.New("cursor expression has an unterminated quote or identifier")
			}
			t, i = token{kind: stringToken, text: text}, end
		case d.Names[c] != 0:
			end, text, ok := d.quoted(expr, i, d.Names[c])
			if !ok {
				return nil, errors.New("cursor expression has an unterminated quote or identifier")
			}
			t, i = token{kind: nameToken, text: text}, end
		case d.isWordStart(c) && (i == 0 || !d.isWordPart(expr[i-1])):
			j := i
			for j < len(expr) && d.isWordPart(expr[j]) {
				j++
			}
			t = token{kind: wordToken, text: strings.ToLower(expr[i:j])}
			if d.UnicodePrefix && t.text == "u" && j < len(expr) && expr[j] == '&' {
				return nil, errors.New("cursor expression must not contain Unicode escapes (U&)")
			}
			i = j
		default:
			if err := d.punct(expr, i, &depth); err != nil {
				return nil, err
			}
			afterDot = c == '.'
			i++
			continue
		}
		t.qualified, afterDot = afterDot, false
		if k := skipSpace(expr, i); k < len(expr) && expr[k] == '(' {
			t.call = true
			if k = skipSpace(expr, k+1); k < len(expr) && expr[k] == ')' {
				t.noArgs = true
			}
		}
		tokens = append(tokens, t)
	}
	if depth != 0 {
		return nil, errors.New("cursor expression has an unclosed parenthesis")
	}
	return tokens, nil
}

// punct checks the byte at i outside quotes and tracks parenthesis depth.
func (d Dialect) punct(expr string, i int, depth *int) error {
	c := expr[i]
	if reason, ok := d.Unquoted[c]; ok {
		return fmt.Errorf("cursor expression must not contain %q: %s", c, reason)
	}
	switch c {
	case '(':
		*depth++
	case ')':
		*depth--
		if *depth < 0 {
			return errors.New("cursor expression closes a parenthesis it did not open")
		}
	case ';':
		return errors.New("cursor expression must not contain ';'")
	case '-', '/':
		if i+1 < len(expr) && (expr[i:i+2] == "--" || expr[i:i+2] == "/*") {
			return errors.New("cursor expression must not contain a comment")
		}
	}
	return nil
}

// quoted reads the quoted run that opens at i and closes with end, where a
// doubled end escapes itself, and returns the index past it and its text.
func (d Dialect) quoted(expr string, i int, end byte) (int, string, bool) {
	var b strings.Builder
	for j := i + 1; j < len(expr); j++ {
		c := expr[j]
		switch {
		case c == '\\' && d.Backslash && end != '`' && j+1 < len(expr):
			j++
			b.WriteByte(expr[j])
		case c == end && j+1 < len(expr) && expr[j+1] == end:
			j++
			b.WriteByte(end)
		case c == end:
			return j + 1, b.String(), true
		default:
			b.WriteByte(c)
		}
	}
	return len(expr), "", false
}

func (d Dialect) isWordStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80 || strings.IndexByte(d.WordStart, c) >= 0
}

func (d Dialect) isWordPart(c byte) bool {
	return d.isWordStart(c) || c >= '0' && c <= '9' || c == '$'
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func skipSpace(expr string, i int) int {
	for i < len(expr) && isSpace(expr[i]) {
		i++
	}
	return i
}
