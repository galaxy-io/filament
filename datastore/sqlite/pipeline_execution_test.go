package sqlite

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"
	"google.golang.org/protobuf/proto"

	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
)

func TestPipelineExecutionMigrationAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pipelines.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	old := fstest.MapFS{}
	files, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file.Name() >= "00005_stream_runtime.sql" {
			continue
		}
		data, err := migrations.ReadFile("migrations/" + file.Name())
		if err != nil {
			t.Fatal(err)
		}
		old[file.Name()] = &fstest.MapFile{Data: data}
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, old)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO pipelines (id,tenant_id,name,description,created_at,updated_at) VALUES ('p','t','legacy','',1,1)"); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	store := New(db)
	p, err := store.LoadPipeline(ctx, "t", "p")
	if err != nil || p.ExecutionMode != ingestionv1.ExecutionMode_EXECUTION_MODE_BOUNDED || !p.GetFailOnError() {
		t.Fatalf("legacy migration: %v %v", p, err)
	}
	created, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: "new", TenantId: "t", Name: "new"})
	if err != nil || created.GetFailOnError() {
		t.Fatalf("new pipeline failure setting: %v %v", created, err)
	}
	if p.GetDisableConformance() || created.GetDisableConformance() {
		t.Fatalf("conformance must default to on: legacy %v, new %v", p, created)
	}
	created.DisableConformance = proto.Bool(true)
	if created, err = store.UpdatePipeline(ctx, created); err != nil || !created.GetDisableConformance() {
		t.Fatalf("disable conformance: %v %v", created, err)
	}
	created.DisableConformance = nil
	if created, err = store.UpdatePipeline(ctx, created); err != nil || !created.GetDisableConformance() {
		t.Fatalf("an update that omits the setting must keep it: %v %v", created, err)
	}
	p.ExecutionMode = ingestionv1.ExecutionMode_EXECUTION_MODE_CONTINUOUS
	if _, err := store.UpdatePipeline(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	p, err = reopened.LoadPipeline(ctx, "t", "p")
	if err != nil || p.ExecutionMode != ingestionv1.ExecutionMode_EXECUTION_MODE_CONTINUOUS {
		t.Fatalf("reopen: %v %v", p, err)
	}
}
