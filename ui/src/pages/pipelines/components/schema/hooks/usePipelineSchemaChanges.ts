import { useMemo } from "react";

import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";

import {
  getPipelineSchemaChanges,
  groupPipelineSchemaChanges,
} from "@/pages/pipelines/components/schema/changes";
import { getPipelineSchemaRules } from "@/pages/pipelines/components/schema/rules";

import { ACTIVE_RUNS_REFETCH_INTERVAL } from "@/api/queries/constants";
import {
  createListPendingSchemaReviewsInput,
  useListSchemaReviewsQuery,
} from "@/api/queries/schema_reviews";

import { isRunActive } from "@/utils/runs";

export const usePipelineSchemaChanges = (pipeline: Pipeline | undefined) => {
  const isEnabled = getPipelineSchemaRules(pipeline?.currentVersion?.graph).mode !== null;
  const isRunning = !!pipeline?.lastRun && isRunActive(pipeline.lastRun);

  const { data, isLoading } = useListSchemaReviewsQuery({
    input: createListPendingSchemaReviewsInput(pipeline?.id ?? ""),
    options: {
      enabled: isEnabled,
      ...(isRunning && { refetchInterval: ACTIVE_RUNS_REFETCH_INTERVAL }),
    },
  });

  return useMemo(() => {
    const changes = isEnabled ? getPipelineSchemaChanges(data?.reviews ?? []) : [];
    return { changes, groups: groupPipelineSchemaChanges(changes), isLoading };
  }, [isEnabled, isLoading, data?.reviews]);
};
