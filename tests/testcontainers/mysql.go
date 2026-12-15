//go:build integration || e2e

package testcontainers

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	mysqlDatabase = "test"
	mysqlUsername = "test"
	mysqlPassword = "test"
	mysqlRootPass = "root"
)

// MySQL is an ephemeral MySQL server configured for both table reads/writes
// and row-based GTID replication.
type MySQL struct {
	Container tc.Container
	Host      string
	Port      string
	Database  string
	Username  string
	Password  string
	DSN       string
	RootDSN   string
	DB        *sql.DB
	RootDB    *sql.DB
}

func startMySQL(t testing.TB) *MySQL {
	t.Helper()
	ctx := context.Background()
	ctr, err := tc.GenericContainer(ctx, tc.GenericContainerRequest{
		ProviderType: providerType(t),
		ContainerRequest: tc.ContainerRequest{
			Image: Image(t, "MYSQL_IMAGE"),
			Env: map[string]string{
				"MYSQL_DATABASE":      mysqlDatabase,
				"MYSQL_USER":          mysqlUsername,
				"MYSQL_PASSWORD":      mysqlPassword,
				"MYSQL_ROOT_PASSWORD": mysqlRootPass,
			},
			Cmd: []string{
				"--server-id=1",
				"--log-bin=mysql-bin",
				"--binlog-format=ROW",
				"--binlog-row-image=FULL",
				"--binlog-row-metadata=FULL",
				"--gtid-mode=ON",
				"--enforce-gtid-consistency=ON",
				"--local-infile=ON",
				"--lower-case-table-names=1",
			},
			ExposedPorts: []string{"3306/tcp"},
			WaitingFor: wait.ForListeningPort("3306/tcp").
				WithStartupTimeout(3 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start mysql container: %v", err)
	}

	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatalf("mysql host: %v", err)
	}
	port, err := ctr.MappedPort(ctx, "3306/tcp")
	if err != nil {
		t.Fatalf("mysql port: %v", err)
	}
	params := "parseTime=true&loc=UTC&multiStatements=true&allowNativePasswords=true"
	db := &MySQL{
		Container: ctr,
		Host:      host,
		Port:      port.Port(),
		Database:  mysqlDatabase,
		Username:  mysqlUsername,
		Password:  mysqlPassword,
		DSN:       fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?%s", mysqlUsername, mysqlPassword, host, port.Port(), mysqlDatabase, params),
		RootDSN:   fmt.Sprintf("root:%s@tcp(%s:%s)/?%s", mysqlRootPass, host, port.Port(), params),
	}
	if err := db.open(ctx, 2*time.Minute); err != nil {
		t.Fatalf("mysql: %v", err)
	}
	return db
}

func (m *MySQL) open(ctx context.Context, patience time.Duration) error {
	rootDB, err := sql.Open("mysql", m.RootDSN)
	if err != nil {
		return fmt.Errorf("open root connection: %w", err)
	}
	deadline := time.Now().Add(patience)
	for {
		err = rootDB.PingContext(ctx)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = rootDB.Close()
			return fmt.Errorf("readiness: %w", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	if _, err := rootDB.ExecContext(ctx, "GRANT ALL PRIVILEGES ON *.* TO 'test'@'%'"); err != nil {
		_ = rootDB.Close()
		return fmt.Errorf("grant test privileges: %w", err)
	}
	db, err := sql.Open("mysql", m.DSN)
	if err != nil {
		_ = rootDB.Close()
		return fmt.Errorf("open connection: %w", err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		_ = rootDB.Close()
		return fmt.Errorf("ping: %w", err)
	}
	m.RootDB, m.DB = rootDB, db
	return nil
}

func (m *MySQL) close() {
	_ = m.DB.Close()
	_ = m.RootDB.Close()
}

// Wipe returns the server to a fresh start: it ends every other connection,
// drops every user database and recreates the test one, removes the
// semi-synchronous plugin, restores the binlog options tests change, and
// empties the binlog and GTID history.
func (m *MySQL) Wipe(t testing.TB) {
	t.Helper()
	if err := m.wipe(context.Background()); err != nil {
		t.Fatalf("wipe mysql: %v", err)
	}
}

func (m *MySQL) wipe(ctx context.Context) error {
	conn, err := m.RootDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ids, err := column[int64](ctx, conn, "SELECT id FROM information_schema.processlist WHERE id <> CONNECTION_ID() AND command <> 'Daemon'")
	if err != nil {
		return err
	}
	for _, id := range ids {
		_, _ = conn.ExecContext(ctx, fmt.Sprintf("KILL %d", id))
	}
	databases, err := column[string](ctx, conn, "SELECT schema_name FROM information_schema.schemata WHERE schema_name NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')")
	if err != nil {
		return err
	}
	for _, database := range databases {
		if _, err := conn.ExecContext(ctx, "DROP DATABASE `"+database+"`"); err != nil {
			return err
		}
	}
	plugins, err := column[string](ctx, conn, "SELECT plugin_name FROM information_schema.plugins WHERE plugin_name = 'rpl_semi_sync_source'")
	if err != nil {
		return err
	}
	for _, plugin := range plugins {
		if _, err := conn.ExecContext(ctx, "UNINSTALL PLUGIN "+plugin); err != nil {
			return err
		}
	}
	for _, statement := range []string{
		"CREATE DATABASE `" + mysqlDatabase + "`",
		"SET GLOBAL binlog_row_metadata = FULL",
		"SET GLOBAL binlog_row_value_options = ''",
		"RESET BINARY LOGS AND GTIDS",
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("%s: %w", statement, err)
		}
	}
	_ = conn.Close()
	m.close()
	return m.open(ctx, 0)
}

func column[T any](ctx context.Context, conn *sql.Conn, query string) ([]T, error) {
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		var v T
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
