//go:build integration

package redshift

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/galaxy-io/filament/conform/conformtest"
)

func TestLiveCatalogConformance(t *testing.T) {
	const env = "FILAMENT_TEST_REDSHIFT_TABLE"
	table := os.Getenv(env)
	if table == "" {
		t.Skip("set " + env + " to a decimal fixture table")
	}
	ctx := t.Context()
	dsn := os.Getenv("FILAMENT_TEST_REDSHIFT_DSN")
	if dsn == "" {
		t.Fatal("missing FILAMENT_TEST_REDSHIFT_DSN")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("cannot open Redshift test connection")
	}
	defer pool.Close()
	s := &Sink{pool: pool, schema: os.Getenv("FILAMENT_TEST_REDSHIFT_SCHEMA")}
	if s.schema == "" {
		if err := pool.QueryRow(ctx, "SELECT current_schema()").Scan(&s.schema); err != nil {
			t.Fatal(err)
		}
	}
	live, err := s.DestinationColumns(ctx, table)
	if err != nil {
		t.Fatal(err)
	}
	conformtest.LiveDecimal(t, live, s.Spec().Types)
}
