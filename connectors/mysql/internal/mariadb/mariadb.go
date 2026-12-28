// Package mariadb holds what the MariaDB source and sink both need to know about
// the server, apart from what MariaDB shares with MySQL.
package mariadb

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
)

// Name is the MariaDB connector's name and the engine of the schemas it reports.
const Name = "mariadb"

// MaxDecimalScale is the most fraction digits a DECIMAL declares. MySQL's is 30.
const MaxDecimalScale = 38

// ConstraintFailed is ER_CONSTRAINT_FAILED, the error of a violated CHECK.
const ConstraintFailed = 4025

// Require fails unless db is a MariaDB server.
func Require(ctx context.Context, db *sql.DB) error {
	var version string
	if err := db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
		return fmt.Errorf("read server version: %w", err)
	}
	if !strings.Contains(version, "MariaDB") {
		return fmt.Errorf("server version %q is not MariaDB; use the mysql connector for MySQL", version)
	}
	return nil
}

// Querier is satisfied by *sql.DB, *sql.Conn and *sql.Tx.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// JSONColumns returns the columns of a table that were declared JSON. MariaDB
// stores JSON as longtext with a column check of json_valid on itself, which is
// the only trace of the declaration it keeps.
func JSONColumns(ctx context.Context, q Querier, database, table string) (map[string]bool, error) {
	// A column check is named for its column.
	const query = `SELECT c.CONSTRAINT_NAME, c.CHECK_CLAUSE FROM information_schema.CHECK_CONSTRAINTS c
JOIN information_schema.COLUMNS k ON k.TABLE_SCHEMA = ? AND k.TABLE_NAME = ? AND k.COLUMN_NAME = c.CONSTRAINT_NAME
WHERE c.CONSTRAINT_SCHEMA = ? AND c.TABLE_NAME = ? AND c.LEVEL = 'Column' AND k.DATA_TYPE = 'longtext'`
	rows, err := q.QueryContext(ctx, query, database, table, database, table)
	if err != nil {
		return nil, fmt.Errorf("check constraints of %q: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var column, clause string
		if err := rows.Scan(&column, &clause); err != nil {
			return nil, fmt.Errorf("check constraints of %q: %w", table, err)
		}
		if isJSONCheck(clause, column) {
			out[column] = true
		}
	}
	return out, rows.Err()
}

var (
	bareIdentifier = regexp.MustCompile(`^[0-9a-zA-Z_$\x{0080}-\x{ffff}]+$`)
	constant       = regexp.MustCompile(`(?i)^(\d+(e\d+)?|0x[0-9a-f]+|0b[01]+|null|true|false)$`)
)

// isJSONCheck reports whether clause is json_valid of column alone. The server
// quotes the name as the reading session's sql_mode says, and not at all under
// sql_quote_show_create=OFF unless it has to. A bare name that reads as a
// constant is one: json_valid(1) checks no column.
func isJSONCheck(clause, column string) bool {
	quotes := []string{"`", `"`, ""}
	if !bareIdentifier.MatchString(column) || constant.MatchString(column) {
		quotes = quotes[:2]
	}
	for _, quote := range quotes {
		name := column
		if quote != "" {
			name = quote + strings.ReplaceAll(column, quote, quote+quote) + quote
		}
		if clause == "json_valid("+name+")" {
			return true
		}
	}
	return false
}
