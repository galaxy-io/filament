package postgres

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
)

func TestAbortPreservesDurableRows(t *testing.T) {
	for _, mode := range []filament.IngestionType{filament.IngestionFullAppend, filament.IngestionFullUpsert, filament.IngestionCDCMerge, filament.IngestionFullReplace} {
		t.Run(string(mode), func(t *testing.T) {
			ctx, s, _ := driftSink(t, "strict", mode, false)
			if err := s.EnsureSchema(ctx, "items", driftModel()); err != nil {
				t.Fatal(err)
			}
			q := pgx.Identifier{s.schema, "items"}.Sanitize()
			if _, err := s.pool.Exec(ctx, "INSERT INTO "+q+" VALUES (1,'durable')"); err != nil {
				t.Fatal(err)
			}
			if err := s.Begin(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.Abort(ctx); err != nil {
				t.Fatal(err)
			}
			var rows int
			if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM "+q).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if rows != 1 {
				t.Fatalf("rows=%d want=1", rows)
			}
		})
	}
}

func TestAbortDoesNotTouchMissingReplacement(t *testing.T) {
	ctx, s, _ := driftSink(t, "strict", filament.IngestionFullReplace, false)
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureSchema(ctx, "items", driftModel()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, "DROP TABLE "+s.tables["items"].qualified); err != nil {
		t.Fatal(err)
	}
	if err := s.Abort(ctx); err != nil {
		t.Fatal(err)
	}
}
