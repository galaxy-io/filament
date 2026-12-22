package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	"github.com/galaxy-io/filament"
	workerv1 "github.com/galaxy-io/filament/api/worker/v1"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/internal/convert"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

func (l local) PreviewSchema(ctx context.Context, p filament.SchemaProbe) ([]string, error) {
	if p.Resource == "" {
		return nil, fmt.Errorf("select a table to preview")
	}
	src, closeSource, err := l.configure(ctx, p.Source, p.SourceConfig)
	if err != nil {
		return nil, err
	}
	defer closeSource()
	provider, ok := src.(filament.SchemaProvider)
	if !ok {
		return nil, filament.ErrUnsupported
	}
	if len(p.Columns) > 0 {
		selector, ok := src.(filament.ColumnSelector)
		if !ok {
			return nil, filament.ErrUnsupported
		}
		if err := selector.SelectColumns(map[string][]string{p.Resource: p.Columns}); err != nil {
			return nil, err
		}
	}
	model, err := provider.Schema(ctx, p.Resource)
	if err != nil {
		return nil, err
	}
	source := filament.HistoryModel(model)
	model.Resource = p.Resource
	if p.AppendHistory {
		model = rowmodel.AsCDCAppendHistory(model)
	}
	model, err = rowmodel.WithAuditFields(model, p.CDC)
	if err != nil {
		return nil, err
	}
	return l.previewDestination(ctx, p, source, model)
}

func (l local) previewDestination(ctx context.Context, p filament.SchemaProbe, source, model rowmodel.Schema) ([]string, error) {
	snk, err := l.sink(p.Sink)
	if err != nil {
		return nil, err
	}
	inspector, ok := snk.(filament.SchemaInspector)
	if !ok {
		return nil, filament.ErrUnsupported
	}
	if err := inspector.OpenInspection(ctx, p.SinkConfig); err != nil {
		return nil, err
	}
	defer func() { _ = snk.Close(ctx) }()
	if p.Destination == "" {
		p.Destination = p.Resource
	}
	live, err := inspector.DestinationColumns(ctx, p.Destination)
	if err != nil {
		return nil, err
	}
	policy := inspector.SchemaPolicy()
	review := p.Review
	review.KeepLimits, review.RetainColumns = p.KeepLimits, p.RetainColumns
	plan := pipeline.Conformance{Reviews: map[string]schema.Review{p.Resource: review}, To: filament.TypeProfileOf(snk, snk.Spec().Types), SafeWiden: policy == schema.SafeWiden, Destinations: map[string]conform.Destination{p.Resource: live}}
	landed, err := plan.Landed(model)
	if err != nil {
		return nil, err
	}
	r := p.Revision
	if r == nil {
		r = &filament.SchemaRevision{}
	}
	landed.Resource = p.Destination
	*r = filament.SchemaRevision{Resource: p.Resource, Destination: p.Destination, Policy: string(policy), Inspected: true, Source: source, Before: filament.HistoryModel(live.Schema), Landed: filament.HistoryModel(landed), Outcome: "checked"}
	if policy == "" {
		if review.Required || len(review.KeepLimits)+len(review.RetainColumns) > 0 {
			return nil, fmt.Errorf("schema review requires a checked schema evolution policy")
		}
		return []string{"Schema checks are disabled. The connector will use its default table handling."}, nil
	}
	exists := len(live.Fields) > 0
	got, want, err := inspector.PreviewModels(ctx, p.Destination, landed, exists)
	if err != nil {
		return nil, err
	}
	if !exists {
		return []string{"Create table " + p.Destination}, nil
	}
	ctx = schema.WithReview(ctx, review, func(proposal schema.Proposal) { r.Proposals = append(r.Proposals, proposal) })
	_, diff, err := schema.PlanNamed(ctx, got, want, policy)
	if err != nil {
		if p.Revision == nil || !errors.Is(err, schema.ErrBlocked) {
			return nil, err
		}
		r.Outcome = "blocked"
		if schema.Rejected(err) {
			r.Outcome = "rejected"
		} else if schema.Pending(err) {
			r.Outcome = "pending approval"
		}
		return nil, nil
	}
	return previewActions(diff), nil
}

func previewActions(diff schema.Diff) []string {
	if len(diff.Changes) == 0 {
		return []string{"No structural changes planned"}
	}
	var actions []string
	for _, change := range diff.Changes {
		if change.Kind == schema.ChangeType {
			actions = append(actions, fmt.Sprintf("Widen %s from %s to %s", change.Field, change.Before.Native, change.After.Native))
		} else {
			actions = append(actions, fmt.Sprintf("Add nullable column %s (%s)", change.Field, change.After.Native))
		}
	}
	return actions
}

func (r *remote) PreviewSchema(ctx context.Context, p filament.SchemaProbe) ([]string, error) {
	ctx, cancel := deadline(ctx)
	defer cancel()
	src, err := convert.StructFromMap(p.SourceConfig.Raw())
	if err != nil {
		return nil, err
	}
	sink, err := convert.StructFromMap(p.SinkConfig.Raw())
	if err != nil {
		return nil, err
	}
	resp, err := r.client.PreviewSchema(ctx, connect.NewRequest(&workerv1.PreviewSchemaRequest{Source: p.Source, SourceConfig: src, Sink: p.Sink, SinkConfig: sink, Resource: p.Resource, Destination: p.Destination, Columns: p.Columns, KeepLimits: p.KeepLimits, RetainColumns: p.RetainColumns, Cdc: p.CDC, AppendHistory: p.AppendHistory, ColumnTypes: p.Review.ColumnTypes, ReviewSchema: p.Review.Required, ReviewScope: p.Review.Scope, ApprovedChanges: p.Review.Approved, RejectedChanges: p.Review.Rejected, InspectPlan: p.Revision != nil}))
	if err != nil {
		return nil, fromConnect(err)
	}
	if p.Revision != nil {
		if err := json.Unmarshal(resp.Msg.RevisionJson, p.Revision); err != nil {
			return nil, err
		}
	}
	return resp.Msg.Actions, nil
}

func (h handler) PreviewSchema(ctx context.Context, req *connect.Request[workerv1.PreviewSchemaRequest]) (*connect.Response[workerv1.PreviewSchemaResponse], error) {
	worker, ok := h.worker.(filament.SchemaPreviewWorker)
	if !ok {
		return nil, connectError(filament.ErrUnsupported)
	}
	m := req.Msg
	var revision *filament.SchemaRevision
	if m.InspectPlan {
		revision = &filament.SchemaRevision{}
	}
	actions, err := worker.PreviewSchema(ctx, filament.SchemaProbe{Source: m.Source, Sink: m.Sink, SourceConfig: filament.NewConfig(convert.StructMap(m.SourceConfig)), SinkConfig: filament.NewConfig(convert.StructMap(m.SinkConfig)), Resource: m.Resource, Destination: m.Destination, Columns: m.Columns, KeepLimits: m.KeepLimits, RetainColumns: m.RetainColumns, CDC: m.Cdc, AppendHistory: m.AppendHistory, Revision: revision, Review: schema.Review{ColumnTypes: m.ColumnTypes, Required: m.ReviewSchema, Scope: m.ReviewScope, Approved: m.ApprovedChanges, Rejected: m.RejectedChanges}})
	if err != nil {
		return nil, connectError(err)
	}
	out := &workerv1.PreviewSchemaResponse{Actions: actions}
	if revision != nil {
		out.RevisionJson, err = json.Marshal(revision)
		if err != nil {
			return nil, connectError(err)
		}
	}
	return connect.NewResponse(out), nil
}
