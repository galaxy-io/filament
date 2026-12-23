import type { FC } from "react";

import Beacon, { BeaconShape, type BeaconSize, BeaconVariant } from "@galaxy-io/dls/beacons/Beacon";

import type { RunInfo, RunStatus } from "@/gen/ingestion/v1/runs_pb";

import { getPipelineRunStatusHue, isPipelineRunStatusLive } from "@/components/runs/utils";

interface PipelineRunStatusBeaconProps {
  status: RunStatus;
  failedResources?: RunInfo["failedResources"];
  executionStatus?: RunInfo["executionStatus"];
  pendingResources?: RunInfo["pendingResources"];
  size?: BeaconSize;
  isStatic?: boolean;
}

const PipelineRunStatusBeacon: FC<PipelineRunStatusBeaconProps> = ({
  status,
  failedResources,
  executionStatus,
  pendingResources,
  size,
  isStatic = false,
}) => {
  const hue = getPipelineRunStatusHue(status, failedResources, executionStatus, pendingResources);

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

export default PipelineRunStatusBeacon;
