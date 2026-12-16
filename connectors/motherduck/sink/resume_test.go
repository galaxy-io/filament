package motherduck

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/internal/modules/engine"
	"github.com/galaxy-io/filament/internal/modules/orchestrator"
	"github.com/galaxy-io/filament/internal/modules/tracker"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/registry"
)

// keysetSource reads ids 1..10 in key order and resumes after the saved key, as
// the SQL sources do. While armed it fails once, after failAfter rows.
type keysetSource struct {
	armed     *atomic.Bool
	failAfter int64
}

func (*keysetSource) Spec() filament.ConnectorSpec {
	return filament.ConnectorSpec{Name: "keyset", SourcePolicies: filament.SourcePolicies(filament.IngestionFullUpsert)}
}
func (*keysetSource) Validate(filament.Config) error                   { return nil }
func (*keysetSource) Configure(context.Context, filament.Config) error { return nil }
func (*keysetSource) Teardown(context.Context) error                   { return nil }
func (*keysetSource) Extract(context.Context, filament.RecordSink, filament.ExtractOpts) error {
	return errors.New("full_upsert must read resumably")
}

func (*keysetSource) Schema(_ context.Context, resource string) (filament.RecordSchema, error) {
	return filament.RecordSchema{
		Resource:   resource,
		Fields:     []filament.SchemaField{{Name: "id", Logical: filament.LogicalInt64}},
		PrimaryKey: []string{"id"},
	}, nil
}

func (*keysetSource) PlanResume(_ context.Context, resources []string, prev map[string]filament.Checkpoint) (map[string]filament.Checkpoint, error) {
	out := map[string]filament.Checkpoint{}
	for _, r := range resources {
		if cp := prev[r]; cp != nil {
			out[r] = cp
			continue
		}
		out[r] = checkpoint.KeysetCheckpoint{
			Mode: checkpoint.ModeKeyset, Cols: []string{"id"}, Types: []string{"bigint"},
			Shards: []checkpoint.KeysetShard{{}},
		}.ToCheckpoint(r)
	}
	return out, nil
}

func (s *keysetSource) ExtractFrom(ctx context.Context, sink filament.RecordSink, opts filament.ExtractOpts, plan map[string]filament.Checkpoint) error {
	for _, resource := range opts.Resources {
		schema, _ := s.Schema(ctx, resource)
		w, err := sink.Builder(resource, 0, schema)
		if err != nil {
			return err
		}
		from := int64(0)
		if ks, ok := checkpoint.ParseKeyset(plan[resource]); ok && len(ks.Shards) == 1 && len(ks.Shards[0].Key) == 1 {
			from, _ = strconv.ParseInt(ks.Shards[0].Key[0], 10, 64)
		}
		for id := from + 1; id <= 10; id++ {
			if id > s.failAfter && s.armed.CompareAndSwap(true, false) {
				return errors.New("source connection lost")
			}
			w.Int64(id)
			if err := w.EndRow(filament.RowMeta{Op: filament.OpInsert, Key: []string{strconv.FormatInt(id, 10)}}); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestUpsertResumeAfterPartialKeepsEveryRow(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run("interrupted="+strconv.FormatBool(fail), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), "resume.duckdb")
			var armed atomic.Bool
			sources, sinks := registry.NewSources(), registry.NewSinks()
			sources.Register("keyset", func() filament.Source { return &keysetSource{armed: &armed, failAfter: 6} })
			sinks.Register("motherduck", func() filament.Sink { return newLocal(path) })
			armed.Store(fail)

			bus, store, orch := inproc.New(), sqlite.NewMemory(), orchestrator.New()
			mods, err := module.MountAll(ctx, module.Deps{Bus: bus, DataStore: store, Sources: sources, Sinks: sinks},
				tracker.New(), engine.New(), orch)
			if err != nil {
				t.Fatal(err)
			}
			h := host.New(bus)
			if err := h.Run(ctx, mods...); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = h.Close(); _ = bus.Close() }()

			request := filament.RunRequest{
				Tenant:         "t1",
				Source:         filament.Ref{Connector: "keyset"},
				Sink:           filament.Ref{Connector: "motherduck", Config: map[string]any{"schema": "main"}},
				Resources:      []string{"events"},
				IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionFullUpsert},
				Options:        filament.RunOptions{BatchMaxRows: 2, CheckpointEvery: 1},
			}
			id, err := orch.Submit(ctx, filament.RunSubmission{Request: request})
			if err != nil {
				t.Fatal(err)
			}
			wait := func(want ...filament.RunStatus) filament.RunState {
				for {
					run, err := store.LoadRun(ctx, "t1", id)
					if err == nil && slices.Contains(want, run.Status) {
						return run
					}
					if ctx.Err() != nil {
						t.Fatalf("status = %v (%q), want %v", run.Status, run.Error, want)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			if fail {
				// A partial run resumes under its own id. A failed one needs a new run.
				if wait(filament.RunPartial, filament.RunFailed).Status == filament.RunPartial {
					cp, err := store.LoadCheckpoint(ctx, "t1", id, "events")
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("partial: saved checkpoint = %v", cp.Raw())
					err = events.Emit(ctx, bus, events.RunRequested, events.Envelope{Tenant: "t1", Run: id}, events.RunRequestedEvent{})
					if err != nil {
						t.Fatal(err)
					}
				} else {
					t.Log("failed: starting a new run")
					if id, err = orch.Submit(ctx, filament.RunSubmission{Request: request}); err != nil {
						t.Fatal(err)
					}
				}
			}
			run := wait(filament.RunCompleted)
			rows := queryLocal(t, path, `SELECT count(*), min(id), max(id) FROM "main"."events"`)
			t.Logf("completed: run records = %d, destination count/min/max = %v", run.Records, rows[0])
			if rows[0][0] != int64(10) {
				t.Fatalf("run completed but destination holds %v of 10 rows (min id %v): staged rows were lost", rows[0][0], rows[0][1])
			}
		})
	}
}
