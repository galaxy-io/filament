import { useMemo } from "react";

import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";
import type { RunInfo } from "@/gen/ingestion/v1/runs_pb";

import { getPipelineSchemaRules } from "@/pages/pipelines/components/schema/rules";
import { getPipelineHistorySchemaChanges } from "@/pages/pipelines/history/schema";
import type { PipelineHistorySchemaChangesByRun } from "@/pages/pipelines/history/types";

import {
  createListSchemaTransitionsInput,
  useListSchemaReviewsQuery,
} from "@/api/queries/schema_reviews";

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

  const { data } = useListSchemaReviewsQuery({
    input: createListSchemaTransitionsInput(pipeline?.id ?? ""),
    runs,
    options: { enabled: getPipelineSchemaRules(graph).mode !== null },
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
