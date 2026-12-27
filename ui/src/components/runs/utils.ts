import type { RoleColor } from "@galaxy-io/dls/theme/tokens/types";

import { ExecutionObservedState, type RunInfo, RunStatus } from "@/gen/ingestion/v1/runs_pb";

import {
  PIPELINE_EXECUTION_LIVE_OBSERVED_STATES,
  PIPELINE_EXECUTION_OBSERVED_STATE_TO_HUE_MAP,
  PIPELINE_EXECUTION_OBSERVED_STATE_TO_LABEL_MAP,
  PIPELINE_RUN_LIVE_STATUSES,
  PIPELINE_RUN_STATUS_TO_HUE_MAP,
  PIPELINE_RUN_STATUS_TO_LABEL_MAP,
} from "@/components/runs/constants";

import { ACTIVE_RUN_STATUSES } from "@/constants";

const isPipelineRunPartial = (
  status: RunStatus,
  failedResources: RunInfo["failedResources"] = [],
  pendingResources: RunInfo["pendingResources"] = [],
): boolean =>
  status === RunStatus.COMPLETED && failedResources.length + pendingResources.length > 0;

const getPipelineRunObservedState = (
  status: RunStatus,
  executionStatus?: RunInfo["executionStatus"],
): ExecutionObservedState | undefined =>
  ACTIVE_RUN_STATUSES.has(status) ? executionStatus?.observedState : undefined;

export const isPipelineRunBlocked = ({ status, executionStatus }: RunInfo): boolean =>
  getPipelineRunObservedState(status, executionStatus) === ExecutionObservedState.BLOCKED;

export const getPipelineRunStatusLabel = (
  status: RunStatus,
  failedResources?: RunInfo["failedResources"],
  executionStatus?: RunInfo["executionStatus"],
  pendingResources?: RunInfo["pendingResources"],
): string => {
  const observedState = getPipelineRunObservedState(status, executionStatus);
  if (observedState !== undefined) {
    return PIPELINE_EXECUTION_OBSERVED_STATE_TO_LABEL_MAP[observedState];
  }
  return isPipelineRunPartial(status, failedResources, pendingResources)
    ? PIPELINE_RUN_STATUS_TO_LABEL_MAP[RunStatus.PARTIAL]
    : PIPELINE_RUN_STATUS_TO_LABEL_MAP[status];
};

export const getPipelineRunStatusHue = (
  status: RunStatus,
  failedResources?: RunInfo["failedResources"],
  executionStatus?: RunInfo["executionStatus"],
  pendingResources?: RunInfo["pendingResources"],
): RoleColor | undefined => {
  const observedState = getPipelineRunObservedState(status, executionStatus);
  if (observedState !== undefined) {
    return PIPELINE_EXECUTION_OBSERVED_STATE_TO_HUE_MAP[observedState];
  }
  return isPipelineRunPartial(status, failedResources, pendingResources)
    ? PIPELINE_RUN_STATUS_TO_HUE_MAP[RunStatus.PARTIAL]
    : PIPELINE_RUN_STATUS_TO_HUE_MAP[status];
};

export const isPipelineRunStatusLive = (
  status: RunStatus,
  executionStatus?: RunInfo["executionStatus"],
): boolean => {
  const observedState = getPipelineRunObservedState(status, executionStatus);
  if (observedState !== undefined) {
    return PIPELINE_EXECUTION_LIVE_OBSERVED_STATES.has(observedState);
  }
  return PIPELINE_RUN_LIVE_STATUSES.has(status);
};

export const formatPipelineRunPartialReason = (
  status: RunStatus,
  failedResources: RunInfo["failedResources"],
  pendingResources: RunInfo["pendingResources"],
): string | undefined => {
  if (!isPipelineRunPartial(status, failedResources, pendingResources)) return undefined;
  return [
    failedResources.length > 0 && `Failed resources: ${failedResources.join(", ")}`,
    pendingResources.length > 0 && `Paused for review: ${pendingResources.join(", ")}`,
  ]
    .filter(Boolean)
    .join(". ");
};
