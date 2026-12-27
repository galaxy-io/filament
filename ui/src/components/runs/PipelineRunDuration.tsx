import type { FC } from "react";

import Text, { TextSize } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";

import { type RunInfo, RunStatus } from "@/gen/ingestion/v1/runs_pb";

import PipelineRunDurationLive from "@/components/runs/PipelineRunDurationLive";

import { formatRunDuration } from "@/utils/runs";

interface PipelineRunDurationProps {
  run: RunInfo;
}

const PipelineRunDuration: FC<PipelineRunDurationProps> = ({ run }) => {
  const isLive = run.status === RunStatus.RUNNING && Boolean(run.startedAt) && !run.endedAt;

  if (isLive) {
    return <PipelineRunDurationLive startedAt={run.startedAt} />;
  }

  return (
    <Text size={TextSize.BODY_SM} family={FontFamily.MONO} lineClamp={1}>
      {formatRunDuration(run.startedAt, run.endedAt)}
    </Text>
  );
};

export default PipelineRunDuration;
