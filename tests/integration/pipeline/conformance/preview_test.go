//go:build integration

package conformance_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	mysqlsink "github.com/galaxy-io/filament/connectors/mysql/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/schema"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
	"github.com/galaxy-io/filament/worker"
)

func TestPreviewThenWiden(t *testing.T) {
	ctx := t.Context()
	pg := testcontainers.SharedPostgres(t)
	my := testcontainers.SharedMySQL(t)
	const name = "schema_preview_items"
	if _, err := pg.Pool().Exec(ctx, "CREATE TABLE schema_preview_items (id integer PRIMARY KEY, label varchar(5), amount numeric(6,2)); INSERT INTO schema_preview_items VALUES (1,'first',10.25)"); err != nil {
		t.Fatal(err)
	}
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks.Register("mysql", func() filament.Sink { return mysqlsink.New() })
	src := map[string]any{"dsn": pg.DSN(), "schema": "public"}
	dst := map[string]any{"dsn": my.RootDSN, "database": "schema_preview", "schema_evolution": "safe_widen"}
	local := worker.Local(sources, sinks)
	preview, previewErr := local.(filament.SchemaPreviewWorker).PreviewSchema(ctx, filament.SchemaProbe{Source: "postgres", Sink: "mysql", SourceConfig: filament.NewConfig(src), SinkConfig: filament.NewConfig(dst), Resource: name})
	if previewErr != nil || len(preview) == 0 {
		t.Fatalf("preview missing database %v, %v", preview, previewErr)
	}
	var databases int
	if err := my.RootDB.QueryRowContext(ctx, "SELECT count(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME='schema_preview'").Scan(&databases); err != nil || databases != 0 {
		t.Fatalf("preview created database %d, %v", databases, err)
	}
	spec := filament.RunSpec{Tenant: "t1", Run: "initial", Source: filament.Ref{Connector: "postgres", Config: src}, Sink: filament.Ref{Connector: "mysql", Config: dst}, Resources: []string{name}, Options: filament.RunOptions{DisableConformance: true}}
	if got := runPair(t, ctx, sources, sinks, spec); got.terminal != events.RunCompleted.Name() {
		t.Fatal(got)
	}
	if _, err := pg.Pool().Exec(ctx, "ALTER TABLE schema_preview_items ALTER COLUMN label TYPE varchar(25), ALTER COLUMN amount TYPE numeric(10,4); UPDATE schema_preview_items SET label='beyond five',amount=45678.1234"); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(worker.Handler(local))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, w := range []filament.Worker{local, worker.Remote(srv.URL)} {
		actions, err := w.(filament.SchemaPreviewWorker).PreviewSchema(ctx, filament.SchemaProbe{Source: "postgres", Sink: "mysql", SourceConfig: filament.NewConfig(src), SinkConfig: filament.NewConfig(dst), Resource: name})
		if err != nil || len(actions) != 2 || !strings.Contains(strings.Join(actions, " "), "varchar(25)") {
			t.Fatalf("actions %v err %v", actions, err)
		}
	}
	review := schema.Review{Scope: filament.SchemaReviewScope(spec.Tenant, spec.PipelineID, spec.CheckpointRoute, spec.SourceConnectionID, spec.SinkConnectionID, spec.Sink), Required: true, ColumnTypes: map[string]string{"label": "varchar(32)", "amount": "decimal(13,5)"}, Approved: map[string]string{}}
	var revision filament.SchemaRevision
	_, err := worker.Remote(srv.URL).(filament.SchemaPreviewWorker).PreviewSchema(ctx, filament.SchemaProbe{Source: "postgres", Sink: "mysql", SourceConfig: filament.NewConfig(src), SinkConfig: filament.NewConfig(dst), Resource: name, Review: review, Revision: &revision})
	if err != nil || revision.Outcome != "pending approval" || len(revision.Proposals) != 2 {
		t.Fatalf("review %+v err %v", revision, err)
	}
	for _, p := range revision.Proposals {
		review.Approved[p.Column] = p.Token
	}
	spec.SchemaReviews = map[string]schema.Review{name: review}
	var width int
	if err := my.RootDB.QueryRowContext(ctx, "SELECT CHARACTER_MAXIMUM_LENGTH FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='schema_preview' AND TABLE_NAME='schema_preview_items' AND COLUMN_NAME='label'").Scan(&width); err != nil || width != 5 {
		t.Fatalf("preview changed width %d, %v", width, err)
	}
	spec.Run = "widen"
	if got := runPair(t, ctx, sources, sinks, spec); got.terminal != events.RunCompleted.Name() || len(got.altered) != 0 {
		t.Fatal(got)
	}
	if err := my.RootDB.QueryRowContext(ctx, "SELECT CHARACTER_MAXIMUM_LENGTH FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='schema_preview' AND TABLE_NAME='schema_preview_items' AND COLUMN_NAME='label'").Scan(&width); err != nil || width != 32 {
		t.Fatalf("approved width %d, %v", width, err)
	}
	var rows int
	if err := my.RootDB.QueryRowContext(ctx, "SELECT count(*) FROM schema_preview.schema_preview_items WHERE label='beyond five' AND amount=45678.1234").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("widened data %d, %v", rows, err)
	}
}

func TestReviewPreservesEarlierMySQLReplacement(t *testing.T) {
	ctx := t.Context()
	pg, my := testcontainers.SharedPostgres(t), testcontainers.SharedMySQL(t)
	if _, err := pg.Pool().Exec(ctx, `CREATE TABLE hold_a (id integer PRIMARY KEY);
 INSERT INTO hold_a VALUES (1);
 CREATE TABLE hold_b (id integer PRIMARY KEY);
 INSERT INTO hold_b VALUES (2);`); err != nil {
		t.Fatal(err)
	}
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks.Register("mysql", func() filament.Sink { return mysqlsink.New() })
	spec := filament.RunSpec{
		Tenant: "t1", Run: "baseline", Resources: []string{"hold_a", "hold_b"},
		Source:        filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": "public"}},
		Sink:          filament.Ref{Connector: "mysql", Config: map[string]any{"dsn": my.RootDSN, "database": "hold_snapshot", "schema_evolution": "safe_widen"}},
		SchemaReviews: map[string]schema.Review{"hold_b": {Required: true}},
	}
	if got := runPair(t, ctx, sources, sinks, spec); got.terminal != events.RunCompleted.Name() {
		t.Fatal(got)
	}
	if _, err := pg.Pool().Exec(ctx, "DELETE FROM hold_a; ALTER TABLE hold_b ADD COLUMN extra integer"); err != nil {
		t.Fatal(err)
	}
	spec.Run = "held"
	if got := runPair(t, ctx, sources, sinks, spec); got.terminal != events.RunFailed.Name() || !strings.Contains(got.err, "review required") {
		t.Fatal(got)
	}
	var id int
	if err := my.RootDB.QueryRowContext(ctx, "SELECT id FROM hold_snapshot.hold_a").Scan(&id); err != nil || id != 1 {
		t.Fatalf("snapshot id=%d err=%v", id, err)
	}
}
