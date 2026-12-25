package postgres

// An incremental cursor is a NOT NULL timestamp or integer column. A
// configured column is recommended, else a conventionally named timestamp,
// else a table's only eligible column.

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/internal/sqlcursor"
	"github.com/galaxy-io/filament/rowmodel"
)

// CursorStart reports that PlanIncremental takes a start value.
func (s *Source) CursorStart() bool { return true }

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

// ref is the SQL a read orders and filters by: the column of alias t.
func (c pkColumn) ref() string { return "t." + pgx.Identifier{c.name}.Sanitize() }

// keyColumns rebuilds a checkpoint's key columns.
func keyColumns(names, types []string) []pkColumn {
	cols := make([]pkColumn, len(names))
	for i, name := range names {
		cols[i] = pkColumn{name: name, typ: typeAt(types, i)}
	}
	return cols
}

// normalizeStart validates a configured start value against the cursor's
// type and returns it in the server's text form, so a start of 2024-01-01 and
// the plan it produced compare equal on the next run. The cast runs under a
// fixed TimeZone and DateStyle: a plan compares the text, which would change
// with either session setting, and a timestamptz start without an offset is
// read as UTC whatever the server's default zone.
func (s *Source) normalizeStart(ctx context.Context, cursor pkColumn, start string) (string, error) {
	if word := relativeStartWord(start); word != "" {
		return "", &columnError{fmt.Errorf("cursor start %q is relative (%s); PostgreSQL resolves it again on every run, which would reset the checkpoint, so give an absolute value", start, word)}
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return "", fmt.Errorf("normalize cursor start: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, set := range []string{"SET LOCAL TimeZone = 'UTC'", "SET LOCAL DateStyle = 'ISO, MDY'"} {
		if _, err := tx.Exec(ctx, set); err != nil {
			return "", fmt.Errorf("normalize cursor start: %w", err)
		}
	}
	var out string
	q := fmt.Sprintf("SELECT ($1::%s)::text", cursor.typ)
	if err := tx.QueryRow(ctx, q, strings.TrimSpace(start)).Scan(&out); err != nil {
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
