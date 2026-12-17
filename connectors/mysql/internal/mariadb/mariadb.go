// Package mariadb holds what the MariaDB source and sink both need to know about
// the server, apart from what MariaDB shares with MySQL.
package mariadb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Name is the MariaDB connector's name and the engine of the schemas it reports.
const Name = "mariadb"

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
	const query = `SELECT CONSTRAINT_NAME, CHECK_CLAUSE FROM information_schema.CHECK_CONSTRAINTS
WHERE CONSTRAINT_SCHEMA = ? AND TABLE_NAME = ? AND LEVEL = 'Column'`
	rows, err := q.QueryContext(ctx, query, database, table)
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
		if clause == "json_valid(`"+strings.ReplaceAll(column, "`", "``")+"`)" {
			out[column] = true
		}
	}
	return out, rows.Err()
}
