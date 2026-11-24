package sqlserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/galaxy-io/filament"
)

// CursorColumns reports every column of a table. NOT NULL datetime, integer
// and rowversion columns are eligible. Only the configured cursor, or the
// single eligible column of a table that has one, is recommended.
func (s *Source) CursorColumns(ctx context.Context, name string) ([]filament.CursorColumn, error) {
	t, err := s.tableMeta(ctx, name)
	if err != nil {
		return nil, err
	}
	explicit := ""
	if s.cursorColumns != nil {
		explicit = s.cursorColumns[name]
	}
	return cursorColumns(t, explicit), nil
}

// column finds a configured column by name. An exact match wins, since a
// case-sensitive catalog can hold names that differ only in case; otherwise a
// name matching one column regardless of case finds it.
func (t *table) column(name string) (column, error) {
	var folded []column
	for _, c := range t.cols {
		if c.name == name {
			return c, nil
		}
		if strings.EqualFold(c.name, name) {
			folded = append(folded, c)
		}
	}
	switch len(folded) {
	case 0:
		return column{}, fmt.Errorf("column %q does not exist", name)
	case 1:
		return folded[0], nil
	default:
		return column{}, fmt.Errorf("column %q matches %d columns that differ only in case; use its exact name", name, len(folded))
	}
}

func cursorColumns(t *table, explicit string) []filament.CursorColumn {
	pk := make(map[string]bool, len(t.pks))
	for _, c := range t.pks {
		pk[c.name] = true
	}
	if c, err := t.column(explicit); err == nil {
		explicit = c.name
	} else {
		explicit = ""
	}

	out := make([]filament.CursorColumn, len(t.cols))
	eligibleCount, recommended := 0, -1
	for i, c := range t.cols {
		decl := c.decl()
		eligible := cursorEligible(c)
		warning := ""
		switch {
		case isCursorType(decl) && c.nullable:
			warning = "Durable cursor columns must be NOT NULL"
		case eligible && isIntType(decl):
			warning = "Picks up new rows only. Use only if every insert and update gets a larger value"
		case eligible && isTimeCursor(decl):
			warning = "Use only if this timestamp advances on every insert and update"
		}
		if eligible {
			eligibleCount++
			if c.name == explicit {
				recommended = i
			}
		}
		out[i] = filament.CursorColumn{
			SchemaField:      t.schema.Fields[i],
			PrimaryKey:       pk[c.name],
			Eligible:         eligible,
			Configurable:     true,
			SupportsLookback: eligible && isTimeCursor(decl),
			Warning:          warning,
		}
	}
	if recommended < 0 && explicit == "" && eligibleCount == 1 {
		for i := range out {
			if out[i].Eligible {
				recommended = i
			}
		}
	}
	if recommended >= 0 {
		out[recommended].Recommended, out[recommended].Rank = true, 1
	}
	return out
}

func cursorEligible(c column) bool { return isCursorType(c.decl()) && !c.nullable }

// isCursorType reports a type a watermark can follow: a datetime, an integer
// or a rowversion.
func isCursorType(decl string) bool {
	return isRowversion(decl) || isTimeCursor(decl) || isIntType(decl)
}

// isTimeCursor reports a datetime type, the only kind a lookback rewinds.
func isTimeCursor(decl string) bool {
	return decl == "datetime" || decl == "smalldatetime" ||
		strings.HasPrefix(decl, "datetime2") || strings.HasPrefix(decl, "datetimeoffset")
}
