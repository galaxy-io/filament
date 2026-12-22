import { useMemo } from "react";

import { getCanvasEdgeKey } from "@/pages/pipelines/canvas/graph/serialize";
import { usePipelineCanvasEdgeSaved } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasEdgeSaved";
import { usePipelineCanvasReadOnly } from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import type { CanvasEdge } from "@/pages/pipelines/canvas/types";
import { getPipelineSchemaColumns } from "@/pages/pipelines/components/schema/changes";
import { getPipelineSchemaRules } from "@/pages/pipelines/components/schema/rules";
import type { PipelineSchemaColumns } from "@/pages/pipelines/components/schema/types";

import { usePipelineParams } from "@/module/hooks";

import { ACTIVE_RUNS_REFETCH_INTERVAL } from "@/api/queries/constants";
import { createGetPipelineInput, useSuspenseGetPipelineQuery } from "@/api/queries/pipelines";
import {
  createListSchemaReviewsInput,
  useListSchemaReviewsQuery,
} from "@/api/queries/schema_reviews";

import { isRunActive } from "@/utils/runs";

export const usePipelineCanvasEdgeSchema = (
  edge: CanvasEdge,
): PipelineSchemaColumns | undefined => {
  const { id } = usePipelineParams();
  const isReadOnly = usePipelineCanvasReadOnly();
  const isSaved = usePipelineCanvasEdgeSaved(edge);
  const { data: pipelineData } = useSuspenseGetPipelineQuery({ input: createGetPipelineInput(id) });
  const { pipeline } = pipelineData;
  const isEnabled =
    !isReadOnly && isSaved && getPipelineSchemaRules(pipeline?.currentVersion?.graph).mode !== null;
  const isRunning = !!pipeline?.lastRun && isRunActive(pipeline.lastRun);
  const edgeKey = getCanvasEdgeKey(edge);

  const { data } = useListSchemaReviewsQuery({
    input: createListSchemaReviewsInput(id),
    options: {
      enabled: isEnabled,
      ...(isRunning && { refetchInterval: ACTIVE_RUNS_REFETCH_INTERVAL }),
    },
  });

  return useMemo(() => {
    const review = data?.reviews.find(
      ({ fromNode, toNode, revision }) => `${fromNode}|${revision?.resource}|${toNode}` === edgeKey,
    );
    return isEnabled && review ? getPipelineSchemaColumns(review) : undefined;
  }, [data?.reviews, edgeKey, isEnabled]);
};
