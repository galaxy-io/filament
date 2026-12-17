package connection

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/go-sql-driver/mysql"
)

// Open constructs a database handle from a resolved MySQL driver config. The
// driver establishes the network connection lazily on the first operation.
func Open(_ context.Context, resolved Resolved) (*sql.DB, error) {
	config := resolved.DriverConfig
	// A DSN cannot carry the tunnel's dial function. Without one, the config
	// goes through its DSN, which normalizes it.
	if config.DialFunc == nil {
		parsed, err := mysql.ParseDSN(config.FormatDSN())
		if err != nil {
			return nil, err
		}
		config = parsed
	}
	connector, err := mysql.NewConnector(config)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(signInRetrier{connector}), nil
}

// signInAttempts bounds how often one connection signs in again.
const signInAttempts = 4

// signInRetrier signs in again after a malformed packet. go-sql-driver/mysql
// before 1.11 drops a trailing zero byte from the server's login challenge, and
// then refuses the short ed25519 challenge as malformed. About one in 256 ends
// that way, and a new connection gets a new one.
type signInRetrier struct{ driver.Connector }

func (r signInRetrier) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := r.Connector.Connect(ctx)
	for attempt := 1; attempt < signInAttempts && errors.Is(err, mysql.ErrMalformPkt); attempt++ {
		conn, err = r.Connector.Connect(ctx)
	}
	return conn, err
}

// Check is a test a server must pass beyond answering a ping.
type Check func(context.Context, *sql.DB) error

// Test opens, pings, checks, and closes a short-lived database handle.
func Test(ctx context.Context, resolved Resolved, checks ...Check) error {
	defer func() { _ = resolved.Tunnel.Close() }()
	db, err := Open(ctx, resolved)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping: %w", err)
	}
	for _, check := range checks {
		if err := check(ctx, db); err != nil {
			return err
		}
	}
	return nil
}
