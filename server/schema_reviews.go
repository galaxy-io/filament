package server

import (
	"context"
	"errors"
	"slices"

	"github.com/galaxy-io/filament/internal/resolution"

	"connectrpc.com/connect"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

// CheckPipelineSchema inspects the current saved graph without submitting a run.
func (a *Server) CheckPipelineSchema(ctx context.Context, req *connect.Request[ingestionv1.CheckPipelineSchemaRequest]) (*connect.Response[ingestionv1.CheckPipelineSchemaResponse], error) {
	tenant, err := tenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if req.Msg.PipelineId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pipeline required"))
	}
	n, err := a.compiler.CheckSchema(ctx, a.bus, filament.SchemaCheckTarget{Tenant: tenant, PipelineID: req.Msg.PipelineId})
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&ingestionv1.CheckPipelineSchemaResponse{Checked: historySize(n)}), nil
}

func schemaRevisionProto(r filament.SchemaRevision) *ingestionv1.SchemaRevision {
	out := &ingestionv1.SchemaRevision{Resource: r.Resource, Destination: r.Destination, Outcome: r.Outcome, Policy: r.Policy, Changes: r.Changes, Inspected: r.Inspected, Source: historyColumns(r.Source), Landed: historyColumns(r.Landed), DestinationBefore: historyColumns(r.Before)}
	for _, p := range r.Proposals {
		out.Proposals = append(out.Proposals, &ingestionv1.SchemaProposal{Column: p.Column, Kind: p.Kind, Token: p.Token, Allowed: p.Allowed})
	}
	return out
}

// Only join decisions for the original route and connection pair. A newer
// pipeline version can reuse the same resource name on different endpoints.
func (a *Server) historyReviews(ctx context.Context, tenant filament.TenantID, req filament.RunRequest, revisions []filament.SchemaRevision) (map[string]filament.SchemaReview, error) {
	store, ok := a.store.(filament.SchemaReviewStore)
	if !ok || req.PipelineID == "" || req.CheckpointRoute == "" || !slices.ContainsFunc(revisions, func(r filament.SchemaRevision) bool {
		return r.Outcome == "pending approval" || r.Outcome == "rejected"
	}) {
		return nil, nil
	}
	rows, err := store.PipelineSchemaReviews(ctx, tenant, req.PipelineID, false)
	if err != nil {
		return nil, err
	}
	out := map[string]filament.SchemaReview{}
	for _, row := range rows {
		if row.Route == req.CheckpointRoute && row.SourceID == req.SourceConnectionID && row.SinkID == req.SinkConnectionID {
			out[row.Revision.Resource] = row
		}
	}
	return out, nil
}

func historyDecision(r filament.SchemaRevision, row filament.SchemaReview) string {
	if r.Outcome != "pending approval" && r.Outcome != "rejected" {
		return ""
	}
	var states []string
	for _, p := range row.Proposals {
		if p.Destination != r.Destination {
			continue
		}
		if r.Policy == "review" && p.Kind == "table" {
			if p.State == resolution.Rejected {
				return "ignored"
			}
			return p.State
		}
		if slices.ContainsFunc(r.Proposals, func(c schema.Proposal) bool { return c.Token == p.Token && c.Column == p.Column }) {
			states = append(states, p.State)
		}
	}
	for _, state := range []string{resolution.Pending, resolution.Blocked, resolution.Rejected, resolution.Approved, resolution.Applied, resolution.Superseded} {
		if slices.Contains(states, state) {
			return state
		}
	}
	return ""
}

// ListSchemaReviews scopes observations to the current graph's nodes and
// connections. Reusing a route with another database must not leak decisions.
func (a *Server) ListSchemaReviews(ctx context.Context, req *connect.Request[ingestionv1.ListSchemaReviewsRequest]) (*connect.Response[ingestionv1.ListSchemaReviewsResponse], error) {
	tenant, err := tenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	id := req.Msg.PipelineId
	if id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pipeline required"))
	}
	v, err := a.store.LoadPipelineVersion(ctx, tenant, id, 0)
	if errors.Is(err, filament.ErrNotFound) {
		return connect.NewResponse(&ingestionv1.ListSchemaReviewsResponse{}), nil
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	store, ok := a.store.(filament.SchemaReviewStore)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("schema review store unavailable"))
	}
	rows, err := store.PipelineSchemaReviews(ctx, tenant, id, req.Msg.PendingOnly)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	graph := resolution.Index(v.GetGraph())
	out := &ingestionv1.ListSchemaReviewsResponse{}
	if req.Msg.IncludeTransitions {
		history, ok := a.store.(filament.SchemaProposalStore)
		if !ok {
			return nil, connect.NewError(connect.CodeUnimplemented, errors.New("schema history unavailable"))
		}
		transitions, err := history.SchemaTransitions(ctx, tenant, id)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		out.Transitions = transitionProtos(transitions)
	}
	for _, row := range rows {
		edge := graph.Edge(row)
		if edge == nil || row.Revision.Outcome == "missing" {
			continue
		}
		if req.Msg.PendingOnly && len(row.Proposals) == 0 && !needsReview(edge, row.Revision) {
			continue
		}
		out.Reviews = append(out.Reviews, &ingestionv1.SchemaReview{FromNode: edge.FromNode, ToNode: edge.ToNode, RunId: row.RunID, CheckId: row.CheckID, Revision: schemaRevisionProto(row.Revision), Proposals: transitionProtos(row.Proposals)})
	}
	return connect.NewResponse(out), nil
}

func transitionProtos(items []filament.SchemaTransition) []*ingestionv1.SchemaTransition {
	out := make([]*ingestionv1.SchemaTransition, 0, len(items))
	for _, p := range items {
		out = append(out, &ingestionv1.SchemaTransition{ProposalId: p.ID, Route: p.Route, Resource: p.Resource, Destination: p.Destination, Column: p.Column, Kind: p.Kind, Token: p.Token, State: p.State, Actor: p.Actor, Version: p.Version, ChangedAt: p.ChangedAt, RunId: p.RunID, CheckId: p.CheckID})
	}
	return out
}

func needsReview(edge *ingestionv1.PipelineEdge, r filament.SchemaRevision) bool {
	if edge.Resource != r.Resource {
		return !slices.Contains(edge.IgnoredTables, r.Resource) && (r.Policy != "review" || edge.ReviewMatches)
	}
	if r.Policy == "review" || (edge.DestinationResource != "" && edge.DestinationResource != r.Destination) {
		return false
	}
	if len(r.Proposals) == 0 {
		return true
	}
	for _, p := range r.Proposals {
		if p.Kind == "drop_field" && slices.Contains(edge.RetainColumns, p.Column) && slices.ContainsFunc(r.Before.Fields, func(f rowmodel.Field) bool {
			return f.Name == p.Column && f.Nullable && !slices.Contains(r.Before.PrimaryKey, p.Column)
		}) {
			continue
		}
		if p.Kind == "add_field" && len(edgeColumns(edge, r.Resource)) > 0 && !slices.Contains(edgeColumns(edge, r.Resource), p.Column) {
			continue
		}
		if p.Allowed && (p.Kind == "type" && slices.Contains(edge.KeepLimits, p.Column) || edge.ApprovedChanges[p.Column] == p.Token || edge.RejectedChanges[p.Column] == p.Token) {
			continue
		}
		return true
	}
	return false
}
