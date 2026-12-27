import { useMemo } from "react";

import type { PipelineNode } from "@/gen/ingestion/v1/pipelines_pb";

import { usePipelineCanvasConnections } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasConnections";
import { isPipelineSchemaConnector } from "@/pages/pipelines/components/schema/rules";

export const usePipelineCanvasSchemaNodeIds = (): Set<PipelineNode["id"]> => {
  const connections = usePipelineCanvasConnections();

  return useMemo(
    () =>
      new Set(
        [...connections].flatMap(([nodeId, connection]) =>
          isPipelineSchemaConnector(connection?.connector) ? [nodeId] : [],
        ),
      ),
    [connections],
  );
};
