package mysql

// An incremental cursor is a NOT NULL datetime, timestamp or integer column.
// A configured column is recommended, else a conventionally named timestamp,
// else a table's only eligible column.

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/internal/sqlcursor"
	"github.com/galaxy-io/filament/rowmodel"
)

// CursorStart reports that PlanIncremental takes a start value.
func (s *Source) CursorStart() bool { return true }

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

// ref is the SQL a read orders and filters by: the column of alias t.
func (p pkColumn) ref() string { return "t." + quoteIdent(p.name) }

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
// the plan it produced compare equal on the next run.
func (s *Source) normalizeStart(ctx context.Context, cursor pkColumn, start string) (string, error) {
	start = strings.TrimSpace(start)
	if isIntType(cursor.typ) {
		if isUnsignedType(cursor.typ) {
			if _, err := strconv.ParseUint(start, 10, 64); err != nil {
				return "", &tableError{fmt.Errorf("cursor start %q is not a %s", start, cursor.typ)}
			}
		} else if _, err := strconv.ParseInt(start, 10, 64); err != nil {
			return "", &tableError{fmt.Errorf("cursor start %q is not a %s", start, cursor.typ)}
		}
		return start, nil
	}
	var out sql.NullString
	q := "SELECT CAST(" + castExpr(cursor.typ) + " AS CHAR)"
	if err := s.db.QueryRowContext(ctx, q, start).Scan(&out); err != nil {
		return "", fmt.Errorf("cursor start %q is not a %s: %w", start, cursor.typ, err)
	}
	if !out.Valid {
		return "", &tableError{fmt.Errorf("cursor start %q is not a %s", start, cursor.typ)}
	}
	return out.String, nil
}
