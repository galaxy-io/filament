//go:build integration

package evolution_test

import (
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform/conformtest"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

func TestDestinationColumns(t *testing.T) {
	db := testcontainers.SharedPostgres(t)
	ctx, s, _, namespace := driftSink(t, db, "disabled", filament.IngestionFullAppend, false)
	var profiler filament.DestinationProfiler = s
	missing, err := profiler.DestinationColumns(ctx, "items")
	if err != nil || len(missing.Fields) != 0 {
		t.Fatalf("missing table: %+v, %v", missing, err)
	}
	if _, err := db.Pool().Exec(ctx, "CREATE TABLE "+items(namespace)+" (id bigint PRIMARY KEY, amount decimal(10,2), name varchar(12) NOT NULL, stamp timestamp(3) with time zone, code character(5))"); err != nil {
		t.Fatal(err)
	}
	live, err := profiler.DestinationColumns(ctx, "items")
	if err != nil {
		t.Fatal(err)
	}
	if len(live.PrimaryKey) != 1 || live.PrimaryKey[0] != "id" || len(live.Fields) != 5 {
		t.Fatalf("table metadata: %+v", live)
	}
	for _, f := range live.Fields {
		if f.Name == "name" && (f.Nullable || f.Length != 12) {
			t.Fatalf("text bounds: %+v", f)
		}
		if f.Name == "code" && (f.Length != 5 || f.Logical != filament.LogicalString) {
			t.Fatalf("character bounds: %+v", f)
		}
		if f.Name == "stamp" && f.Resolution != 1000 {
			t.Fatalf("timestamp resolution: %+v", f)
		}
	}
	conformtest.LiveDecimal(t, live, filament.TypeProfileOf(s, s.Spec().Types))
}
