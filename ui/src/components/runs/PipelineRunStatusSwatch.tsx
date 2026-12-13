import type { FC } from "react";

import Beacon, { BeaconShape, type BeaconSize, BeaconVariant } from "@galaxy-io/dls/beacons/Beacon";

import type { RunInfo, RunStatus } from "@/gen/ingestion/v1/runs_pb";

import { getPipelineRunStatusHue, isPipelineRunStatusLive } from "@/components/runs/utils";

interface PipelineRunStatusSwatchProps {
  status: RunStatus;
  failedResources?: RunInfo["failedResources"];
  executionStatus?: RunInfo["executionStatus"];
  size?: BeaconSize;
  isStatic?: boolean;
}

const PipelineRunStatusSwatch: FC<PipelineRunStatusSwatchProps> = ({
  status,
  failedResources,
  executionStatus,
  size,
  isStatic = false,
}) => {
  const hue = getPipelineRunStatusHue(status, failedResources, executionStatus);

  if (!hue) {
    return <Beacon shape={BeaconShape.SQUARE} variant={BeaconVariant.TERTIARY} size={size} />;
  }

  return (
    <Beacon
      shape={BeaconShape.SQUARE}
      color={hue}
      size={size}
      isPulse={!isStatic && isPipelineRunStatusLive(status, executionStatus)}
    />
  );
};

export default PipelineRunStatusSwatch;
