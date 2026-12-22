package sqlite

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"

	"github.com/galaxy-io/filament"
)

// The dedup mark also covers facts folded after the outcome, so the migration
// must not present it as the sequence of a legacy run's outcome.
func TestRunOutcomeMigrationLeavesLegacySequencesUnset(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "runs.db"))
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
		if file.Name() >= "00014_run_outcome_seq.sql" {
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
	if _, err := db.Exec("INSERT INTO runs (id, tenant_id, status, request, created_at, updated_at) VALUES ('r', 't', ?, '{}', 1, 1)", int(filament.RunPaused)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO run_dedup_seen (tenant_id, run_id, last_seq, created_at, updated_at) VALUES ('t', 'r', 7, 1, 1)"); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	run, err := New(db).LoadRun(ctx, "t", "r")
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != filament.RunPaused || run.OutcomeSeq != 0 {
		t.Fatalf("run = status %v, outcome sequence %d, want paused with none", run.Status, run.OutcomeSeq)
	}
	if len(run.Quarantined) != 0 {
		t.Fatalf("run quarantine = %v, want none", run.Quarantined)
	}
}
