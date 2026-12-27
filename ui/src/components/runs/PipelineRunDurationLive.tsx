import type { FC } from "react";

import { useNow } from "@galaxy-io/dls/hooks/useNow";
import Text, { TextSize } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";

import type { RunInfo } from "@/gen/ingestion/v1/runs_pb";

import { PIPELINE_RUN_DURATION_TICK_MS } from "@/components/runs/constants";

import { formatRunDuration } from "@/utils/runs";

interface PipelineRunDurationLiveProps {
  startedAt: RunInfo["startedAt"];
}

const PipelineRunDurationLive: FC<PipelineRunDurationLiveProps> = ({ startedAt }) => {
  const now = BigInt(useNow(PIPELINE_RUN_DURATION_TICK_MS));

  return (
    <Text size={TextSize.BODY_SM} family={FontFamily.MONO} lineClamp={1}>
      {formatRunDuration(startedAt, now > startedAt ? now : startedAt)}
    </Text>
  );
};

export default PipelineRunDurationLive;
