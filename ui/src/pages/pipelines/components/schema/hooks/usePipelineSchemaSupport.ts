import { useMemo } from "react";

import { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import type { Pipeline, PipelineNode } from "@/gen/ingestion/v1/pipelines_pb";

import {
  isPipelineSchemaCheckable,
  isPipelineSchemaConnector,
} from "@/pages/pipelines/components/schema/rules";

import { useGetConnectionQueries } from "@/api/queries/connections";

export const usePipelineSchemaSupport = (pipeline: Pipeline | undefined) => {
  const graph = pipeline?.currentVersion?.graph;
  const connectionIds = useMemo(
    () => [...new Set((graph?.nodes ?? []).map((node) => node.connectionId))],
    [graph],
  );
  const { connections, isLoading } = useGetConnectionQueries(connectionIds);

  return useMemo(() => {
    const connectorById = new Map(
      connections.map((connection) => [connection.id, connection.connector]),
    );
    const nodes = graph?.nodes ?? [];
    const supported = nodes.filter((node) =>
      isPipelineSchemaConnector(connectorById.get(node.connectionId)),
    );
    const nodeIds = new Set<PipelineNode["id"]>(supported.map((node) => node.id));
    const source = supported.find((node) => node.kind === ConnectorKind.SOURCE);
    const isSupported = !!source && supported.some((node) => node.kind === ConnectorKind.SINK);

    return {
      isLoading,
      nodeIds,
      sourceConnectionId: source?.connectionId ?? "",
      isSupported,
      canCheck:
        isSupported && supported.length === nodes.length && isPipelineSchemaCheckable(graph),
    };
  }, [connections, graph, isLoading]);
};
