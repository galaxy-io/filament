import { useMemo } from "react";

import { create } from "@bufbuild/protobuf";

import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import { DiscoverResourcesRequestSchema, type Resource } from "@/gen/ingestion/v1/connectors_pb";

import { getCanvasEdgeResource } from "@/pages/pipelines/canvas/graph/serialize";
import { usePipelineCanvasState } from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import { isConnectionNode } from "@/pages/pipelines/canvas/utils";
import { usePipelineCanEdit } from "@/pages/pipelines/hooks/usePipelineCanEdit";

import { useDiscoverResourcesQuery } from "@/api/queries/connectors";
import { PROBE_QUERY_OPTIONS } from "@/api/queries/constants";

export const usePipelineCanvasSourceResources = (connectionId: Connection["id"]) => {
  const canEdit = usePipelineCanEdit();
  const { nodes, edges } = usePipelineCanvasState();
  const { data, error, isFetching, refetch } = useDiscoverResourcesQuery({
    input: create(DiscoverResourcesRequestSchema, { connectionId }),
    options: { ...PROBE_QUERY_OPTIONS, enabled: canEdit && connectionId !== "" },
  });

  // The resources routed out of this connection's nodes, for a view that may
  // not discover them.
  const routedNames = useMemo<Resource["name"][]>(() => {
    const sources = new Set(
      nodes
        .filter((node) => isConnectionNode(node) && node.data.connectionId === connectionId)
        .map((node) => node.id),
    );
    return [
      ...new Set(
        edges
          .filter((edge) => sources.has(edge.source))
          .map(getCanvasEdgeResource)
          .filter(Boolean),
      ),
    ];
  }, [nodes, edges, connectionId]);

  const names = useMemo<Resource["name"][]>(
    () => (canEdit ? (data?.resources.map((resource) => resource.name) ?? []) : routedNames),
    [canEdit, data?.resources, routedNames],
  );

  const selectableNames = useMemo<Resource["name"][]>(
    () =>
      (data?.resources ?? [])
        .filter((resource) => resource.isSelectable)
        .map((resource) => resource.name),
    [data?.resources],
  );

  return {
    names,
    selectableNames,
    error,
    isLoading: isFetching,
    refresh: () => void refetch(),
  };
};
