//go:build integration

package evolution_test

import (
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform/conformtest"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

func TestDestinationColumns(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, s, _, table := driftSink(t, db, "disabled", filament.IngestionFullAppend)
	missing, err := s.DestinationColumns(ctx, "items")
	if err != nil || len(missing.Fields) != 0 {
		t.Fatalf("missing table: %+v, %v", missing, err)
	}
	if _, err := db.RootDB.ExecContext(ctx, "CREATE TABLE "+table+" (id bigint PRIMARY KEY, amount decimal(10,2), name varchar(12) NOT NULL, stamp datetime(3))"); err != nil {
		t.Fatal(err)
	}
	live, err := s.DestinationColumns(ctx, "items")
	if err != nil {
		t.Fatal(err)
	}
	if len(live.PrimaryKey) != 1 || live.PrimaryKey[0] != "id" || len(live.Fields) != 4 {
		t.Fatalf("table metadata: %+v", live)
	}
	for _, f := range live.Fields {
		if f.Name == "name" && (f.Nullable || f.Length != 12) {
			t.Fatalf("text bounds: %+v", f)
		}
		if f.Name == "stamp" && f.Resolution != 1000 {
			t.Fatalf("timestamp resolution: %+v", f)
		}
	}
	conformtest.LiveDecimal(t, live, filament.TypeProfileOf(s, s.Spec().Types))
}
