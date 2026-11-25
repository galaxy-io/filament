package sqlserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/galaxy-io/filament"
)

// cursorNamePriority lists conventional names for a datetime that advances on
// every change, most preferred first. A datetime with one of them is
// recommended as the cursor.
var cursorNamePriority = []string{
	"updated_at", "modified_at", "last_modified_at", "last_updated_at", "updated", "modified",
	"modifieddate", "lastmodified", "updatedon", "modifiedon",
}

// CursorColumns reports every column of a table. NOT NULL datetime, integer
// and rowversion columns are eligible. The configured cursor is recommended,
// else a conventionally named datetime, else a rowversion column, else the
// table's only eligible column.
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
	// Rank 1 is the configured cursor, conventional names follow from 2, and
	// a rowversion ranks after all of them.
	rowversionRank := len(cursorNamePriority) + 2

	out := make([]filament.CursorColumn, len(t.cols))
	for i, c := range t.cols {
		decl := c.decl()
		eligible := cursorEligible(c)
		timed := isTimeCursor(decl)
		rank := 0
		switch {
		case timed:
			rank = conventionalRank(c.name)
		case isRowversion(decl):
			rank = rowversionRank
		}
		if c.name == explicit {
			rank = 1
		}
		warning := ""
		switch {
		case isCursorType(decl) && c.nullable:
			warning = "Durable cursor columns must be NOT NULL"
		case eligible && isIntType(decl):
			warning = "Picks up new rows only. Use only if every insert and update gets a larger value"
		case eligible && timed && conventionalRank(c.name) == 0:
			warning = "Use only if this timestamp advances on every insert and update"
		}
		out[i] = filament.CursorColumn{
			SchemaField:      t.schema.Fields[i],
			PrimaryKey:       pk[c.name],
			Eligible:         eligible,
			Rank:             rank,
			Configurable:     true,
			SupportsLookback: eligible && timed,
			Warning:          warning,
		}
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
