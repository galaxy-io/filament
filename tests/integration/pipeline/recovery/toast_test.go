//go:build integration

package recovery_test

// A continuous Postgres pipeline that met an update it cannot read, through the
// control plane that runs it: the datastore admits its runs, the supervisor
// starts its attempts, and a run that reads the table again takes over.

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	_ "github.com/galaxy-io/filament/connectors/postgres" // registers the connector and its position codecs
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/datastore/postgres"
	"github.com/galaxy-io/filament/internal/modules/streamsupervisor"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/runner"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

const tenant = "8d1f5c52-6a0e-4f0e-9d0b-0c5a3f6b8940"

// newStore migrates a datastore in a database of its own.
func newStore(t *testing.T, ctx context.Context, pg *testcontainers.PG) *postgres.Store {
	t.Helper()
	name := "store_" + uuid.NewString()[:8]
	if _, err := pg.Pool().Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(pg.DSN())
	if err != nil {
		t.Fatal(err)
	}
	dsn.Path = "/" + name
	db, err := postgres.NewSQLDB(dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := postgres.Migrate(db); err != nil {
		t.Fatal(err)
	}
	pool, err := postgres.NewPool(ctx, dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = pg.Pool().Exec(context.WithoutCancel(ctx), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
	})
	store := postgres.New(pool)
	store.ConfigureStreamCodecs(registry.DefaultCodecs)
	if err := store.EnsureTenant(ctx, tenant, "TOAST"); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestPausedStreamRecoversFromMissingTOASTValue(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	exec := func(sql string) {
		t.Helper()
		if _, err := pg.Pool().Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	const bad, good = "recover_docs", "recover_jobs"
	for _, table := range []string{bad, good} {
		exec(`CREATE TABLE ` + table + ` (id bigint PRIMARY KEY, body text, note text NOT NULL DEFAULT '')`)
		exec(`ALTER TABLE ` + table + ` ALTER COLUMN body SET STORAGE EXTERNAL`)
		exec(`INSERT INTO ` + table + ` (id, body) SELECT g, repeat('body ' || g, 2000) FROM generate_series(1, 3) g`)
	}
	store := newStore(t, ctx, pg)
	source, sink, pipeline := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, c := range []filament.Connection{
		{ID: source, Tenant: tenant, Kind: filament.ConnectorKindSource, Name: "source", Connector: "postgres"},
		{ID: sink, Tenant: tenant, Kind: filament.ConnectorKindSink, Name: "sink", Connector: "postgres"},
	} {
		if _, err := store.CreateConnection(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: pipeline, TenantId: tenant, Name: "toast"}); err != nil {
		t.Fatal(err)
	}
	version, err := store.CreatePipelineVersion(ctx, tenant, pipeline, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatal(err)
	}
	write, err := filament.PlanContinuousWrite(pgsource.New().Spec(), pgsink.New().Spec(), filament.WriteMerge)
	if err != nil {
		t.Fatal(err)
	}
	namespace := "recover_" + uuid.NewString()[:8]
	resources := []string{bad, good}
	policies, types := map[string]filament.WritePolicy{}, map[string]filament.IngestionType{}
	for _, table := range resources {
		policy := write.Policy
		policy.Resource = table
		policies[table], types[table] = policy, filament.IngestionCDCMerge
	}
	// submit asks for a run the way the server does, under a stream it proposes.
	submit := func(resync ...string) filament.RunState {
		t.Helper()
		id := uuid.NewString()
		plan, err := pgsource.New().PlanReplicationStream(filament.ReplicationStreamPlanningRequest{ReplicationStreamID: id, Resources: resources})
		if err != nil {
			t.Fatal(err)
		}
		run := filament.RunState{Run: filament.RunID(uuid.NewString()), Tenant: tenant, Status: filament.RunRequested, Request: filament.RunRequest{
			Tenant: tenant, PipelineID: pipeline, PipelineVersionID: version.GetId(), CheckpointRoute: "route",
			SourceConnectionID: source, SinkConnectionID: sink,
			Source:    filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "replication": "cdc"}},
			Sink:      filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": namespace}},
			Resources: resources, Resync: resync, WritePolicies: policies, IngestionTypes: types,
			Options: filament.RunOptions{Execution: filament.ExecutionContinuous, EpochBoundary: &filament.Boundary{MaxRecords: 100, MaxWait: 200 * time.Millisecond, MaxAge: 200 * time.Millisecond}},
		}}
		if err := store.CreateRunWithReplicationStream(ctx, run, filament.ReplicationStream{
			ID: id, Tenant: tenant, PipelineID: pipeline, Route: "route", SourceConnectionID: source, SinkConnectionID: sink,
			ConsumerName: plan.ConsumerName, ConsumerConfig: plan.ConsumerConfig, ContinuityFingerprint: "same", CreatedFromPipelineVersionID: version.GetId(),
		}); err != nil {
			t.Fatal(err)
		}
		admitted, err := store.LoadRun(ctx, tenant, run.Run)
		if err != nil {
			t.Fatal(err)
		}
		return admitted
	}
	state := func(run filament.RunState) filament.StreamState {
		t.Helper()
		request, err := run.StreamStateRequest()
		if err != nil {
			t.Fatal(err)
		}
		state, err := store.LoadStreamState(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	eventually := func(what string, done func() bool) {
		t.Helper()
		for !done() {
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	landed := func() bool {
		for _, table := range resources {
			want, err := rows(ctx, pg.Pool(), pgx.Identifier{table})
			if err != nil {
				t.Fatal(err)
			}
			got, err := rows(ctx, pg.Pool(), pgx.Identifier{namespace, table})
			if err != nil || !maps.Equal(got, want) {
				return false
			}
		}
		return true
	}

	supervisor := streamsupervisor.New(runner.Deps{DataStore: store, StreamStore: store, Sources: registry.DefaultSources, Sinks: registry.DefaultSinks}, nil)
	first := submit()
	supervisor.Start(ctx)
	t.Cleanup(supervisor.Close)
	eventually("the first copy", landed)

	exec(`UPDATE ` + bad + ` SET id = 10, note = 'moved' WHERE id = 1`)
	exec(`INSERT INTO ` + good + ` (id, body) VALUES (4, 'small')`)
	exec(`DELETE FROM ` + good + ` WHERE id = 2`)
	var failed filament.StreamState
	eventually("the stream to stop", func() bool {
		failed = state(first)
		return failed.Attempt != nil && failed.Attempt.EndedAt != nil && strings.Contains(failed.Attempt.Reason, "unchanged TOAST column")
	})
	// The supervisor pauses a stream like this once its retries run out.
	// Pausing it here, between attempts, skips the wait for the backoff.
	request, err := first.StreamStateRequest()
	if err != nil {
		t.Fatal(err)
	}
	eventually("the pause", func() bool {
		current := state(first)
		if current.Attempt != nil && current.Attempt.EndedAt == nil {
			return false
		}
		err := store.SetDesiredState(ctx, filament.DesiredStateChange{StreamStateRequest: request, ExpectedRevision: current.Revision, Desired: filament.StreamPaused})
		return err == nil
	})
	paused := state(first)
	if paused.Desired != filament.StreamPaused || *paused.LastEpoch != *failed.LastEpoch {
		t.Fatalf("paused stream = %s at epoch %v, want paused at %v", paused.Desired, paused.LastEpoch, failed.LastEpoch)
	}
	got, err := rows(ctx, pg.Pool(), pgx.Identifier{namespace, bad})
	if err != nil {
		t.Fatal(err)
	}
	if row, ok := got["10"]; ok || got["1"] == "" {
		t.Fatalf("the update that could not be read changed the destination: row 10 = %.40q", row)
	}

	exec(`ALTER TABLE ` + bad + ` REPLICA IDENTITY FULL`)
	second := submit(bad)
	eventually("the resync to catch up", landed)
	if *first.Request.ReplicationStream != *second.Request.ReplicationStream {
		t.Fatal("the resync started another stream")
	}
	exec(`UPDATE ` + bad + ` SET note = 'later' WHERE id = 2`)
	exec(`UPDATE ` + bad + ` SET id = 30 WHERE id = 3`)
	exec(`UPDATE ` + good + ` SET body = 'new' WHERE id = 1`)
	eventually("the stream to go on", landed)
	current := state(second)
	if current.Run != second.Run || current.Desired != filament.StreamEnabled || current.Attempt == nil || current.Attempt.EndedAt != nil {
		t.Fatalf("stream after recovery: run %s desired %s", current.Run, current.Desired)
	}
}

// rows reads a table as id to its other columns.
func rows(ctx context.Context, pool *pgxpool.Pool, table pgx.Identifier) (map[string]string, error) {
	result, err := pool.Query(ctx, fmt.Sprintf(`SELECT id::text, coalesce(body, '(null)') || '|' || note FROM %s`, table.Sanitize()))
	if err != nil {
		return nil, err
	}
	defer result.Close()
	out := map[string]string{}
	for result.Next() {
		var id, row string
		if err := result.Scan(&id, &row); err != nil {
			return nil, err
		}
		if _, ok := out[id]; ok {
			return nil, fmt.Errorf("%s holds key %s twice", table.Sanitize(), id)
		}
		out[id] = row
	}
	return out, result.Err()
}
