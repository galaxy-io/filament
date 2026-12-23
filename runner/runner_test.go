package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
)

type commitTestSource struct{ incrementalTestSource }

func (*commitTestSource) PlanResume(context.Context, []string, map[string]filament.Checkpoint) (map[string]filament.Checkpoint, error) {
	return nil, nil
}

// commitFailSink completes every write, then fails Commit, recording Abort calls.
type commitFailSink struct {
	incrementalTestSink
	aborts         atomic.Int32
	begins, closes atomic.Int32
}

func (s *commitFailSink) Commit(context.Context) error { return errors.New("commit boom") }
func (s *commitFailSink) Abort(context.Context) error  { s.aborts.Add(1); return nil }

type controlledTestSource struct {
	commitTestSource
	started          chan struct{}
	finishExtraction bool
}

func (s *controlledTestSource) wait(ctx context.Context) error {
	close(s.started)
	if s.finishExtraction {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (s *controlledTestSource) Extract(ctx context.Context, _ filament.RecordSink, _ filament.ExtractOpts) error {
	return s.wait(ctx)
}

func (s *controlledTestSource) ExtractFrom(
	ctx context.Context,
	_ filament.RecordSink,
	_ filament.ExtractOpts,
	_ map[string]filament.Checkpoint,
) error {
	return s.wait(ctx)
}

type controlledTestSink struct {
	late     map[string]error
	draining chan struct{}
	incrementalTestSink
	commits atomic.Int32
	aborts  atomic.Int32
}

func (*controlledTestSink) IsolatesResources() bool                     { return true }
func (*controlledTestSink) AbortResource(context.Context, string) error { return nil }
func (s *controlledTestSink) DrainResourceWrites(ctx context.Context) (map[string]error, error) {
	if s.draining != nil {
		close(s.draining)
		<-ctx.Done()
	}
	return s.late, ctx.Err()
}

func (s *controlledTestSink) Commit(context.Context) error { s.commits.Add(1); return nil }
func (s *controlledTestSink) Abort(context.Context) error  { s.aborts.Add(1); return nil }

type progressLoadErrorStore struct {
	filament.DataStore
}

func (progressLoadErrorStore) LoadRun(context.Context, filament.TenantID, filament.RunID) (filament.RunState, error) {
	return filament.RunState{}, errors.New("database unavailable")
}

type publishErrorBus struct{ eventbus.Bus }

func (publishErrorBus) Publish(context.Context, string, any) error {
	return errors.New("broker unavailable")
}

func TestRunOneDoesNotExecuteWithoutPublishedStart(t *testing.T) {
	base := inproc.New()
	defer func() { _ = base.Close() }()
	store := sqlite.NewMemory()
	state := filament.RunState{Run: "r1", Tenant: "t1", Status: filament.RunRequested}
	if err := store.SaveRun(context.Background(), state); err != nil {
		t.Fatal(err)
	}

	err := RunOne(context.Background(), Deps{
		Bus: publishErrorBus{Bus: base}, DataStore: store,
	}, filament.RunSpec{Tenant: state.Tenant, Run: state.Run})
	if err == nil || !strings.Contains(err.Error(), "publish run.started") {
		t.Fatalf("RunOne error = %v, want run.started publication failure", err)
	}
	got, err := store.LoadRun(context.Background(), state.Tenant, state.Run)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != filament.RunRequested {
		t.Fatalf("status = %v, want Requested", got.Status)
	}
}

// publishFailOnceBus fails the first publish only, the shape of a transient
// broker fault at worker start.
type publishFailOnceBus struct {
	eventbus.Bus
	failed atomic.Bool
}

func (b *publishFailOnceBus) Publish(ctx context.Context, subject string, payload any) error {
	if b.failed.CompareAndSwap(false, true) {
		return errors.New("broker unavailable")
	}
	return b.Bus.Publish(ctx, subject, payload)
}

func TestRunOneRetriesAfterTransientStartPublishFailure(t *testing.T) {
	base := inproc.New()
	defer func() { _ = base.Close() }()
	facts, err := base.Subscribe(events.AllPattern(), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = facts.Close() }()
	completed := make(chan struct{}, 1)
	obituary := make(chan string, 1)
	go func() {
		for msg := range facts.C() {
			f, decodeErr := events.Decode(msg)
			_ = msg.Ack()
			if decodeErr != nil {
				continue
			}
			switch d := f.Data.(type) {
			case events.RunCompletedEvent:
				completed <- struct{}{}
			case events.RunFailedEvent:
				obituary <- d.Error
			}
		}
	}()

	sources := registry.NewSources()
	sources.Register("test", func() filament.Source { return &commitTestSource{} })
	sinks := registry.NewSinks()
	sinks.Register("test-sink", func() filament.Sink { return &controlledTestSink{} })
	store := sqlite.NewMemory()
	state := filament.RunState{Run: "r1", Tenant: "t1", Status: filament.RunRequested}
	if err := store.SaveRun(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	deps := Deps{Bus: &publishFailOnceBus{Bus: base}, DataStore: store, Sources: sources, Sinks: sinks}
	spec := filament.RunSpec{
		Tenant: state.Tenant, Run: state.Run,
		Source: filament.Ref{Connector: "test"}, Sink: filament.Ref{Connector: "test-sink"},
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionFullUpsert},
	}

	err = RunOne(context.Background(), deps, spec)
	if err == nil || !strings.Contains(err.Error(), "publish run.started") {
		t.Fatalf("first RunOne error = %v, want run.started publication failure", err)
	}
	select {
	case msg := <-obituary:
		t.Fatalf("admission failure published run.failed %q; the retry could never execute", msg)
	case <-time.After(100 * time.Millisecond):
	}
	if got, _ := store.LoadRun(context.Background(), state.Tenant, state.Run); got.Status != filament.RunRequested {
		t.Fatalf("status after failed admission = %v, want Requested", got.Status)
	}

	if err := RunOne(context.Background(), deps, spec); err != nil {
		t.Fatalf("retry RunOne error = %v", err)
	}
	select {
	case <-completed:
	case <-time.After(5 * time.Second):
		t.Fatal("retry did not publish run.completed")
	}
}

func TestRunOneFailsWhenProgressCannotBeRestored(t *testing.T) {
	bus := inproc.New()
	facts, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = facts.Close() }()
	RunOne(context.Background(), Deps{
		Bus: bus, DataStore: progressLoadErrorStore{DataStore: sqlite.NewMemory()},
	}, filament.RunSpec{Tenant: "tenant", Run: "run"})
	waitForFact(t, facts, events.RunFailed.Name())
}

func TestRunOneCommitFailureAborts(t *testing.T) {
	bus := inproc.New()
	facts, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = facts.Close() }()

	failed := make(chan string, 1)
	resourceFailed := make(chan string, 1)
	go func() {
		for msg := range facts.C() {
			f, decodeErr := events.Decode(msg)
			_ = msg.Ack()
			if decodeErr != nil {
				continue
			}
			if d, ok := f.Data.(events.RunFailedEvent); ok {
				failed <- d.Error
				return
			}
			if d, ok := f.Data.(events.ResourceFailedEvent); ok && f.Resource == "users" {
				resourceFailed <- d.Error
			}
		}
	}()

	sink := &commitFailSink{}
	sources := registry.NewSources()
	sources.Register("test", func() filament.Source { return &commitTestSource{} })
	sinks := registry.NewSinks()
	sinks.Register("test-sink", func() filament.Sink { return sink })

	RunOne(context.Background(), Deps{
		Bus:       bus,
		DataStore: sqlite.NewMemory(),
		Sources:   sources,
		Sinks:     sinks,
	}, filament.RunSpec{
		Tenant:         "t1",
		Run:            "r1",
		Source:         filament.Ref{Connector: "test"},
		Sink:           filament.Ref{Connector: "test-sink"},
		Resources:      []string{"users"},
		IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionFullUpsert},
	})

	select {
	case msg := <-failed:
		if !strings.Contains(msg, "commit") {
			t.Fatalf("run.failed error = %q, want commit failure", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no run.failed fact published")
	}
	select {
	case msg := <-resourceFailed:
		if !strings.Contains(msg, "commit") {
			t.Fatalf("resource.failed error = %q, want commit failure", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no resource.failed fact published")
	}
	if sink.begins.Load() != 1 || sink.closes.Load() != 1 {
		t.Fatalf("begin=%d close=%d", sink.begins.Load(), sink.closes.Load())
	}
	if got := sink.aborts.Load(); got != 1 {
		t.Fatalf("Abort calls = %d, want 1", got)
	}
}

func TestRunOneCooperativeControl(t *testing.T) {
	tests := []struct {
		name        string
		late        bool
		cancelDrain bool
		healthy     bool
		firstSignal controlSignal
		ingestion   filament.IngestionType
		terminal    string
		wantCommits int32
		wantAborts  int32
	}{
		{
			name: "cancel interrupts a normal drain", firstSignal: controlNone, cancelDrain: true, ingestion: filament.IngestionFullUpsert, terminal: events.RunCanceled.Name(), wantAborts: 1,
		},
		{
			name: "cancel interrupts a pause drain", firstSignal: controlPause, cancelDrain: true, ingestion: filament.IngestionFullUpsert, terminal: events.RunCanceled.Name(), wantAborts: 1,
		},
		{
			name: "pause loses every resource during drain", firstSignal: controlPause, late: true, ingestion: filament.IngestionFullUpsert, terminal: events.RunPartial.Name(),
		},
		{
			name: "pause commits surviving resource", firstSignal: controlPause, late: true, healthy: true, ingestion: filament.IngestionFullUpsert, terminal: events.RunPaused.Name(), wantCommits: 1,
		},
		{
			name: "pause checkpointed run commits drained progress", firstSignal: controlPause,
			ingestion: filament.IngestionFullUpsert, terminal: events.RunPaused.Name(), wantCommits: 1,
		},
		{
			name: "pause checkpoint-free run aborts partial output", firstSignal: controlPause,
			ingestion: filament.IngestionFullReplace, terminal: events.RunPaused.Name(), wantAborts: 1,
		},
		{
			name: "cancel aborts", firstSignal: controlCancel,
			ingestion: filament.IngestionFullUpsert, terminal: events.RunCanceled.Name(), wantAborts: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bus := inproc.New()
			facts, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = facts.Close() }()

			source := &controlledTestSource{started: make(chan struct{}), finishExtraction: tt.firstSignal == controlNone}
			sink := &controlledTestSink{}
			resources := []string{"users"}
			if tt.cancelDrain {
				sink.draining = make(chan struct{})
			}
			if tt.late {
				sink.late = map[string]error{"users": errors.New("late failure")}
			}
			if tt.healthy {
				resources = append(resources, "orders")
			}
			sources := registry.NewSources()
			sources.Register("test", func() filament.Source { return source })
			sinks := registry.NewSinks()
			sinks.Register("test-sink", func() filament.Sink { return sink })
			done := make(chan struct{})
			go func() {
				defer close(done)
				RunOne(t.Context(), Deps{
					Bus: bus, DataStore: sqlite.NewMemory(), Sources: sources, Sinks: sinks,
				}, filament.RunSpec{
					Tenant: "t1", Run: "r1", Source: filament.Ref{Connector: "test"}, Sink: filament.Ref{Connector: "test-sink"},
					Resources: resources, IngestionTypes: map[string]filament.IngestionType{"": tt.ingestion}, Options: filament.RunOptions{IsolateResourceFailures: tt.late || tt.cancelDrain},
				})
			}()

			select {
			case <-source.started:
			case <-time.After(5 * time.Second):
				t.Fatal("source did not start")
			}
			env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
			if tt.firstSignal == controlCancel {
				err = events.Emit(t.Context(), bus, events.RunCancelRequested, env, events.RunCancelRequestedEvent{})
			} else if tt.firstSignal == controlPause {
				err = events.Emit(context.Background(), bus, events.RunPauseRequested, env, events.RunPauseRequestedEvent{})
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.cancelDrain {
				select {
				case <-sink.draining:
				case <-time.After(5 * time.Second):
					t.Fatal("pause did not start drain")
				}
				if err := events.Emit(t.Context(), bus, events.RunCancelRequested, env, events.RunCancelRequestedEvent{}); err != nil {
					t.Fatal(err)
				}
			}
			waitForFact(t, facts, tt.terminal)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("controlled run did not stop")
			}
			if got := sink.commits.Load(); got != tt.wantCommits {
				t.Fatalf("Commit calls = %d, want %d", got, tt.wantCommits)
			}
			if got := sink.aborts.Load(); got != tt.wantAborts {
				t.Fatalf("Abort calls = %d, want %d", got, tt.wantAborts)
			}
		})
	}
}

func waitForFact(t *testing.T, sub eventbus.Subscription, name string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-sub.C():
			fact, err := events.Decode(msg)
			_ = msg.Ack()
			if err != nil {
				continue
			}
			if fact.Name == name {
				return
			}
			if _, failed := fact.Data.(events.RunFailedEvent); failed {
				t.Fatalf("run failed while waiting for %s: %#v", name, fact.Data)
			}
		case <-deadline:
			t.Fatalf("no %s fact published", name)
		}
	}
}

func TestSpecFromStateIdentifiesResumedWrite(t *testing.T) {
	requested := time.Date(2026, 12, 11, 9, 30, 0, 250_000_000, time.UTC)
	resumed := filament.RunState{Run: "run", Status: filament.RunRequested, Records: 6, RequestedAt: requested}
	id := SpecFromState(resumed).ResumeWriteID
	if _, err := uuid.Parse(string(id)); err != nil {
		t.Fatalf("resumed write ID %q: %v", id, err)
	}
	redelivered := resumed
	redelivered.RequestedAt = requested.In(time.FixedZone("IST", 5*60*60+30*60))
	if got := SpecFromState(redelivered).ResumeWriteID; got != id {
		t.Errorf("redelivered write ID = %q, want %q", got, id)
	}
	again := resumed
	again.RequestedAt = requested.Add(time.Millisecond)
	if got := SpecFromState(again).ResumeWriteID; got == "" || got == id {
		t.Errorf("next resume write ID = %q, want a new one after %q", got, id)
	}

	for name, state := range map[string]filament.RunState{
		"first dispatch":  {Run: "run", Status: filament.RunRequested, RequestedAt: requested},
		"partial attempt": {Run: "run", Status: filament.RunPartial, Records: 6, RequestedAt: requested},
	} {
		if got := SpecFromState(state).ResumeWriteID; got != "" {
			t.Errorf("%s write ID = %q, want none", name, got)
		}
	}
}

func TestEmitterSeedsResumedProgress(t *testing.T) {
	em := newEmitter(context.Background(), inproc.New(), nil, "tenant", "run")
	em.seedProgress(filament.RunState{
		Run: "run", Records: 125, Bytes: 500,
		Resources: []filament.ResourceState{{Resource: "users", Records: 125, Bytes: 500}},
	})
	if records, bytes := em.runTotals(); records != 125 || bytes != 500 {
		t.Fatalf("run totals = %d/%d, want 125/500", records, bytes)
	}
	if records, bytes := em.resourceTally("users"); records != 125 || bytes != 500 {
		t.Fatalf("resource totals = %d/%d, want 125/500", records, bytes)
	}
}

func TestSeedEmitterProgressIgnoresPartialAttemptCounters(t *testing.T) {
	store := sqlite.NewMemory()
	state := filament.RunState{Run: "run", Status: filament.RunPartial, Records: 125, Bytes: 500}
	if err := store.SaveRun(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	em := newEmitter(context.Background(), inproc.New(), nil, "tenant", "run")
	if err := seedEmitterProgress(context.Background(), store, state.Tenant, state.Run, em); err != nil {
		t.Fatal(err)
	}
	if records, bytes := em.runTotals(); records != 0 || bytes != 0 {
		t.Fatalf("partial totals = %d/%d, want 0/0", records, bytes)
	}
}

type planningFailSource struct{ incrementalTestSource }

var errMissingTable = errors.New("missing table")

func (*planningFailSource) IsolatesResourceFailures() bool { return true }
func (*planningFailSource) IsResourcePlanningError(err error) bool {
	return errors.Is(err, errMissingTable)
}

func (s *planningFailSource) Schema(ctx context.Context, name string) (filament.RecordSchema, error) {
	if name == "missing" {
		return filament.RecordSchema{}, errMissingTable
	}
	return s.incrementalTestSource.Schema(ctx, name)
}

type schemaFailSink struct {
	incrementalTestSink
}

func (*schemaFailSink) EnsureSchema(_ context.Context, resource string, _ filament.RecordSchema) error {
	if resource == "orders" {
		return errors.New("schema boom")
	}
	return nil
}

// A schema failure on one resource names that resource as the cause and marks
// the others aborted, instead of repeating the cause against every resource.
func TestRunOneSchemaFailureAttributesResource(t *testing.T) {
	bus := inproc.New()
	facts, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = facts.Close() }()

	failed := make(chan string, 1)
	resourceFailed := make(chan [2]string, 3)
	go func() {
		for msg := range facts.C() {
			f, decodeErr := events.Decode(msg)
			_ = msg.Ack()
			if decodeErr != nil {
				continue
			}
			if d, ok := f.Data.(events.RunFailedEvent); ok {
				failed <- d.Error
				return
			}
			if d, ok := f.Data.(events.ResourceFailedEvent); ok {
				resourceFailed <- [2]string{f.Resource, d.Error}
			}
		}
	}()

	sources := registry.NewSources()
	sources.Register("test", func() filament.Source { return &planningFailSource{} })
	sinks := registry.NewSinks()
	sinks.Register("test-sink", func() filament.Sink { return &schemaFailSink{} })

	RunOne(context.Background(), Deps{
		Bus:       bus,
		DataStore: sqlite.NewMemory(),
		Sources:   sources,
		Sinks:     sinks,
	}, filament.RunSpec{
		Tenant:         "t1",
		Run:            "r1",
		Source:         filament.Ref{Connector: "test"},
		Sink:           filament.Ref{Connector: "test-sink"},
		Resources:      []string{"users", "missing", "orders"},
		Options:        filament.RunOptions{IsolateResourceFailures: true},
		IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionFullUpsert},
	})

	select {
	case msg := <-failed:
		if !strings.Contains(msg, "ensure schema") || !strings.Contains(msg, "schema boom") {
			t.Fatalf("run.failed error = %q, want the schema failure", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no run.failed fact published")
	}
	got := map[string]string{}
	for range 3 {
		select {
		case pair := <-resourceFailed:
			got[pair[0]] = pair[1]
		case <-time.After(5 * time.Second):
			t.Fatalf("resource.failed facts = %v, want users, missing and orders", got)
		}
	}
	if !strings.Contains(got["missing"], errMissingTable.Error()) {
		t.Errorf("lost planning cause: %v", got)
	}
	if !strings.Contains(got["orders"], "schema boom") {
		t.Errorf("orders error = %q, want the cause", got["orders"])
	}
	if !strings.Contains(got["users"], `aborted: resource "orders" failed`) || strings.Contains(got["users"], "boom") {
		t.Errorf("users error = %q, want aborted on orders' account", got["users"])
	}
}

type mixedUpsertSource struct {
	commitTestSource
	resumeResources []string
}

func (s *mixedUpsertSource) Schema(_ context.Context, resource string) (filament.RecordSchema, error) {
	schema := filament.RecordSchema{Resource: resource, Fields: []filament.SchemaField{{Name: "id", Logical: filament.LogicalInt64}}}
	if resource == "keyed" {
		schema.PrimaryKey = []string{"id"}
	}
	return schema, nil
}

func (s *mixedUpsertSource) PlanResume(_ context.Context, resources []string, _ map[string]filament.Checkpoint) (map[string]filament.Checkpoint, error) {
	s.resumeResources = append([]string(nil), resources...)
	return nil, nil
}

func (s *mixedUpsertSource) ExtractFrom(ctx context.Context, sink filament.RecordSink, opts filament.ExtractOpts, _ map[string]filament.Checkpoint) error {
	for _, resource := range opts.Resources {
		schema, _ := s.Schema(ctx, resource)
		writer, err := sink.Builder(resource, 0, schema)
		if err != nil {
			return err
		}
		for range 2 {
			writer.Int64(1)
			if err := writer.EndRow(filament.RowMeta{}); err != nil {
				return err
			}
		}
	}
	return nil
}

type mixedUpsertSink struct {
	incrementalTestSink
	opened    filament.RunSpec
	policies  map[string]filament.WritePolicy
	committed bool
}

func (s *mixedUpsertSink) Open(_ context.Context, spec filament.RunSpec) error {
	s.opened = spec
	s.policies = map[string]filament.WritePolicy{}
	return nil
}

func (s *mixedUpsertSink) Apply(_ context.Context, batch *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	s.policies[batch.Resource] = opts.Policy
	return filament.WriteReceipt{Rows: batch.NumRows(), WriteCRC: batch.IntegrityCRC()}, nil
}
func (s *mixedUpsertSink) Commit(context.Context) error { s.committed = true; return nil }

func TestRunOneMixedUpsertUsesAppendForKeylessResource(t *testing.T) {
	bus := inproc.New()
	defer bus.Close()
	src, sink := &mixedUpsertSource{}, &mixedUpsertSink{}
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("test", func() filament.Source { return src })
	sinks.Register("test-sink", func() filament.Sink { return sink })
	err := RunOne(context.Background(), Deps{Bus: bus, DataStore: sqlite.NewMemory(), Sources: sources, Sinks: sinks}, filament.RunSpec{
		Tenant: "t1", Run: "mixed-upsert", Source: filament.Ref{Connector: "test"}, Sink: filament.Ref{Connector: "test-sink"},
		Resources: []string{"keyed", "keyless"}, IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionFullUpsert},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sink.committed {
		t.Fatal("mixed run did not commit")
	}
	if len(src.resumeResources) != 1 || src.resumeResources[0] != "keyed" {
		t.Fatalf("resume resources: %v", src.resumeResources)
	}
	for resource, mode := range map[string]filament.WriteMode{"keyed": filament.WriteUpsert, "keyless": filament.WriteAppend} {
		if sink.policies[resource].Capability.Mode != mode || sink.opened.WritePolicies[resource].Capability.Mode != mode {
			t.Fatalf("%s: opened=%+v applied=%+v", resource, sink.opened.WritePolicies[resource], sink.policies[resource])
		}
	}
	if sink.opened.IngestionTypes["keyless"] != filament.IngestionFullAppend {
		t.Fatal("sink received unresolved keyless ingestion type")
	}
}

func (s *commitFailSink) Begin(context.Context) error   { s.begins.Add(1); return nil }
func (s *commitFailSink) Close(context.Context) error   { s.closes.Add(1); return nil }
func (*controlledTestSink) Begin(context.Context) error { return nil }
func (*controlledTestSink) Close(context.Context) error { return nil }
func (*mixedUpsertSink) Begin(context.Context) error    { return nil }
func (*mixedUpsertSink) Close(context.Context) error    { return nil }

type blockingBeginSink struct {
	controlledTestSink
	started chan struct{}
}

func (s *blockingBeginSink) Begin(ctx context.Context) error {
	close(s.started)
	<-ctx.Done()
	return ctx.Err()
}

func TestControlDuringSinkBegin(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprint(stop), func(t *testing.T) {
			bus := inproc.New()
			facts, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
			if err != nil {
				t.Fatal(err)
			}
			defer facts.Close()
			sink := &blockingBeginSink{started: make(chan struct{})}
			sources := registry.NewSources()
			sources.Register("test", func() filament.Source { return &commitTestSource{} })
			sinks := registry.NewSinks()
			sinks.Register("test-sink", func() filament.Sink { return sink })
			done := make(chan struct{})
			go func() {
				defer close(done)
				RunOne(context.Background(), Deps{Bus: bus, DataStore: sqlite.NewMemory(), Sources: sources, Sinks: sinks}, filament.RunSpec{Tenant: "t1", Run: "r1", Source: filament.Ref{Connector: "test"}, Sink: filament.Ref{Connector: "test-sink"}, Resources: []string{"users"}, IngestionTypes: map[string]filament.IngestionType{"users": filament.IngestionFullAppend}})
			}()
			select {
			case <-sink.started:
			case <-time.After(5 * time.Second):
				t.Fatal("Begin not called")
			}
			env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
			want := events.RunPaused.Name()
			if stop {
				err = events.Emit(context.Background(), bus, events.RunCancelRequested, env, events.RunCancelRequestedEvent{})
				want = events.RunCanceled.Name()
			} else {
				err = events.Emit(context.Background(), bus, events.RunPauseRequested, env, events.RunPauseRequestedEvent{})
			}
			if err != nil {
				t.Fatal(err)
			}
			waitForFact(t, facts, want)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("run did not stop")
			}
		})
	}
}
