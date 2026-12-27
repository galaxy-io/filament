package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/galaxy-io/filament/rowmodel"

	"connectrpc.com/connect"
	"github.com/galaxy-io/modules/identity"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/internal/modules/tracker"
	"github.com/galaxy-io/filament/module"
)

type loadRunErrorStore struct {
	filament.DataStore
	err error
}

// runTracker folds every fact on bus into store until the test ends, as the
// control plane's tracker does. Pause, resume, and cancel of a run that is not
// executing reach the store only through it.
func runTracker(t *testing.T, store filament.DataStore, bus eventbus.Bus) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	m := tracker.New()
	if err := m.Mount(ctx, module.Deps{DataStore: store, Bus: bus}); err != nil {
		t.Fatal(err)
	}
	fold := m.Subscriptions()[0].Handler
	sub, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for msg := range sub.C() {
			if err := fold(ctx, msg); err != nil && ctx.Err() == nil {
				t.Errorf("tracker fold: %v", err)
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = sub.Close()
		<-done
	})
}

func TestSignalRunPauseResumeAndCancelStateMachine(t *testing.T) {
	ctx := identity.WithTenant(context.Background(), "tenant-1")
	store := sqlite.NewMemory()
	bus := inproc.New()
	runTracker(t, store, bus)
	api := &Server{store: store, bus: bus}
	ended := time.Now()
	state := filament.RunState{
		Run: "run-1", Tenant: "tenant-1", Status: filament.RunRequested,
		StartedAt: time.Now().Add(-time.Minute), EndedAt: &ended, Records: 9, Bytes: 90,
		Resources: []filament.ResourceState{{
			Resource: "users", Status: filament.RunCompleted, Records: 9, Bytes: 90, Error: "old",
			Conformed: []filament.ConformedValues{
				{Column: "amount", Rule: "decimal.nan", Action: "null", Values: 2},
				{Column: "amount", Rule: "decimal.scale", Action: "round", Values: 5},
			},
		}},
	}
	if err := store.SaveRun(ctx, state); err != nil {
		t.Fatal(err)
	}
	got, err := api.GetRun(ctx, connect.NewRequest(&ingestionv1.GetRunRequest{RunId: "run-1"}))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := got.Msg.GetSnapshot()
	if snapshot.GetRun().GetAlteredValues() != 7 || len(snapshot.GetResources()) != 1 {
		t.Fatalf("run altered values = %d over %d resources, want 7 over 1", snapshot.GetRun().GetAlteredValues(), len(snapshot.GetResources()))
	}
	users := snapshot.GetResources()[0]
	if users.GetAlteredValues() != 7 || len(users.GetConformed()) != 2 || users.GetConformed()[1].GetRule() != "decimal.scale" || users.GetConformed()[1].GetValues() != 5 {
		t.Fatalf("resource conformance report = %+v", users)
	}

	signal := func(value ingestionv1.RunSignal) error {
		_, err := api.SignalRun(ctx, connect.NewRequest(&ingestionv1.SignalRunRequest{
			RunId: "run-1", Signal: value,
		}))
		return err
	}
	if err := signal(ingestionv1.RunSignal_RUN_SIGNAL_PAUSE); err != nil {
		t.Fatalf("pause requested run: %v", err)
	}
	paused, _ := store.LoadRun(ctx, "tenant-1", "run-1")
	if paused.Status != filament.RunPaused {
		t.Fatalf("status after pause = %v", paused.Status)
	}
	if err := signal(ingestionv1.RunSignal_RUN_SIGNAL_RESUME); err != nil {
		t.Fatalf("resume paused run: %v", err)
	}
	resumed, _ := store.LoadRun(ctx, "tenant-1", "run-1")
	if resumed.Status != filament.RunRequested || !resumed.StartedAt.IsZero() || resumed.EndedAt != nil || resumed.Records != 0 || resumed.Error != "" {
		t.Fatalf("resumed state was not reset: %#v", resumed)
	}
	if len(resumed.Resources) != 1 || resumed.Resources[0].Status != filament.RunRequested || resumed.Resources[0].Records != 0 || resumed.Resources[0].Error != "" {
		t.Fatalf("resumed resources were not reset: %#v", resumed.Resources)
	}
	if len(resumed.Resources[0].Conformed) != 0 {
		t.Fatalf("resumed resource kept the last attempt's conformance counts: %#v", resumed.Resources[0].Conformed)
	}
	if err := signal(ingestionv1.RunSignal_RUN_SIGNAL_CANCEL); err != nil {
		t.Fatalf("cancel requested run: %v", err)
	}
	canceled, _ := store.LoadRun(ctx, "tenant-1", "run-1")
	if canceled.Status != filament.RunCanceled {
		t.Fatalf("status after cancel = %v", canceled.Status)
	}
}

func TestSignalRunPublishesRunningWorkerCommands(t *testing.T) {
	ctx := identity.WithTenant(context.Background(), "tenant-1")
	store := sqlite.NewMemory()
	if err := store.SaveRun(ctx, filament.RunState{Run: "run-1", Tenant: "tenant-1", Status: filament.RunRunning}); err != nil {
		t.Fatal(err)
	}
	bus := inproc.New()
	sub, err := bus.Subscribe("ingestion.v1.run.tenant-1.run-1.*", eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	api := &Server{store: store, bus: bus}
	setStatus := func(status filament.RunStatus) error {
		state, err := store.LoadRun(ctx, "tenant-1", "run-1")
		if err != nil {
			return err
		}
		state.Status = status
		return store.SaveRun(ctx, state)
	}
	for _, test := range []struct {
		signal ingestionv1.RunSignal
		want   string
		ack    func() error
	}{
		{ingestionv1.RunSignal_RUN_SIGNAL_PAUSE, "run.pause_requested", func() error {
			if err := setStatus(filament.RunPaused); err != nil {
				return err
			}
			return events.Emit(ctx, bus, events.RunPaused, events.Envelope{
				Tenant: "tenant-1", Run: "run-1", At: time.Now(),
			}, events.RunPausedEvent{})
		}},
		{ingestionv1.RunSignal_RUN_SIGNAL_CANCEL, "run.cancel_requested", func() error {
			if err := setStatus(filament.RunCanceled); err != nil {
				return err
			}
			return events.Emit(ctx, bus, events.RunCanceled, events.Envelope{
				Tenant: "tenant-1", Run: "run-1", At: time.Now(),
			}, events.RunCanceledEvent{})
		}},
	} {
		if err := setStatus(filament.RunRunning); err != nil {
			t.Fatal(err)
		}
		errCh := make(chan error, 1)
		go func() {
			_, signalErr := api.SignalRun(ctx, connect.NewRequest(&ingestionv1.SignalRunRequest{RunId: "run-1", Signal: test.signal}))
			errCh <- signalErr
		}()
		deadline := time.After(time.Second)
		published := false
		for !published {
			select {
			case msg := <-sub.C():
				fact, decodeErr := events.Decode(msg)
				_ = msg.Ack()
				if decodeErr == nil && fact.Name == test.want {
					if err := test.ack(); err != nil {
						t.Fatal(err)
					}
					published = true
				}
			case <-deadline:
				t.Fatalf("signal %v did not publish %q", test.signal, test.want)
			}
		}
		if err := <-errCh; err != nil {
			t.Fatalf("signal %v: %v", test.signal, err)
		}
	}
	state, err := store.LoadRun(ctx, "tenant-1", "run-1")
	if err != nil || state.Status != filament.RunCanceled {
		t.Fatalf("worker acknowledgement was not persisted: %#v, %v", state, err)
	}
}

func TestSignalRunReportsWhenWorkerAlreadyFinished(t *testing.T) {
	ctx := identity.WithTenant(context.Background(), "tenant-1")
	store := sqlite.NewMemory()
	state := filament.RunState{Run: "run-1", Tenant: "tenant-1", Status: filament.RunRunning}
	if err := store.SaveRun(ctx, state); err != nil {
		t.Fatal(err)
	}
	bus := inproc.New()
	commands, err := bus.Subscribe(events.Subject(events.RunCancelRequested, state.Tenant, state.Run), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = commands.Close() }()
	api := &Server{store: store, bus: bus}
	errCh := make(chan error, 1)
	go func() {
		_, signalErr := api.SignalRun(ctx, connect.NewRequest(&ingestionv1.SignalRunRequest{
			RunId: "run-1", Signal: ingestionv1.RunSignal_RUN_SIGNAL_CANCEL,
		}))
		errCh <- signalErr
	}()
	select {
	case msg := <-commands.C():
		_ = msg.Ack()
	case <-time.After(time.Second):
		t.Fatal("cancel command was not published")
	}
	if err := events.Emit(ctx, bus, events.RunCompleted,
		events.Envelope{Tenant: state.Tenant, Run: state.Run, At: time.Now()}, events.RunCompletedEvent{}); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("signal error = %v, want failed precondition", err)
	}
}

func (s loadRunErrorStore) LoadRun(context.Context, filament.TenantID, filament.RunID) (filament.RunState, error) {
	return filament.RunState{}, s.err
}

func TestLoadRunSnapshotOnlySuppressesNotFound(t *testing.T) {
	t.Parallel()

	storeErr := errors.New("database unavailable")
	server := &Server{store: loadRunErrorStore{DataStore: sqlite.NewMemory(), err: storeErr}}
	if _, ok, err := server.loadRunSnapshot(context.Background(), "tenant-1", "run-1"); ok || !errors.Is(err, storeErr) {
		t.Fatalf("loadRunSnapshot() = (_, %v, %v), want (_, false, store error)", ok, err)
	}

	server.store = loadRunErrorStore{DataStore: sqlite.NewMemory(), err: filament.ErrNotFound}
	if _, ok, err := server.loadRunSnapshot(context.Background(), "tenant-1", "run-1"); ok || err != nil {
		t.Fatalf("loadRunSnapshot() = (_, %v, %v), want (_, false, nil)", ok, err)
	}
}

func TestExecutionStatusBlocksOnlyUntilTheWorkerIsReaped(t *testing.T) {
	now := time.Now()
	ended := now.Add(-time.Minute)
	for _, tt := range []struct {
		name    string
		attempt filament.Attempt
		want    ingestionv1.ExecutionObservedState
	}{
		{name: "lost", attempt: filament.Attempt{Claimed: true, ExpiresAt: ended}, want: ingestionv1.ExecutionObservedState_EXECUTION_OBSERVED_STATE_BLOCKED},
		{name: "unproven", attempt: filament.Attempt{Claimed: true, ExpiresAt: ended, EndedAt: &ended, Termination: filament.AttemptUnproven}, want: ingestionv1.ExecutionObservedState_EXECUTION_OBSERVED_STATE_BLOCKED},
		{name: "reaped", attempt: filament.Attempt{Claimed: true, ExpiresAt: ended, EndedAt: &ended, Termination: filament.AttemptReaped, Reason: filament.AttemptReasonWorkerLost}, want: ingestionv1.ExecutionObservedState_EXECUTION_OBSERVED_STATE_RETRYING},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := executionStatusToProto(filament.StreamState{Desired: filament.StreamEnabled, Attempt: &tt.attempt}, now)
			if got.ObservedState != tt.want {
				t.Fatalf("observed %s, want %s", got.ObservedState, tt.want)
			}
			if tt.want == ingestionv1.ExecutionObservedState_EXECUTION_OBSERVED_STATE_RETRYING && got.Reason != filament.AttemptReasonWorkerLost {
				t.Fatalf("reason %q", got.Reason)
			}
		})
	}
}

type continuousSignalStore struct {
	*sqlite.Store
	noStreams
	streamState filament.StreamState
	changes     []filament.DesiredStateChange
}

func (s *continuousSignalStore) LoadStreamState(_ context.Context, req filament.StreamStateRequest) (filament.StreamState, error) {
	state := s.streamState
	state.Stream = req.Stream
	return state, nil
}

func (s *continuousSignalStore) SetDesiredState(_ context.Context, change filament.DesiredStateChange) error {
	s.changes = append(s.changes, change)
	s.streamState.Desired = change.Desired
	s.streamState.Revision++
	return nil
}

func (s *continuousSignalStore) StreamProgress(context.Context, filament.TenantID, filament.RunID) (int64, int64, time.Time, error) {
	return 0, 0, time.Time{}, nil
}

func TestSignalRunMapsCancelToStopForContinuousRuns(t *testing.T) {
	t.Parallel()

	ctx := identity.WithTenant(context.Background(), "tenant-1")
	streamRef := filament.StreamRef{ID: "stream-1", Generation: 1}
	store := &continuousSignalStore{
		Store: sqlite.NewMemory(),
		streamState: filament.StreamState{
			Run:      "run-cont-1",
			Revision: 4,
			Desired:  filament.StreamEnabled,
		},
	}
	runState := filament.RunState{
		Run:    "run-cont-1",
		Tenant: "tenant-1",
		Status: filament.RunRunning,
		Request: filament.RunRequest{
			Tenant:            "tenant-1",
			PipelineID:        "pipe-1",
			CheckpointRoute:   "route-1",
			ReplicationStream: &streamRef,
			Options:           filament.RunOptions{Execution: filament.ExecutionContinuous},
		},
	}
	if err := store.SaveRun(ctx, runState); err != nil {
		t.Fatal(err)
	}

	api := &Server{store: store}
	resp, err := api.SignalRun(ctx, connect.NewRequest(&ingestionv1.SignalRunRequest{
		RunId:  "run-cont-1",
		Signal: ingestionv1.RunSignal_RUN_SIGNAL_CANCEL,
	}))
	if err != nil {
		t.Fatalf("SignalRun(CANCEL) on continuous run: %v", err)
	}
	if len(store.changes) != 1 || store.changes[0].Desired != filament.StreamStopped {
		t.Fatalf("desired state changes = %#v, want single transition to StreamStopped", store.changes)
	}
	if got := resp.Msg.GetExecutionStatus().GetDesiredState(); got != ingestionv1.ExecutionDesiredState_EXECUTION_DESIRED_STATE_STOPPED {
		t.Fatalf("execution desired state = %v, want STOPPED", got)
	}
}

func TestHistoryColumnResolution(t *testing.T) {
	cols := historyColumns(rowmodel.Schema{Fields: []rowmodel.Field{{Name: "ts", Logical: rowmodel.LogicalTimestamp, Resolution: 1000}}})
	if cols[0].ResolutionMicros != 1000 {
		t.Fatal(cols)
	}
}
