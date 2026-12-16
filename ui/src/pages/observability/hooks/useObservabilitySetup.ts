import { useMemo } from "react";

import {
  OBSERVABILITY_SETUP_PIPELINES_INPUT,
  OBSERVABILITY_SETUP_SINKS_INPUT,
  OBSERVABILITY_SETUP_SOURCES_INPUT,
  OBSERVABILITY_SETUP_STEP_ORDER,
} from "@/pages/observability/components/setup/constants";
import {
  ObservabilitySetupStep,
  type ObservabilitySetupStepState,
  type ObservabilitySetupStepToConnection,
} from "@/pages/observability/components/setup/types";
import { createObservabilitySetupStepState } from "@/pages/observability/components/setup/utils";

import { useSuspenseListConnectionsQuery } from "@/api/queries/connections";
import { useSuspenseListPipelinesQuery } from "@/api/queries/pipelines";

interface ObservabilitySetup {
  steps: ObservabilitySetupStepState[];
  isComplete: boolean;
}

export const useObservabilitySetup = (): ObservabilitySetup => {
  const { data: sourcesData } = useSuspenseListConnectionsQuery({
    input: OBSERVABILITY_SETUP_SOURCES_INPUT,
  });
  const { data: sinksData } = useSuspenseListConnectionsQuery({
    input: OBSERVABILITY_SETUP_SINKS_INPUT,
  });
  const { data: pipelinesData } = useSuspenseListPipelinesQuery({
    input: OBSERVABILITY_SETUP_PIPELINES_INPUT,
  });

  const source = sourcesData.connections[0];
  const sink = sinksData.connections[0];
  const hasPipeline = pipelinesData.pipelines.length > 0;

  return useMemo(() => {
    const stepToConnection: ObservabilitySetupStepToConnection = {
      [ObservabilitySetupStep.SOURCE]: source,
      [ObservabilitySetupStep.SINK]: sink,
      [ObservabilitySetupStep.PIPELINE]: undefined,
    };
    const activeStep = OBSERVABILITY_SETUP_STEP_ORDER.find((step) => !stepToConnection[step]);

    return {
      steps: OBSERVABILITY_SETUP_STEP_ORDER.map((step) =>
        createObservabilitySetupStepState(step, stepToConnection, activeStep),
      ),
      isComplete: activeStep === ObservabilitySetupStep.PIPELINE && hasPipeline,
    };
  }, [source, sink, hasPipeline]);
};
