import { useMemo } from "react";

import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";

import {
  getPipelineSchemaChanges,
  groupPipelineSchemaChanges,
} from "@/pages/pipelines/components/schema/changes";
import { getPipelineSchemaRules } from "@/pages/pipelines/components/schema/rules";

import {
  createListPendingSchemaReviewsInput,
  useListSchemaReviewsQuery,
} from "@/api/queries/schema_reviews";

export const usePipelineSchemaChanges = (pipeline: Pipeline | undefined) => {
  const isEnabled = getPipelineSchemaRules(pipeline?.currentVersion?.graph).mode !== null;

  const { data, error, isLoading, isFetching, refetch } = useListSchemaReviewsQuery({
    input: createListPendingSchemaReviewsInput(pipeline?.id ?? ""),
    runs: pipeline?.lastRun ? [pipeline.lastRun] : [],
    options: { enabled: isEnabled },
  });

  return useMemo(() => {
    const changes = isEnabled ? getPipelineSchemaChanges(data?.reviews ?? []) : [];
    return {
      changes,
      groups: groupPipelineSchemaChanges(changes),
      error: data ? null : error,
      isLoading,
      isFetching,
      refetch,
    };
  }, [isEnabled, data, error, isLoading, isFetching, refetch]);
};
