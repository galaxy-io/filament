package compile

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/internal/resolution"
	"github.com/galaxy-io/filament/runner"
)

// CheckSchema shares route expansion with admission, stopping before stream
// provisioning, extraction, destination creation or checkpoint handling.
func (c *Compiler) CheckSchema(ctx context.Context, bus eventbus.Bus, target filament.SchemaCheckTarget) (int, error) {
	worker, ok := c.Worker.(filament.SchemaPreviewWorker)
	if !ok || bus == nil {
		return 0, filament.ErrUnsupported
	}
	tenant, id := target.Tenant, target.PipelineID
	_, version, mode, err := c.loadRunnable(ctx, tenant, id, "")
	if err != nil {
		return 0, err
	}
	if target.VersionID != "" && target.VersionID != version.Id {
		return 0, ErrPrecondition
	}
	graph := version.GetGraph()
	nodes, connections, err := c.loadGraphConnections(ctx, tenant, graph)
	if err != nil {
		return 0, err
	}
	var groups []*routeGroup
	if mode == filament.ExecutionContinuous {
		groups, err = c.continuousGroups(ctx, tenant, graph, nodes, connections)
	} else {
		groups, err = c.boundedGroups(ctx, tenant, graph.GetEdges(), nodes, connections, nil)
	}
	if err != nil {
		return 0, err
	}
	var pending []filament.SchemaReview
	if store, ok := c.Store.(filament.SchemaReviewStore); ok {
		pending, err = store.PipelineSchemaReviews(ctx, tenant, id, true)
		if err != nil {
			return 0, err
		}
	}
	routes := resolution.Index(graph)
	checkID := uuid.NewString()
	var checks []filament.SchemaCheck
	for _, group := range groups {
		rows, err := c.inspectRoute(ctx, worker, tenant, id, group, connections)
		if err != nil {
			return 0, err
		}
		rows = closeMissingMatches(routes, group.key, rows, pending)
		for _, r := range rows {
			checks = append(checks, filament.SchemaCheck{PipelineID: id, VersionID: version.Id, Review: filament.SchemaReview{Route: group.key, SourceID: group.source.ConnectionId, SinkID: group.sink.ConnectionId, CheckID: checkID, Revision: r}})
		}
	}
	if len(checks) == 0 {
		return 0, fmt.Errorf("no named tables to check")
	}
	for i, check := range checks {
		env := events.Envelope{Tenant: tenant, Run: filament.RunID(checkID), Resource: check.Review.Revision.Resource, At: time.Now(), Seq: uint64(i + 1)}
		if err := events.Emit(ctx, bus, events.SchemaChecked, env, events.SchemaCheckedEvent(check)); err != nil {
			return i, err
		}
	}
	return len(checks), nil
}

// Only a successful catalog refresh can close an earlier discovery hold.
func closeMissingMatches(routes resolution.Graph, route string, rows []filament.SchemaRevision, pending []filament.SchemaReview) []filament.SchemaRevision {
	seen := map[string]bool{}
	for _, r := range rows {
		seen[r.Resource] = true
	}
	for _, row := range pending {
		r := row.Revision
		if row.Route != route || r.Policy != "review" || seen[r.Resource] {
			continue
		}
		edge := routes.Edge(row)
		if edge != nil && edge.ReviewMatches && edge.IncludePattern != "" && edge.Resource != r.Resource {
			rows = append(rows, filament.SchemaRevision{Resource: r.Resource, Destination: r.Destination, Outcome: "missing"})
		}
	}
	return rows
}

func (c *Compiler) inspectRoute(ctx context.Context, worker filament.SchemaPreviewWorker, tenant filament.TenantID, id string, g *routeGroup, connections map[string]filament.Connection) ([]filament.SchemaRevision, error) {
	resources, _ := routeResources(g)
	if len(resources) == 0 || len(g.transforms()) > 0 {
		return nil, fmt.Errorf("schema checks require named tables without transforms")
	}
	src, err := c.resolveNodeRef(ctx, g.source, connections)
	if err != nil {
		return nil, err
	}
	dst, err := c.resolveSinkRef(ctx, g, connections, false)
	if err != nil {
		return nil, err
	}
	if (src.Connector != "postgres" && src.Connector != "mysql") || (dst.Connector != "postgres" && dst.Connector != "mysql") {
		return nil, fmt.Errorf("schema checks require Postgres or MySQL endpoints")
	}
	spec := filament.RunSpec{Tenant: tenant, Source: src, Sink: dst}
	if err := runner.ResolveConfigRefs(ctx, c.Secrets, &spec); err != nil {
		return nil, err
	}
	source, err := c.Worker.SourceSpec(ctx, src.Connector)
	if err != nil {
		return nil, err
	}
	config := filament.NewConfig(spec.Source.Config)
	cdc := filament.ReplicationFor(source, config) == filament.ReplicationCDC
	types, err := compileIngestionTypes(g, cdc)
	if err != nil {
		return nil, err
	}
	columns, destinations := g.columns(), g.destinations()
	scope := filament.SchemaReviewScope(tenant, id, g.key, g.source.ConnectionId, g.sink.ConnectionId, spec.Sink)
	var rows []filament.SchemaRevision
	for _, name := range resources {
		review := g.reviews[name]
		review.Scope = scope
		var r filament.SchemaRevision
		_, err := worker.PreviewSchema(ctx, filament.SchemaProbe{Source: src.Connector, Sink: dst.Connector, SourceConfig: config, SinkConfig: filament.NewConfig(spec.Sink.Config), Resource: name, Destination: destinations[name], Columns: columns[name], KeepLimits: review.KeepLimits, RetainColumns: review.RetainColumns, Review: review, Revision: &r, CDC: cdc, AppendHistory: filament.TypeFor(types, name) == filament.IngestionCDCAppend})
		if err != nil {
			return nil, fmt.Errorf("check %q: %w", name, err)
		}
		if r.Resource != name {
			return nil, filament.ErrUnsupported
		}
		rows = append(rows, r)
	}
	for _, name := range g.pending {
		rows = append(rows, filament.SchemaRevision{Resource: name, Destination: name, Policy: "review", Outcome: "pending approval"})
	}
	return rows, nil
}
