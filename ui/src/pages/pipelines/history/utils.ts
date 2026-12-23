import { type RunInfo, RunStatus } from "@/gen/ingestion/v1/runs_pb";

import { PIPELINE_HISTORY_RUN_INFO_CONNECTION_TAG_PATTERN } from "@/pages/pipelines/history/constants";
import type { PipelineHistoryConnectionLabel } from "@/pages/pipelines/history/types";

export const getPipelineHistoryRunTimestamp = (
  run: RunInfo,
): { timestamp: bigint; isStarted: boolean } => {
  if (run.startedAt) return { timestamp: run.startedAt, isStarted: true };
  if (run.status === RunStatus.SCHEDULED) return { timestamp: run.scheduledAt, isStarted: false };
  return { timestamp: run.requestedAt, isStarted: false };
};

export const splitPipelineHistoryConnectionName = (
  name: string,
): PipelineHistoryConnectionLabel => {
  const match = PIPELINE_HISTORY_RUN_INFO_CONNECTION_TAG_PATTERN.exec(name);
  if (!match) return { tag: undefined, label: name };
  return { tag: match[1], label: match[2] };
};
