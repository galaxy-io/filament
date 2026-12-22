import { useMemo } from "react";

import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";
import type { RunInfo } from "@/gen/ingestion/v1/runs_pb";

import { getPipelineSchemaRules } from "@/pages/pipelines/components/schema/rules";
import { getPipelineHistorySchemaChanges } from "@/pages/pipelines/history/schema";
import type { PipelineHistorySchemaChangesByRun } from "@/pages/pipelines/history/types";

import { ACTIVE_RUNS_REFETCH_INTERVAL } from "@/api/queries/constants";
import {
  createListSchemaTransitionsInput,
  SCHEMA_REVIEWS_REFETCH_INTERVAL,
  useListSchemaReviewsQuery,
} from "@/api/queries/schema_reviews";

import { isRunActive } from "@/utils/runs";

const SCHEMA_SETTLE_DELAY = 5 * 1000;

export const usePipelineHistorySchemaChanges = ({
  pipeline,
  runs,
  hasOlderRuns,
}: {
  pipeline: Pipeline | undefined;
  runs: RunInfo[];
  hasOlderRuns: boolean;
}): PipelineHistorySchemaChangesByRun => {
  const graph = pipeline?.currentVersion?.graph;
  const isRunning = runs.some((run) => isRunActive(run));
  const lastUpdatedAt = Math.max(0, ...runs.map((run) => Number(run.updatedAt)));

  const { data } = useListSchemaReviewsQuery({
    input: createListSchemaTransitionsInput(pipeline?.id ?? ""),
    options: {
      enabled: getPipelineSchemaRules(graph).mode !== null,
      refetchInterval: (query) =>
        isRunning || lastUpdatedAt + SCHEMA_SETTLE_DELAY > query.state.dataUpdatedAt
          ? ACTIVE_RUNS_REFETCH_INTERVAL
          : SCHEMA_REVIEWS_REFETCH_INTERVAL,
    },
  });

  return useMemo(
    () =>
      getPipelineHistorySchemaChanges({
        graph,
        runs,
        transitions: data?.transitions ?? [],
        hasOlderRuns,
      }),
    [graph, runs, data?.transitions, hasOlderRuns],
  );
};
