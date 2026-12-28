//go:build integration || e2e

package testcontainers

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// MariaDBVersion names a MariaDB release the suites run against.
type MariaDBVersion struct {
	Name     string
	imageKey string
}

// MariaDBVersions are the oldest and newest long-term releases the mariadb
// connector is tested against.
var MariaDBVersions = []MariaDBVersion{
	{Name: "10.11", imageKey: "MARIADB_10_IMAGE"},
	{Name: "12.3", imageKey: "MARIADB_12_IMAGE"},
}

// MariaDB is an ephemeral MariaDB server configured for both table reads/writes
// and row-based replication.
type MariaDB struct {
	Host     string
	Port     string
	Database string
	Username string
	Password string
	DSN      string
	RootDSN  string
	DB       *sql.DB
	RootDB   *sql.DB
}

type sharedMariaDB struct {
	once sync.Once
	mu   sync.Mutex
	db   *MariaDB
}

var (
	_ Shared = (*MariaDB)(nil)

	mariadbSharedMu sync.Mutex
	mariadbShared   = map[string]*sharedMariaDB{}
)

// SharedMariaDB returns the suite-wide MariaDB of one version with row binlogs
// and table names that ignore case.
func SharedMariaDB(t testing.TB, version MariaDBVersion) *MariaDB {
	t.Helper()
	mariadbSharedMu.Lock()
	shared := mariadbShared[version.Name]
	if shared == nil {
		shared = &sharedMariaDB{}
		mariadbShared[version.Name] = shared
	}
	mariadbSharedMu.Unlock()

	shared.mu.Lock()
	t.Cleanup(shared.mu.Unlock)
	fresh := false
	shared.once.Do(func() {
		shared.db = startMariaDB(t, version)
		fresh = true
	})
	if shared.db == nil {
		t.Fatal("shared mariadb failed to start in an earlier test")
	}
	if !fresh {
		shared.db.Wipe(t)
	}
	return shared.db
}

func startMariaDB(t testing.TB, version MariaDBVersion) *MariaDB {
	t.Helper()
	ctx := context.Background()
	ctr, err := tc.GenericContainer(ctx, tc.GenericContainerRequest{
		ProviderType: providerType(t),
		ContainerRequest: tc.ContainerRequest{
			Image: Image(t, version.imageKey),
			Env: map[string]string{
				"MARIADB_DATABASE":      mysqlDatabase,
				"MARIADB_USER":          mysqlUsername,
				"MARIADB_PASSWORD":      mysqlPassword,
				"MARIADB_ROOT_PASSWORD": mysqlRootPass,
			},
			Cmd: []string{
				"--server-id=1",
				"--log-bin=mysql-bin",
				"--binlog-format=ROW",
				"--binlog-row-image=FULL",
				"--binlog-row-metadata=FULL",
				"--local-infile=ON",
				"--lower-case-table-names=1",
			},
			ExposedPorts: []string{"3306/tcp"},
			// The entrypoint's setup server listens on the socket only, so the
			// port opens once the final server is up.
			WaitingFor: wait.ForListeningPort("3306/tcp").
				WithStartupTimeout(3 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start mariadb container: %v", err)
	}

	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatalf("mariadb host: %v", err)
	}
	port, err := ctr.MappedPort(ctx, "3306/tcp")
	if err != nil {
		t.Fatalf("mariadb port: %v", err)
	}
	params := "parseTime=true&loc=UTC&multiStatements=true&allowNativePasswords=true"
	db := &MariaDB{
		Host:     host,
		Port:     port.Port(),
		Database: mysqlDatabase,
		Username: mysqlUsername,
		Password: mysqlPassword,
		DSN:      fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?%s", mysqlUsername, mysqlPassword, host, port.Port(), mysqlDatabase, params),
		RootDSN:  fmt.Sprintf("root:%s@tcp(%s:%s)/?%s", mysqlRootPass, host, port.Port(), params),
	}
	if err := db.open(ctx, 2*time.Minute); err != nil {
		t.Fatalf("mariadb: %v", err)
	}
	return db
}

func (m *MariaDB) open(ctx context.Context, patience time.Duration) error {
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

func (m *MariaDB) close() {
	_ = m.DB.Close()
	_ = m.RootDB.Close()
}

// Wipe returns the server to a fresh start: it ends every other connection,
// drops every user database and recreates the test one, and empties the binlog
// and GTID history.
func (m *MariaDB) Wipe(t testing.TB) {
	t.Helper()
	if err := m.wipe(context.Background()); err != nil {
		t.Fatalf("wipe mariadb: %v", err)
	}
}

func (m *MariaDB) wipe(ctx context.Context) error {
	conn, err := m.RootDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ids, err := column[int64](ctx, conn, "SELECT id FROM information_schema.processlist WHERE id <> CONNECTION_ID() AND command <> 'Daemon' AND user <> 'system user'")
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
	for _, statement := range []string{
		"CREATE DATABASE `" + mysqlDatabase + "`",
		"RESET MASTER",
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("%s: %w", statement, err)
		}
	}
	_ = conn.Close()
	m.close()
	return m.open(ctx, 0)
}
