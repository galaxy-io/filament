//go:build integration

package zerobus

import (
	"os"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/connectors/databricks/internal/connection"
)

func TestLiveCatalogConformance(t *testing.T) {
	const env = "FILAMENT_TEST_ZEROBUS_TABLE"
	table := os.Getenv(env)
	if table == "" {
		t.Skip("set " + env + " to a decimal fixture table")
	}
	ctx := t.Context()
	resolved, err := connection.Resolve(filament.NewConfig(map[string]any{"workspace_url": os.Getenv("DBZ_WORKSPACE_URL"), "catalog": os.Getenv("DBZ_CATALOG"), "client_id": os.Getenv("DBZ_CLIENT_ID"), "client_secret": os.Getenv("DBZ_CLIENT_SECRET"), "zerobus_endpoint": os.Getenv("DBZ_ZEROBUS_ENDPOINT")}))
	if err != nil {
		t.Fatal(err)
	}
	s := &Sink{resolved: resolved, catalog: resolved.Catalog, schema: os.Getenv("DBZ_SCHEMA")}
	live, err := s.DestinationColumns(ctx, table)
	if err != nil {
		t.Fatal(err)
	}
	conformtest.LiveDecimal(t, live, s.Spec().Types)
}
