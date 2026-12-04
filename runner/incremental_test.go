package runner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
)

type incrementalTestSource struct {
	previous map[string]filament.Checkpoint
	cursors  map[string]filament.ResourceCursorConfig
}

func TestScheduledCDCLoadsPipelineCheckpointAcrossRuns(t *testing.T) {
	ctx := context.Background()
	store := sqlite.NewMemory()
	spec := filament.RunSpec{
		Tenant: "tenant", Run: "run-b", PipelineID: "pipe", PipelineVersionID: "version-2",
		CheckpointRoute: "route/source/sink/cdc", Resources: []string{"users"},
	}
	key, _ := spec.ResourceCheckpointKey("users")
	want := checkpoint.NewStreamDelta("users", "0/16B6C50", 41)
	if err := store.SaveResourceCheckpoint(ctx, spec.Tenant, filament.ResourceCheckpointState{Key: key, Run: "run-a", Checkpoint: want}); err != nil {
		t.Fatal(err)
	}
	got, err := loadChangeCheckpoints(ctx, store, spec)
	if err != nil {
		t.Fatal(err)
	}
	lsn, seq, ok := checkpoint.ParseStream(got["users"])
	if !ok || lsn != "0/16B6C50" || seq != 41 {
		t.Fatalf("scheduled checkpoint = %#v", got["users"])
	}
}

// TestResetResyncCheckpointSavesMarkerUnderResyncRun pins the
// reset shape: the resync run's marker replaces the discarded
// progress under its own run id, and planning loads read it as no
// progress at all.
func TestResetResyncCheckpointSavesMarkerUnderResyncRun(t *testing.T) {
	ctx := context.Background()
	store := sqlite.NewMemory()
	spec := filament.RunSpec{
		Tenant: "tenant", Run: "run-b", PipelineID: "pipe", PipelineVersionID: "version-2",
		CheckpointRoute: "route/source/sink", Resources: []string{"users"}, Resync: []string{"users"},
	}
	key, _ := spec.ResourceCheckpointKey("users")
	if err := store.SaveRun(ctx, filament.RunState{Run: "run-b", Tenant: "tenant", Status: filament.RunRunning}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveResourceCheckpoint(ctx, spec.Tenant, filament.ResourceCheckpointState{Key: key, Run: "run-a", Checkpoint: checkpoint.NewStreamDelta("users", "0/16B6C50", 41)}); err != nil {
		t.Fatal(err)
	}
	if err := resetResyncCheckpoint(ctx, store, spec, key); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadResourceCheckpoint(ctx, spec.Tenant, key)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Run != "run-b" || !checkpoint.IsResetCheckpoint(stored.Checkpoint) {
		t.Fatalf("route checkpoint after reset = run %s raw %v, want the run-b reset marker", stored.Run, stored.Checkpoint.Raw())
	}
	got, err := loadChangeCheckpoints(ctx, store, spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("change checkpoints after reset = %v, want none (the marker carries no progress)", got)
	}
}

func (*incrementalTestSource) Spec() filament.ConnectorSpec {
	return filament.ConnectorSpec{
		Name: "test",
		SourcePolicies: filament.SourcePolicies(
			filament.IngestionFullUpsert,
			filament.IngestionIncrementalUpsert,
		),
	}
}
func (*incrementalTestSource) Validate(filament.Config) error                   { return nil }
func (*incrementalTestSource) Configure(context.Context, filament.Config) error { return nil }
func (*incrementalTestSource) Extract(context.Context, filament.RecordSink, filament.ExtractOpts) error {
	return nil
}
func (*incrementalTestSource) Teardown(context.Context) error { return nil }
func (*incrementalTestSource) Schema(context.Context, string) (filament.RecordSchema, error) {
	return filament.RecordSchema{
		Fields: []filament.SchemaField{
			{Name: "id", Logical: filament.LogicalInt64},
			{Name: "updated_at", Logical: filament.LogicalTimestampTZ, Native: "timestamptz"},
		},
		PrimaryKey: []string{"id"},
	}, nil
}

func (*incrementalTestSource) CursorColumns(context.Context, string) ([]filament.CursorColumn, error) {
	return []filament.CursorColumn{{
		SchemaField: filament.SchemaField{Name: "updated_at", Logical: filament.LogicalTimestampTZ, Native: "timestamptz"},
		Eligible:    true, Recommended: true,
	}}, nil
}

func (*incrementalTestSource) ExtractFrom(context.Context, filament.RecordSink, filament.ExtractOpts, map[string]filament.Checkpoint) error {
	return nil
}

type incrementalTestSink struct{}

func (*incrementalTestSink) Spec() filament.SinkSpec {
	return filament.SinkSpec{Name: "test-sink", Capabilities: filament.SinkCapabilities{WritePolicies: filament.WriteCapabilities(filament.IngestionFullAppend, filament.IngestionFullReplace, filament.IngestionFullUpsert, filament.IngestionIncrementalUpsert)}}
}
func (*incrementalTestSink) Open(context.Context, filament.RunSpec) error { return nil }
func (*incrementalTestSink) Apply(context.Context, *arrowbatch.Batch, filament.ApplyOptions) (filament.WriteReceipt, error) {
	return filament.WriteReceipt{}, nil
}
func (*incrementalTestSink) Commit(context.Context) error { return nil }
func (*incrementalTestSink) Abort(context.Context) error  { return nil }
func (*incrementalTestSink) Name() string                 { return "test-sink" }

func (s *incrementalTestSource) PlanIncremental(_ context.Context, resources []string, prev map[string]filament.Checkpoint, cursors map[string]filament.ResourceCursorConfig) (map[string]filament.Checkpoint, error) {
	s.previous, s.cursors = prev, cursors
	out := make(map[string]filament.Checkpoint, len(resources))
	for _, resource := range resources {
		if cp := prev[resource]; cp != nil {
			out[resource] = cp
		} else {
			out[resource] = filament.NewCheckpoint(resource).Set("position", "initial")
		}
	}
	return out, nil
}

func TestResolveExtractorCarriesCheckpointAcrossRuns(t *testing.T) {
	ctx := context.Background()
	store := sqlite.NewMemory()
	plan := filament.IngestionPlan{}
	base := filament.RunSpec{
		Tenant: "tenant", Run: "run-a", PipelineID: "pipe", PipelineVersionID: "version-1", CheckpointRoute: "route/source/sink",
		Source: filament.Ref{Connector: "test"}, Resources: []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
		CursorConfigs:  map[string]filament.ResourceCursorConfig{"users": {Field: "updated_at", LookbackSeconds: 300}},
	}
	first := &incrementalTestSource{}
	if _, err := resolveExtractor(ctx, store, first, base, plan, nil); err != nil {
		t.Fatal(err)
	}
	key, _ := base.ResourceCheckpointKey("users")
	seeded, err := store.LoadResourceCheckpoint(ctx, base.Tenant, key)
	if err != nil || seeded.Checkpoint.String("position") != "initial" {
		t.Fatalf("seeded checkpoint = %#v, err = %v", seeded, err)
	}

	advanced := filament.NewCheckpoint("users").Set("position", "next-run")
	if err := store.SaveResourceCheckpoint(ctx, base.Tenant, filament.ResourceCheckpointState{Key: key, Run: "run-a", Checkpoint: advanced}); err != nil {
		t.Fatal(err)
	}
	secondSpec := base
	secondSpec.Run = "run-b"
	second := &incrementalTestSource{}
	if _, err := resolveExtractor(ctx, store, second, secondSpec, plan, nil); err != nil {
		t.Fatal(err)
	}
	if second.previous["users"].String("position") != "next-run" {
		t.Fatalf("previous checkpoint = %#v", second.previous["users"].Raw())
	}
	if second.cursors["users"].Field != "updated_at" {
		t.Fatalf("cursor config = %#v", second.cursors)
	}
}

type resyncTestSink struct {
	incrementalTestSink
	openErr error
}

func (s *resyncTestSink) Open(context.Context, filament.RunSpec) error {
	return s.openErr
}

func TestRunOneResyncCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name       string
		owner      filament.RunID
		openErr    error
		wantRead   bool
		wantResume bool
		wantSaved  string
	}{
		{name: "fresh resync ignores previous run", owner: "old-run", wantRead: true, wantSaved: "initial"},
		{name: "resumed resync keeps its own checkpoint", owner: "run", wantRead: true, wantResume: true, wantSaved: "saved"},
		{name: "sink open failure keeps previous checkpoint", owner: "old-run", openErr: errors.New("sink unavailable"), wantSaved: "saved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := sqlite.NewMemory()
			defer func() { _ = store.Close() }()
			bus := inproc.New()
			defer func() { _ = bus.Close() }()
			facts, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = facts.Close() }()

			spec := filament.RunSpec{
				Tenant: "tenant", Run: "run", PipelineID: "pipe", PipelineVersionID: "v1", CheckpointRoute: "route",
				Source: filament.Ref{Connector: "test"}, Sink: filament.Ref{Connector: "test-sink"},
				Resources: []string{"users"}, Resync: []string{"users"},
				IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
				CursorConfigs:  map[string]filament.ResourceCursorConfig{"users": {Field: "updated_at"}},
			}
			if tc.openErr != nil {
				spec.Resources = append(spec.Resources, "orders")
				spec.IngestionTypes["orders"] = filament.IngestionFullUpsert
			}
			key, _ := spec.ResourceCheckpointKey("users")
			saved := filament.NewCheckpoint("users").Set("position", "saved")
			if err := store.SaveResourceCheckpoint(ctx, spec.Tenant, filament.ResourceCheckpointState{Key: key, Run: tc.owner, Checkpoint: saved}); err != nil {
				t.Fatal(err)
			}

			source := &incrementalTestSource{}
			sources, sinks := registry.NewSources(), registry.NewSinks()
			sources.Register("test", func() filament.Source { return source })
			sinks.Register("test-sink", func() filament.Sink { return &resyncTestSink{openErr: tc.openErr} })
			deps := Deps{Bus: bus, DataStore: store, Sources: sources, Sinks: sinks}
			if err := RunOne(ctx, deps, spec); err != nil {
				t.Fatal(err)
			}
			if tc.wantRead {
				waitForFact(t, facts, events.RunCompleted.Name())
			} else {
				assertStartedResourcesFailed(t, facts, spec.Resources, `open sink "test-sink": sink unavailable`)
			}
			if got := source.previous != nil; got != tc.wantRead {
				t.Fatalf("planned a read = %v, want %v", got, tc.wantRead)
			}
			if got := source.previous["users"] != nil; got != tc.wantResume {
				t.Fatalf("planned from previous checkpoint = %v, want %v", got, tc.wantResume)
			}
			state, err := store.LoadResourceCheckpoint(ctx, spec.Tenant, key)
			if err != nil {
				t.Fatal(err)
			}
			if got := state.Checkpoint.String("position"); got != tc.wantSaved {
				t.Fatalf("stored checkpoint position = %q, want %q", got, tc.wantSaved)
			}
		})
	}
}

type resyncCheckpointErrorStore struct{ filament.DataStore }

func (resyncCheckpointErrorStore) LoadResourceCheckpoint(context.Context, filament.TenantID, filament.ResourceCheckpointKey) (filament.ResourceCheckpointState, error) {
	return filament.ResourceCheckpointState{}, errors.New("checkpoint store unavailable")
}

func TestRunOneResyncCheckpointErrorFailsStartedResources(t *testing.T) {
	store := sqlite.NewMemory()
	defer func() { _ = store.Close() }()
	bus := inproc.New()
	defer func() { _ = bus.Close() }()
	facts, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = facts.Close() }()

	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("test", func() filament.Source { return &incrementalTestSource{} })
	sinks.Register("test-sink", func() filament.Sink { return &incrementalTestSink{} })
	spec := filament.RunSpec{
		Tenant: "tenant", Run: "run", PipelineID: "pipe", PipelineVersionID: "v1", CheckpointRoute: "route",
		Source: filament.Ref{Connector: "test"}, Sink: filament.Ref{Connector: "test-sink"},
		Resources: []string{"users", "orders"}, Resync: []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert, "orders": filament.IngestionFullUpsert},
		CursorConfigs:  map[string]filament.ResourceCursorConfig{"users": {Field: "updated_at"}},
	}
	deps := Deps{Bus: bus, DataStore: resyncCheckpointErrorStore{DataStore: store}, Sources: sources, Sinks: sinks}
	if err := RunOne(t.Context(), deps, spec); err != nil {
		t.Fatal(err)
	}

	assertStartedResourcesFailed(t, facts, spec.Resources, "load resync checkpoint")
}

func assertStartedResourcesFailed(t *testing.T, facts eventbus.Subscription, resources []string, wantError string) {
	t.Helper()

	var started, failed []string
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-facts.C():
			fact, err := events.Decode(msg)
			_ = msg.Ack()
			if err != nil {
				t.Fatal(err)
			}
			switch data := fact.Data.(type) {
			case events.ResourceStartedEvent:
				started = append(started, fact.Resource)
			case events.ResourceFailedEvent:
				failed = append(failed, fact.Resource)
			case events.RunFailedEvent:
				if !strings.Contains(data.Error, wantError) {
					t.Fatalf("run failed with %q, want error containing %q", data.Error, wantError)
				}
				if !slices.Equal(started, resources) || !slices.Equal(failed, started) {
					t.Fatalf("started resources = %v, failed resources = %v, want both %v", started, failed, resources)
				}
				return
			}
		case <-deadline:
			t.Fatal("no run failure fact published")
		}
	}
}

func TestResolveIngestionPlanCarriesCursorVersionToWritePolicy(t *testing.T) {
	plan, err := filament.ResolveIngestionPlan(context.Background(), &incrementalTestSource{}, &incrementalTestSink{}, filament.RunSpec{
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
		CursorConfigs:  map[string]filament.ResourceCursorConfig{"users": {Field: "updated_at"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	policy := plan.WritePolicies["users"]
	if policy.Version.Strategy != filament.VersionCursor || policy.Version.Field != "updated_at" {
		t.Fatalf("version policy = %#v", policy.Version)
	}
}

func TestResolveIngestionPlanUsesInsertOrderForSnapshotUpsert(t *testing.T) {
	plan, err := filament.ResolveIngestionPlan(context.Background(), &incrementalTestSource{}, &incrementalTestSink{}, filament.RunSpec{
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionFullUpsert},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.WritePolicies["users"].Version.Strategy; got != filament.VersionInsertOrder {
		t.Fatalf("version strategy = %q, want %q", got, filament.VersionInsertOrder)
	}
}

func TestIncrementalAppendFailureIsNotResumable(t *testing.T) {
	spec := filament.RunSpec{
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalAppend},
	}
	plan := filament.IngestionPlan{WritePolicies: map[string]filament.WritePolicy{
		"users": filament.WritePolicyForIngestion(filament.IngestionIncrementalAppend),
	}}
	if isResumableRun(spec, plan) {
		t.Fatal("incremental append must abort instead of resuming into preserved append data")
	}

	spec.IngestionTypes["users"] = filament.IngestionIncrementalUpsert
	plan.WritePolicies["users"] = filament.WritePolicyForIngestion(filament.IngestionIncrementalUpsert)
	if !isResumableRun(spec, plan) {
		t.Fatal("incremental upsert should remain resumable")
	}

	policy := plan.WritePolicies["users"]
	policy.Checkpoint = filament.CheckpointAfterCommit
	plan.WritePolicies["users"] = policy
	if isResumableRun(spec, plan) {
		t.Fatal("commit-gated progress must fail instead of resuming before commit")
	}
}

type replayTestSource struct {
	incrementalTestSource
	attempts map[string]filament.Checkpoint
}

func (s *replayTestSource) PlanIncrementalResume(_ context.Context, planned, attempts map[string]filament.Checkpoint) (map[string]filament.Checkpoint, error) {
	s.attempts = attempts
	for resource, cp := range attempts {
		planned[resource] = cp
	}
	return planned, nil
}

func TestIncrementalAttemptRestoreDoesNotPromoteJobs(t *testing.T) {
	ctx := t.Context()
	store := sqlite.NewMemory()
	for _, run := range []filament.RunID{"run-a", "run-b"} {
		if err := store.SaveRun(ctx, filament.RunState{Tenant: "tenant", Run: run}); err != nil {
			t.Fatal(err)
		}
	}
	spec := filament.RunSpec{
		Tenant: "tenant", Run: "run-a", PipelineID: "pipe", PipelineVersionID: "v1", CheckpointRoute: "route",
		Source: filament.Ref{Connector: "test"}, Resources: []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionIncrementalUpsert},
	}
	cp := func(value string) filament.Checkpoint {
		return checkpoint.KeysetCheckpoint{Mode: checkpoint.ModeIncremental, Cols: []string{"export_state"}, Meta: map[string]string{checkpoint.ReplayOnResume: "true"}, Shards: []checkpoint.KeysetShard{{Key: []string{value}}}}.ToCheckpoint("users")
	}
	key, _ := spec.ResourceCheckpointKey("users")
	if err := store.SaveResourceCheckpoint(ctx, spec.Tenant, filament.ResourceCheckpointState{Key: key, Run: "old", Checkpoint: cp("committed")}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCheckpoint(ctx, spec.Tenant, spec.Run, cp("active")); err != nil {
		t.Fatal(err)
	}
	src := &replayTestSource{}
	if _, err := resolveExtractor(ctx, store, src, spec, filament.IngestionPlan{}, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := checkpoint.ParseKeyset(src.attempts["users"])
	if got.Shards[0].Key[0] != "active" {
		t.Fatal("attempt not restored")
	}
	durable, err := store.LoadResourceCheckpoint(ctx, spec.Tenant, key)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = checkpoint.ParseKeyset(durable.Checkpoint)
	if got.Shards[0].Key[0] != "committed" {
		t.Fatal("attempt leaked into durable state")
	}
	spec.Run = "run-b"
	if _, err := resolveExtractor(ctx, store, src, spec, filament.IngestionPlan{}, nil); err != nil {
		t.Fatal(err)
	}
	if len(src.attempts) != 0 {
		t.Fatal("new run inherited failed run's jobs")
	}
	if _, err := resolveExtractor(ctx, store, &incrementalTestSource{}, spec, filament.IngestionPlan{}, nil); err == nil {
		t.Fatal("accepted replay state without resume contract")
	}
}

func (*incrementalTestSink) Begin(context.Context) error { return nil }
func (*incrementalTestSink) Close(context.Context) error { return nil }
