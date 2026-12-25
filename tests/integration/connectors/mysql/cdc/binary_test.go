//go:build integration

package cdc_test

import (
	"context"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A binlog row leaves out the trailing zero bytes of a binary(N) value. A
// change must read the whole value, or it misses the row the copy landed.
func TestMySQLChangeCaptureKeepsBinaryWidth(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	exec := func(statement string) {
		t.Helper()
		if _, err := db.RootDB.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	exec("CREATE TABLE test.padded (id binary(4) PRIMARY KEY)")

	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "server_id": 62700})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	first := &testutil.CollectSink{}
	defer first.Release()
	if err := src.ExtractChanges(ctx, first, filament.ChangeExtractOpts{Resources: []string{"padded"}}); err != nil {
		t.Fatal(err)
	}
	cp := testutil.StreamCheckpoint(t, first.Records, "padded")

	exec("INSERT INTO test.padded VALUES (x'41000000'), (x'00000000')")
	next := &testutil.CollectSink{}
	defer next.Release()
	if err := src.ExtractChanges(ctx, next, filament.ChangeExtractOpts{Resources: []string{"padded"}, Checkpoints: map[string]filament.Checkpoint{"padded": cp}}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, batch := range next.BatchesFor("padded") {
		values := batch.Rows().Column(0).(*array.Binary)
		for i := range values.Len() {
			got = append(got, hex.EncodeToString(values.Value(i)))
		}
	}
	if want := []string{"41000000", "00000000"}; !slices.Equal(got, want) {
		t.Fatalf("ids = %q, want %q", got, want)
	}
}
