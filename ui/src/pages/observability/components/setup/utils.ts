import {
  OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX_HEIGHT,
  OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX_WIDTH,
  OBSERVABILITY_SETUP_STEP_TO_FLOW_SEED_MAP,
} from "@/pages/observability/components/setup/constants";
import {
  type ObservabilitySetupStep,
  type ObservabilitySetupStepState,
  ObservabilitySetupStepStatus,
  type ObservabilitySetupStepToConnection,
} from "@/pages/observability/components/setup/types";

export const createObservabilitySetupStepState = (
  step: ObservabilitySetupStep,
  stepToConnection: ObservabilitySetupStepToConnection,
  activeStep: ObservabilitySetupStep | undefined,
): ObservabilitySetupStepState => {
  const connection = stepToConnection[step];
  if (connection) {
    return { status: ObservabilitySetupStepStatus.COMPLETED, step, connection };
  }
  if (step === activeStep) {
    return {
      status: ObservabilitySetupStepStatus.ACTIVE,
      step,
      seed: OBSERVABILITY_SETUP_STEP_TO_FLOW_SEED_MAP[step](stepToConnection),
    };
  }
  return { status: ObservabilitySetupStepStatus.UPCOMING, step };
};

export const mapObservabilitySetupGhostLinePoints = (values: number[]): string =>
  values
    .map(
      (value, index) =>
        `${(index * OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX_WIDTH) / (values.length - 1)},${OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX_HEIGHT - value}`,
    )
    .join(" ");

export const createObservabilitySetupGhostAreaPoints = (values: number[]): string =>
  `0,${OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX_HEIGHT} ${mapObservabilitySetupGhostLinePoints(values)} ${OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX_WIDTH},${OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX_HEIGHT}`;
