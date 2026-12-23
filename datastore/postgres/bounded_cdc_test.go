package postgres_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/checkpoint"
	_ "github.com/galaxy-io/filament/connectors/postgres"
	"github.com/galaxy-io/filament/datastore/postgres"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/internal/compile"
	"github.com/galaxy-io/filament/internal/continuity"
	"github.com/galaxy-io/filament/internal/modules/tracker"
	"github.com/galaxy-io/filament/internal/runs"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/runner"
	"github.com/galaxy-io/filament/worker"
)

// Exercise a real log, sink and epoch store in the scratch database. Fold
// the worker facts through the tracker before admitting the next run.
func TestBoundedCDCPostgresDrain(t *testing.T) {
	t.Run("fresh", func(t *testing.T) { testPostgresDrain(t, false, false) })
	t.Run("resync", func(t *testing.T) { testPostgresDrain(t, true, true) })
	t.Run("legacy", func(t *testing.T) { testPostgresDrain(t, true, false) })
}

func testPostgresDrain(t *testing.T, legacy, resync bool) {
	s, _, _ := admissionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var level string
	if err := s.Pool().QueryRow(ctx, "show wal_level").Scan(&level); err != nil {
		t.Fatal(err)
	}
	if level != "logical" {
		t.Skip("requires wal_level=logical")
	}
	s.ConfigureStreamCodecs(registry.DefaultCodecs)
	suffix := uuid.NewString()[:8]
	name, namespace := "orders_"+suffix, "copy_"+suffix
	var consumer string
	exec := func(sql string) {
		t.Helper()
		if _, err := s.Pool().Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE " + name + " (id bigint PRIMARY KEY, value text NOT NULL); ALTER TABLE " + name + " REPLICA IDENTITY FULL; INSERT INTO " + name + " VALUES(1,'before'),(2,'remove')")
	t.Cleanup(func() {
		c, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		if consumer != "" {
			if _, err := s.Pool().Exec(c, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name=$1", consumer); err != nil {
				t.Error(err)
			}
			if _, err := s.Pool().Exec(c, "DROP PUBLICATION IF EXISTS "+consumer); err != nil {
				t.Error(err)
			}
		}
		if _, err := s.Pool().Exec(c, "DROP SCHEMA IF EXISTS "+namespace+" CASCADE; DROP TABLE "+name); err != nil {
			t.Error(err)
		}
	})
	compiler := drainCompiler(t, s, name, namespace)
	bus := inproc.New()
	defer func() { _ = bus.Close() }()
	deps := runner.Deps{Bus: bus, DataStore: s, Sources: registry.DefaultSources, Sinks: registry.DefaultSinks}
	var generation filament.StreamRef
	opts := compile.RunOptionOverrides{Options: filament.RunOptions{Execution: filament.ExecutionBounded, EpochBoundary: &filament.Boundary{MaxRecords: 1, MaxWait: 100 * time.Millisecond, MaxAge: 100 * time.Millisecond}}}
	plan := func(resync ...string) ([]compile.CompiledRun, error) {
		return compiler.Compile(ctx, tenantA, pipelineOne, uuid.NewString(), opts, "", filament.WorkerConfiguration{}, nil, resync)
	}
	if legacy {
		// Reproduce a pre-epoch route with an existing slot, without shipping
		// a second reader just to build the fixture.
		routes, err := plan()
		if err != nil {
			t.Fatal(err)
		}
		sub := routes[0].Submission
		desired := *sub.DesiredReplicationStream
		req := sub.Request
		req.Options.DrainToHead = false
		src, err := compiler.Worker.SourceSpec(ctx, req.Source.Connector)
		if err != nil {
			t.Fatal(err)
		}
		dst, err := compiler.Worker.SinkSpec(ctx, req.Sink.Connector)
		if err != nil {
			t.Fatal(err)
		}
		desired.ContinuityFingerprint, err = continuity.Fingerprint(continuity.Endpoint(req.Source, src.Config), continuity.Endpoint(req.Sink, dst.Config), map[string]any{"schema": "public"}, []any{"bounded", filament.WriteMerge, map[string]string{}})
		if err != nil {
			t.Fatal(err)
		}
		prior := filament.RunState{Run: filament.RunID(uuid.NewString()), Tenant: tenantA, Request: req, Status: filament.RunCompleted}
		if err := s.CreateRunWithReplicationStream(ctx, prior, desired); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ReconcileReplicationStreamResources(ctx, desired.ID, tenantA, req.Resources, "snapshot"); err != nil {
			t.Fatal(err)
		}
		if _, err := plan(); err == nil || !strings.Contains(err.Error(), "resync all resources") {
			t.Fatalf("missing checkpoint: %v", err)
		}
		reset, err := plan(name)
		if err != nil || reset[0].Submission.DesiredReplicationStream.LegacyCDC != nil {
			t.Fatalf("resync: %v", err)
		}
		if !resync {
			consumer = desired.ConsumerName
			exec("CREATE PUBLICATION " + consumer + " FOR TABLE " + name)
			var lsn string
			if err := s.Pool().QueryRow(ctx, "SELECT lsn::text FROM pg_create_logical_replication_slot($1,'pgoutput')", consumer).Scan(&lsn); err != nil {
				t.Fatal(err)
			}
			generation = filament.StreamRef{ID: desired.ID, Generation: 1}
			req.ReplicationStream = &generation
			key, _ := req.ResourceCheckpointKey(name)
			if err := s.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{Key: key, Run: prior.Run, Checkpoint: checkpoint.NewStreamDelta(name, lsn, 1)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	cycle := func(want int64) {
		t.Helper()
		var reset []string
		if resync && generation.ID == "" {
			reset = []string{name}
		}
		compiled, err := plan(reset...)
		if err != nil || len(compiled) != 1 {
			t.Fatalf("compile routes=%d err=%v", len(compiled), err)
		}
		submission := compiled[0].Submission
		if submission.Request.Options.IsolateResourceFailures || !submission.Request.Options.DrainToHead || submission.DesiredReplicationStream == nil {
			t.Fatal("missing epoch admission")
		}
		if len(reset) > 0 {
			desired := submission.DesiredReplicationStream
			review, err := s.ReviewReplicationStream(ctx, *desired)
			if err != nil || review == nil {
				t.Fatalf("expected generation review: %v", err)
			}
			desired.NewGenerationToken = review.Token
		}
		if consumer == "" {
			consumer = submission.DesiredReplicationStream.ConsumerName
		}
		if migration := submission.DesiredReplicationStream.LegacyCDC; migration != nil {
			// Stale compiler evidence must roll back both the fingerprint and run.
			position := migration.Position
			migration.Position = "0/1"
			_, err := runs.Submit(ctx, bus, s, submission)
			if err == nil || !strings.Contains(err.Error(), "checkpoint changed") {
				t.Fatalf("stale admission: %v", err)
			}
			migration.Position = position
			current, err := s.LoadReplicationStream(ctx, generation.ID)
			if err != nil || current.ContinuityFingerprint != migration.Fingerprint {
				t.Fatalf("stale admission changed generation: %v", err)
			}
		}
		id, err := runs.Submit(ctx, bus, s, submission)
		if err != nil {
			t.Fatal(err)
		}
		state, err := s.LoadRun(ctx, tenantA, id)
		if err != nil {
			t.Fatal(err)
		}
		if generation.ID == "" {
			generation = *state.Request.ReplicationStream
		} else if *state.Request.ReplicationStream != generation {
			t.Fatal("changed stream generation")
		}
		facts, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = facts.Close() }()
		done := make(chan error, 1)
		spec := state.ExecutionSpec()
		go func() { done <- runner.RunOne(ctx, deps, spec) }()
		awaitDrain(t, ctx, facts, id, s)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		state, err = s.LoadRun(ctx, tenantA, id)
		if want > 0 {
			var started time.Time
			if err := s.Pool().QueryRow(ctx, "SELECT _filament_run_started_at FROM "+namespace+"."+name+" WHERE id=1").Scan(&started); err != nil || !started.Equal(state.StartedAt) {
				t.Fatalf("audit start=%v run start=%v err=%v", started, state.StartedAt, err)
			}
		}
		if err != nil || state.Status != filament.RunCompleted || state.Records != want {
			t.Fatalf("status=%v records=%d want=%d err=%v", state.Status, state.Records, want, err)
		}
	}
	if legacy && !resync {
		cycle(0)
		stream, err := s.LoadStreamState(ctx, filament.StreamStateRequest{Tenant: tenantA, Stream: generation})
		if err != nil || stream.LastEpoch == nil || len(stream.CommittedPositions) == 0 {
			t.Fatalf("idle migration failed to certify progress: %v", err)
		}
	} else {
		cycle(2)
	}
	exec("UPDATE " + name + " SET value='after' WHERE id=1; DELETE FROM " + name + " WHERE id=2; INSERT INTO " + name + " VALUES (3,'new')")
	cycle(3)
	// Generate unrelated WAL while the publication stays idle.
	exec("CREATE TABLE " + namespace + ".unpublished (id int)")
	var head string
	if err := s.Pool().QueryRow(ctx, "SELECT pg_current_wal_lsn()::text").Scan(&head); err != nil {
		t.Fatal(err)
	}
	cycle(0)
	var advanced bool
	if err := s.Pool().QueryRow(ctx, "SELECT confirmed_flush_lsn >= $2::pg_lsn FROM pg_replication_slots WHERE slot_name=$1", consumer, head).Scan(&advanced); err != nil || !advanced {
		t.Fatalf("idle drain did not acknowledge through %s: %v", head, err)
	}
	var actual string
	if err := s.Pool().QueryRow(ctx, "SELECT string_agg(value, ',' ORDER BY id) FROM "+namespace+"."+name).Scan(&actual); err != nil || actual != "after,new" {
		t.Fatalf("destination=%q err=%v", actual, err)
	}
}

func awaitDrain(t *testing.T, ctx context.Context, facts eventbus.Subscription, run filament.RunID, s *postgres.Store) {
	t.Helper()
	m := tracker.New()
	if err := m.Mount(ctx, module.Deps{DataStore: s}); err != nil {
		t.Fatal(err)
	}
	fold := m.Subscriptions()[0].Handler
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case msg := <-facts.C():
			f, err := events.Decode(msg)
			if err != nil {
				t.Fatal(err)
			}
			if err := fold(ctx, msg); err != nil {
				t.Fatal(err)
			}
			_ = msg.Ack()
			if f.Run != run {
				continue
			}
			switch d := f.Data.(type) {
			case events.RunCompletedEvent:
				return
			case events.RunFailedEvent:
				t.Fatal(d.Error)
			}
		}
	}
}

func drainCompiler(t *testing.T, s *postgres.Store, name, namespace string) *compile.Compiler {
	t.Helper()
	ctx := t.Context()
	for id, config := range map[string]map[string]any{connectionOne: {"dsn": testDSN(t), "replication": "cdc"}, connectionTwo: {"dsn": testDSN(t), "schema": namespace}} {
		c, err := s.LoadConnection(ctx, tenantA, id)
		if err != nil {
			t.Fatal(err)
		}
		c.Config = config
		if _, err := s.UpdateConnection(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	graph := &ingestionv1.PipelineGraph{Nodes: []*ingestionv1.PipelineNode{{Id: "src", ConnectionId: connectionOne}, {Id: "dst", ConnectionId: connectionTwo}}, Edges: []*ingestionv1.PipelineEdge{{FromNode: "src", ToNode: "dst", Resource: name, WriteMode: ingestionv1.WriteMode_WRITE_MODE_MERGE}}}
	if _, err := s.CreatePipelineVersion(ctx, tenantA, pipelineOne, &ingestionv1.PipelineVersion{Graph: graph}); err != nil {
		t.Fatal(err)
	}
	return &compile.Compiler{Store: s, Worker: worker.Local(registry.DefaultSources, registry.DefaultSinks)}
}
