//go:build integration

package snowflake

import (
	"os"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/connectors/snowflake/internal/connection"
)

func TestLiveCatalogConformance(t *testing.T) {
	const env = "FILAMENT_TEST_SNOWFLAKE_TABLE"
	table := os.Getenv(env)
	if table == "" {
		t.Skip("set " + env + " to a decimal fixture table")
	}
	ctx := t.Context()
	resolved, err := connection.Resolve(filament.NewConfig(map[string]any{"connection_method": "url", "dsn": os.Getenv("FILAMENT_TEST_SNOWFLAKE_DSN")}))
	if err != nil {
		t.Fatal(err)
	}
	db := connection.Open(ctx, resolved)
	defer func() { _ = db.Close() }()
	s := &Sink{db: db, database: resolved.DriverConfig.Database, schema: resolved.DriverConfig.Schema}
	live, err := s.DestinationColumns(ctx, table)
	if err != nil {
		t.Fatal(err)
	}
	conformtest.LiveDecimal(t, live, s.Spec().Types)
}
