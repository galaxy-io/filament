package server

import (
	"context"
	"fmt"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/internal/compile"
	"github.com/galaxy-io/filament/internal/convert"
	"github.com/galaxy-io/filament/schema"
)

func (a *Server) previewSchema(ctx context.Context, tenant filament.TenantID, g *ingestionv1.PipelineGraph, v *ingestionv1.EdgeValidation) ([]string, error) {
	worker, ok := a.worker.(filament.SchemaPreviewWorker)
	if !ok {
		return nil, filament.ErrUnsupported
	}
	a.defaultSinkSchemas(ctx, tenant, g.Nodes, g.Edges)
	e := g.Edges[0]
	if e.Resource == "" || compile.HasTransform(e) {
		return nil, fmt.Errorf("preview requires one named table without a transform")
	}
	nodes := map[string]*ingestionv1.PipelineNode{}
	for _, n := range g.Nodes {
		nodes[n.Id] = n
	}
	source, sink := nodes[e.FromNode], nodes[e.ToNode]
	if source == nil || sink == nil {
		return nil, fmt.Errorf("missing route endpoints")
	}
	src, err := a.store.LoadConnection(ctx, tenant, source.ConnectionId)
	if err != nil {
		return nil, err
	}
	dst, err := a.store.LoadConnection(ctx, tenant, sink.ConnectionId)
	if err != nil {
		return nil, err
	}
	if (src.Connector != "postgres" && src.Connector != "mysql") || (dst.Connector != "postgres" && dst.Connector != "mysql") {
		return nil, filament.ErrUnsupported
	}
	srcCfg, err := a.savedConnectionConfig(ctx, src, ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, convert.StructMap(source.Config))
	if err != nil {
		return nil, err
	}
	dstCfg, err := a.savedConnectionConfig(ctx, dst, ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, convert.StructMap(sink.Config))
	if err != nil {
		return nil, err
	}
	cdc := v.Replication == ingestionv1.ReplicationMode_REPLICATION_MODE_CDC || v.EffectiveExecutionMode == ingestionv1.ExecutionMode_EXECUTION_MODE_CONTINUOUS
	return worker.PreviewSchema(ctx, filament.SchemaProbe{Source: src.Connector, Sink: dst.Connector, SourceConfig: filament.NewConfig(srcCfg), SinkConfig: filament.NewConfig(dstCfg), Resource: e.Resource, Destination: e.DestinationResource, Columns: edgeColumns(e, e.Resource), Review: schema.Review{ColumnTypes: e.ColumnTypes}, KeepLimits: e.KeepLimits, RetainColumns: e.RetainColumns, CDC: cdc, AppendHistory: cdc && v.EffectiveWriteMode == ingestionv1.WriteMode_WRITE_MODE_APPEND})
}
