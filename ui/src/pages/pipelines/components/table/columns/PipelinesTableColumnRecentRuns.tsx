import type { FC, MouseEvent } from "react";
import { useMemo } from "react";

import { create } from "@bufbuild/protobuf";
import { styled } from "@linaria/react";

import Beacon, { BeaconShape, BeaconSize, BeaconVariant } from "@galaxy-io/dls/beacons/Beacon";
import Skeleton, { SkeletonSize } from "@galaxy-io/dls/feedback/Skeleton";
import Box from "@galaxy-io/dls/layout/Box";
import Flex from "@galaxy-io/dls/layout/Flex";
import { FOCUS_RING, INTERACTIVE_RESET } from "@galaxy-io/dls/styles/mixins";
import { t } from "@galaxy-io/dls/theme/tokens/t";
import Tooltip from "@galaxy-io/dls/tooltip/Tooltip";

import { PaginationRequestSchema } from "@/gen/ingestion/v1/pagination_pb";
import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";
import { ListRunsRequestSchema, type RunInfo, RunStatus } from "@/gen/ingestion/v1/runs_pb";

import { getPipelineNextFireAt } from "@/components/pipelines/utils";
import { PIPELINE_RUN_EXECUTED_STATUSES } from "@/components/runs/constants";
import PipelineRunStatusBeacon from "@/components/runs/PipelineRunStatusBeacon";
import { getPipelineRunStatusLabel } from "@/components/runs/utils";

import PipelinesTableColumnRecentRunsTooltip from "@/pages/pipelines/components/table/columns/PipelinesTableColumnRecentRunsTooltip";
import { PIPELINES_TABLE_RECENT_RUNS_COUNT } from "@/pages/pipelines/components/table/constants";

import { useFilamentNavigate } from "@/module/hooks";
import { FilamentPath } from "@/module/paths";

import { useListRunsQuery } from "@/api/queries/runs";

import { formatTimestamp } from "@/utils/format";

interface PipelinesTableColumnRecentRunsProps {
  pipeline: Pipeline;
}

const PipelinesTableRecentRunsWrapper = styled.div`
  display: flex;
  gap: ${t.space[4]};

  & > * {
    transition: opacity ${t.duration.fast};
  }

  &:hover > *:not(:hover):not([data-tippy-root]) {
    opacity: 0.4;
  }
`;

const PipelinesTableRecentRunsButton = styled.button`
  ${INTERACTIVE_RESET}
  ${FOCUS_RING}
  display: flex;
  border-radius: ${t.radius.sm};
`;

const PipelinesTableColumnRecentRuns: FC<PipelinesTableColumnRecentRunsProps> = ({ pipeline }) => {
  const navigate = useFilamentNavigate();
  const { data, isLoading } = useListRunsQuery({
    input: create(ListRunsRequestSchema, {
      pipelineId: pipeline.id,
      status: PIPELINE_RUN_EXECUTED_STATUSES,
      pagination: create(PaginationRequestSchema, {
        pageSize: PIPELINES_TABLE_RECENT_RUNS_COUNT,
      }),
    }),
  });

  const runs = useMemo(() => [...(data?.runs ?? [])].reverse(), [data]);
  const nextFireAt = getPipelineNextFireAt(pipeline);
  const hasScheduledRun = nextFireAt !== undefined;
  const visibleRuns = hasScheduledRun ? runs.slice(-(PIPELINES_TABLE_RECENT_RUNS_COUNT - 1)) : runs;
  const scheduledIndex = hasScheduledRun ? visibleRuns.length : -1;

  const handleRunClick = (event: MouseEvent, runId: RunInfo["id"]) => {
    event.stopPropagation();
    void navigate({
      to: FilamentPath.PIPELINE_HISTORY,
      params: { id: pipeline.id },
      search: { runId: [runId] },
    });
  };

  if (isLoading) {
    return (
      <Box width={136}>
        <Skeleton size={SkeletonSize.X_SMALL} />
      </Box>
    );
  }

  return (
    <PipelinesTableRecentRunsWrapper>
      {Array.from({ length: PIPELINES_TABLE_RECENT_RUNS_COUNT }, (_, index) => {
        const run = visibleRuns[index];
        if (run) {
          return (
            <Tooltip
              key={run.id}
              body={
                run.endedAt ? (
                  <PipelinesTableColumnRecentRunsTooltip run={run} />
                ) : (
                  getPipelineRunStatusLabel(
                    run.status,
                    run.failedResources,
                    run.executionStatus,
                    run.pendingResources,
                  )
                )
              }
            >
              <PipelinesTableRecentRunsButton
                type="button"
                aria-label={`View ${getPipelineRunStatusLabel(run.status, run.failedResources, run.executionStatus, run.pendingResources).toLowerCase()} run`}
                onClick={(event) => handleRunClick(event, run.id)}
              >
                <PipelineRunStatusBeacon
                  status={run.status}
                  failedResources={run.failedResources}
                  pendingResources={run.pendingResources}
                  executionStatus={run.executionStatus}
                  size={BeaconSize.MEDIUM}
                />
              </PipelinesTableRecentRunsButton>
            </Tooltip>
          );
        }
        if (index === scheduledIndex && nextFireAt) {
          return (
            <Tooltip key="scheduled" body={`Scheduled for ${formatTimestamp(nextFireAt)}`}>
              <Flex>
                <PipelineRunStatusBeacon status={RunStatus.SCHEDULED} size={BeaconSize.MEDIUM} />
              </Flex>
            </Tooltip>
          );
        }
        return (
          // biome-ignore lint/suspicious/noArrayIndexKey: static placeholder slots with no identity
          <Flex key={`empty-${index}`}>
            <Beacon
              shape={BeaconShape.SQUARE}
              size={BeaconSize.MEDIUM}
              variant={BeaconVariant.DISABLED}
            />
          </Flex>
        );
      })}
    </PipelinesTableRecentRunsWrapper>
  );
};

export default PipelinesTableColumnRecentRuns;
