package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/galaxy-io/filament/rowmodel"

	"connectrpc.com/connect"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/events"
	runcommands "github.com/galaxy-io/filament/internal/runs"
)

// ListRuns returns runs matching the request's tenant, pipeline, version,
// statuses, and started_at window.
func (a *Server) ListRuns(ctx context.Context, req *connect.Request[ingestionv1.ListRunsRequest]) (*connect.Response[ingestionv1.ListRunsResponse], error) {
	tenant, err := tenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	options, err := listOptionsOf(req.Msg.GetPagination(), req.Msg.GetSearch(), req.Msg.GetSorting(), map[ingestionv1.SortBy]string{
		ingestionv1.SortBy_SORT_BY_NAME:       "name",
		ingestionv1.SortBy_SORT_BY_CREATED_AT: "created_at",
		ingestionv1.SortBy_SORT_BY_UPDATED_AT: "updated_at",
	}, "started_at", true)
	if err != nil {
		return nil, err
	}
	filter := filament.RunFilter{
		Tenant:            tenant,
		PipelineID:        req.Msg.GetPipelineId(),
		PipelineVersionID: req.Msg.PipelineVersionId,
		Status:            runStatusesFromProto(req.Msg.GetStatus()),
		Search:            options.Search,
		SortBy:            options.SortBy,
		SortDescending:    options.SortDescending,
		Limit:             options.Limit,
		Offset:            options.Offset,
	}
	if req.Msg.GetSinceMs() > 0 {
		filter.Since = time.UnixMilli(req.Msg.GetSinceMs())
	}
	if req.Msg.GetUntilMs() > 0 {
		filter.Until = time.UnixMilli(req.Msg.GetUntilMs())
	}
	states, total, err := a.store.ListRuns(ctx, filter)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	runs := make([]*ingestionv1.RunInfo, 0, len(states))
	for _, state := range states {
		info, err := a.runInfo(ctx, state)
		if err != nil {
			return nil, err
		}
		runs = append(runs, info)
	}
	return connect.NewResponse(&ingestionv1.ListRunsResponse{
		Runs:       runs,
		Pagination: paginationOf(req.Msg.GetPagination(), options, total),
	}), nil
}

// GetRun returns the run's state and per-resource progress.
func (a *Server) GetRun(ctx context.Context, req *connect.Request[ingestionv1.GetRunRequest]) (*connect.Response[ingestionv1.GetRunResponse], error) {
	tenant, err := tenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	state, err := a.store.LoadRun(ctx, tenant, filament.RunID(req.Msg.GetRunId()))
	if errors.Is(err, filament.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	resources := make([]*ingestionv1.RunResourceState, 0, len(state.Resources))
	for _, resource := range state.Resources {
		resources = append(resources, &ingestionv1.RunResourceState{
			ResourceName:  resource.Resource,
			Status:        runStatusToProto(resource.Status),
			Records:       resource.Records,
			Bytes:         resource.Bytes,
			Error:         resource.Error,
			AlteredValues: resource.AlteredValues(),
			Conformed:     conformedToProto(resource.Conformed),
		})
	}
	info, err := a.runInfo(ctx, state)
	if err != nil {
		return nil, err
	}
	snapshot := &ingestionv1.RunSnapshot{Run: info, Resources: resources}
	if store, ok := a.store.(filament.SchemaHistoryStore); ok && req.Msg.IncludeSchemaHistory {
		revisions, err := store.SchemaHistory(ctx, tenant, filament.RunID(req.Msg.RunId))
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		reviews, err := a.historyReviews(ctx, tenant, state.Request, revisions)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		for _, r := range revisions {
			revision := schemaRevisionProto(r)
			revision.ReviewState = historyDecision(r, reviews[r.Resource])
			snapshot.SchemaHistory = append(snapshot.SchemaHistory, revision)
		}
	}
	return connect.NewResponse(&ingestionv1.GetRunResponse{Snapshot: snapshot}), nil
}

func historySize(n int) int32 {
	if n < math.MinInt32 || n > math.MaxInt32 {
		return 0
	}
	return int32(n)
}

func historyColumns(model rowmodel.Schema) []*ingestionv1.SchemaColumn {
	cols := make([]*ingestionv1.SchemaColumn, 0, len(model.Fields))
	for _, f := range model.Fields {
		cols = append(cols, &ingestionv1.SchemaColumn{Name: f.Name, Type: string(f.Logical), Nullable: f.Nullable, PrimaryKey: slices.Contains(model.PrimaryKey, f.Name), Precision: historySize(f.Precision), Scale: historySize(f.Scale), Length: int64(f.Length), ResolutionMicros: historySize(f.Resolution)})
	}
	return cols
}

// SignalRun validates transport concerns and delegates lifecycle policy to the
// shared run command layer.
func (a *Server) SignalRun(ctx context.Context, req *connect.Request[ingestionv1.SignalRunRequest]) (*connect.Response[ingestionv1.SignalRunResponse], error) {
	if a.store == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("datastore is not configured"))
	}
	tenant, err := tenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if req.Msg.GetRunId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("run_id is required"))
	}
	run := filament.RunID(req.Msg.GetRunId())
	state, err := a.store.LoadRun(ctx, tenant, run)
	if errors.Is(err, filament.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if state.Request.Options.Execution.Normalize() == filament.ExecutionContinuous {
		return a.signalContinuous(ctx, state, req.Msg)
	}
	if req.Msg.GetSignal() == ingestionv1.RunSignal_RUN_SIGNAL_STOP || req.Msg.ExpectedRevision != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, filament.ErrContinuousDisabled)
	}
	if a.bus == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("event bus is not configured"))
	}
	// The tracker applies pause, resume and cancel through this capability.
	// Without it a command would never fold and the call would wait out its
	// deadline.
	if _, ok := a.store.(filament.RunTransitionStore); !ok {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("datastore does not support atomic run transitions"))
	}
	signal, err := runSignalFromProto(req.Msg.GetSignal())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	var ack eventbus.Subscription
	if state.Status == filament.RunRunning && (signal == filament.SignalPause || signal == filament.SignalCancel) {
		ack, err = a.bus.Subscribe(events.RunPattern(state.Tenant, state.Run), eventbus.SubOpts{})
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		defer func() { _ = ack.Close() }()
	}
	result, err := runcommands.Signal(ctx, a.bus, state, signal)
	if err != nil {
		return nil, signalRunError(err)
	}
	if result.WorkerAcknowledgement {
		if ack == nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("worker acknowledgement subscription is missing"))
		}
		if err := awaitWorkerAcknowledgement(ctx, ack, a.store, tenant, state.Run, signal); err != nil {
			return nil, signalRunError(err)
		}
	}
	return connect.NewResponse(&ingestionv1.SignalRunResponse{}), nil
}

func awaitWorkerAcknowledgement(
	ctx context.Context,
	sub eventbus.Subscription,
	store filament.DataStore,
	tenant filament.TenantID,
	run filament.RunID,
	signal filament.Signal,
) error {
	want := events.RunPaused.Name()
	wantStatus := filament.RunPaused
	if signal == filament.SignalCancel {
		want = events.RunCanceled.Name()
		wantStatus = filament.RunCanceled
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-sub.C():
			if !ok {
				return fmt.Errorf("%w: worker acknowledgement stream closed", runcommands.ErrSignalPublish)
			}
			fact, err := events.Decode(msg)
			_ = msg.Ack()
			if err != nil {
				continue
			}
			if fact.Name == want {
				return awaitRunStatus(ctx, store, tenant, run, wantStatus)
			}
			switch fact.Data.(type) {
			case events.RunCompletedEvent, events.RunFailedEvent, events.RunPartialEvent,
				events.RunPausedEvent, events.RunCanceledEvent:
				return fmt.Errorf("%w: worker finished with %s before %s", runcommands.ErrSignalTransition, fact.Name, want)
			}
		}
	}
}

func awaitRunStatus(ctx context.Context, store filament.DataStore, tenant filament.TenantID, run filament.RunID, want filament.RunStatus) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := store.LoadRun(ctx, tenant, run)
		if err != nil {
			return err
		}
		if state.Status == want {
			return nil
		}
		if runStatusTerminal(state.Status) {
			return fmt.Errorf("%w: run reached %v before %v", runcommands.ErrSignalTransition, state.Status, want)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func signalRunError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	case errors.Is(err, runcommands.ErrSignalTransition),
		errors.Is(err, filament.ErrVersionConflict):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, runcommands.ErrSignalPublish):
		return connect.NewError(connect.CodeUnavailable, err)
	default:
		return connect.NewError(connect.CodeInternal, err)
	}
}

// TailRun streams run progress facts to the client, optionally replaying
// events synthesized from the current snapshot before live facts.
func (a *Server) TailRun(ctx context.Context, req *connect.Request[ingestionv1.TailRunRequest], stream *connect.ServerStream[ingestionv1.TailRunResponse]) error {
	tenant, err := tenantFromContext(ctx)
	if err != nil {
		return err
	}
	if a.bus == nil {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("event bus is not configured"))
	}
	send := stream.Send
	run := filament.RunID(req.Msg.GetRunId())
	if run == "" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("run_id is required"))
	}
	sub, err := a.bus.Subscribe(events.RunPattern(tenant, run), eventbus.SubOpts{})
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	defer func() { _ = sub.Close() }()

	if req.Msg.GetShouldReplay() {
		terminal, err := a.replayRun(ctx, tenant, run, send)
		if err != nil {
			return connect.NewError(connect.CodeInternal, err)
		}
		if terminal {
			return nil
		}
	}
	return a.tailLive(ctx, tenant, run, sub, send)
}

// tailLive streams the run's facts until it reports the run's terminal
// outcome, as the tracker stores it.
func (a *Server) tailLive(
	ctx context.Context,
	tenant filament.TenantID,
	run filament.RunID,
	sub eventbus.Subscription,
	send func(*ingestionv1.TailRunResponse) error,
) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			state, ok, err := a.loadRunSnapshot(ctx, tenant, run)
			if err != nil {
				return connect.NewError(connect.CodeInternal, err)
			}
			if ok && runStatusTerminal(state.Status) {
				return send(tailResponse(runSnapshotEvent(state, true)))
			}
		case msg, ok := <-sub.C():
			if !ok {
				return nil
			}
			f, err := events.Decode(msg)
			_ = msg.Ack()
			if err != nil {
				continue
			}
			if f.Name == events.RunOutcomeRefused.Name() {
				// The tracker refused a late outcome, which may reach this
				// subscriber after the refusal, and stored the run failed.
				state, err := a.awaitTerminalPersisted(ctx, tenant, run)
				if err != nil {
					return err
				}
				return send(tailResponse(runSnapshotEvent(state, false)))
			}
			if want, terminal := terminalFactRunStatus(f.Data); terminal {
				// The client acts on the terminal event the moment it arrives,
				// so it must not leave before the tracker has persisted it.
				state, err := a.awaitTerminalPersisted(ctx, tenant, run)
				if err != nil {
					return err
				}
				if state.Status != want && commitOutcome(f.Data) {
					return a.tailLateOutcome(ctx, f, msg.Seq(), want, sub, send)
				}
				if unprovenReap(f.Data) {
					// The tracker skips a reap that reaches a run its worker
					// already ended, so the run keeps the stored outcome.
					return send(tailResponse(runSnapshotEvent(state, false)))
				}
				return send(tailResponse(eventToProto(f, false)))
			}
			if err := send(tailResponse(eventToProto(f, false))); err != nil {
				return err
			}
		}
	}
}

func (a *Server) awaitTerminalPersisted(ctx context.Context, tenant filament.TenantID, run filament.RunID) (filament.RunState, error) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, ok, err := a.loadRunSnapshot(ctx, tenant, run)
		if err != nil {
			return filament.RunState{}, connect.NewError(connect.CodeInternal, err)
		}
		if ok && runStatusTerminal(state.Status) {
			return state, nil
		}
		select {
		case <-ctx.Done():
			return state, nil
		case <-ticker.C:
		}
	}
}

// tailLateOutcome answers a completion or committed pause that reached a run
// already stored with another outcome, as a reaped run's own outcome does. The
// tracker either stores the requested status or records the refused message's
// sequence alongside the failed status. The stored decision is sufficient
// even when delivery of run.outcome_refused fails.
func (a *Server) tailLateOutcome(
	ctx context.Context,
	outcome events.Fact,
	seq uint64,
	want filament.RunStatus,
	sub eventbus.Subscription,
	send func(*ingestionv1.TailRunResponse) error,
) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	messages := sub.C()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			state, ok, err := a.loadRunSnapshot(ctx, outcome.Tenant, outcome.Run)
			if err != nil {
				return connect.NewError(connect.CodeInternal, err)
			}
			if ok && state.Status == want {
				return send(tailResponse(eventToProto(outcome, false)))
			}
			if ok && state.Status == filament.RunFailed && seq != 0 && state.RefusedOutcomeSeq == seq {
				return send(tailResponse(runSnapshotEvent(state, false)))
			}
		case msg, ok := <-messages:
			if !ok {
				messages = nil
				continue
			}
			f, err := events.Decode(msg)
			_ = msg.Ack()
			refusal, refused := f.Data.(events.RunOutcomeRefusedEvent)
			if err != nil || !refused || refusal.Outcome != outcome.Name || f.Seq != outcome.Seq || !f.At.Equal(outcome.At) {
				continue
			}
			// An older tracker announces its decision on the bus without a stored sequence.
			state, ok, err := a.loadRunSnapshot(ctx, outcome.Tenant, outcome.Run)
			if err != nil {
				return connect.NewError(connect.CodeInternal, err)
			}
			if ok && state.Status == filament.RunFailed && (state.RefusedOutcomeSeq == 0 || state.RefusedOutcomeSeq == seq) {
				return send(tailResponse(runSnapshotEvent(state, false)))
			}
		}
	}
}

// commitOutcome reports whether a terminal fact commits a position, which the
// tracker refuses on a retired replication stream.
func commitOutcome(data any) bool {
	switch d := data.(type) {
	case events.RunCompletedEvent:
		return true
	case events.RunPausedEvent:
		return d.Committed
	}
	return false
}

// unprovenReap reports whether a terminal fact is the reaper's failure of a run
// whose worker no dispatcher could prove stopped.
func unprovenReap(data any) bool {
	d, ok := data.(events.RunFailedEvent)
	return ok && d.Unproven
}

// terminalFactRunStatus is the status a terminal fact reports.
func terminalFactRunStatus(data any) (filament.RunStatus, bool) {
	switch data.(type) {
	case events.RunCompletedEvent:
		return filament.RunCompleted, true
	case events.RunFailedEvent:
		return filament.RunFailed, true
	case events.RunPausedEvent:
		return filament.RunPaused, true
	case events.RunCanceledEvent:
		return filament.RunCanceled, true
	case events.RunPartialEvent:
		return filament.RunPartial, true
	default:
		return 0, false
	}
}

func (a *Server) replayRun(ctx context.Context, tenant filament.TenantID, run filament.RunID, send func(*ingestionv1.TailRunResponse) error) (bool, error) {
	state, ok, err := a.loadRunSnapshot(ctx, tenant, run)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	for _, resource := range state.Resources {
		if err := send(tailResponse(&ingestionv1.RunEvent{
			EventType: runStatusEventType(resource.Status),
			CreatedAt: snapshotTime(state),
			TenantId:  string(state.Tenant),
			RunId:     string(state.Run),
			Resource:  resource.Resource,
			Fields: &ingestionv1.RunEventFields{
				Records: resource.Records,
				Bytes:   resource.Bytes,
				Error:   resource.Error,
			},
			IsReplay: true,
		})); err != nil {
			return false, err
		}
	}
	if runStatusTerminal(state.Status) {
		return true, send(tailResponse(runSnapshotEvent(state, true)))
	}
	return false, nil
}

func (a *Server) loadRunSnapshot(ctx context.Context, tenant filament.TenantID, run filament.RunID) (filament.RunState, bool, error) {
	state, err := a.store.LoadRun(ctx, tenant, run)
	if err != nil {
		if errors.Is(err, filament.ErrNotFound) {
			return filament.RunState{}, false, nil
		}
		return filament.RunState{}, false, err
	}
	return state, true, nil
}
