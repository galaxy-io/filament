import { type FC, useMemo } from "react";

import { create } from "@bufbuild/protobuf";

import { ValidatePipelineRequestSchema } from "@/gen/ingestion/v1/capabilities_pb";
import { ExecutionMode } from "@/gen/ingestion/v1/common_pb";

import PipelinePageActiveRunActions from "@/pages/pipelines/components/header/PipelinePageActiveRunActions";
import PipelinePageRunButton from "@/pages/pipelines/components/header/PipelinePageRunButton";
import { getPipelineValidationErrors, isPipelineRunnable } from "@/pages/pipelines/utils";

import { useFilamentFlowOpen, usePipelineParams } from "@/module/hooks";
import { Flow } from "@/module/types";

import { useSuspensePipelineAccess } from "@/api/queries/access";
import { useValidatePipelineQuery } from "@/api/queries/capabilities";
import { createGetPipelineInput, useSuspenseGetPipelineQuery } from "@/api/queries/pipelines";
import { useSuspenseListActivePipelineRunsQuery } from "@/api/queries/runs";

import { getErrorMessage } from "@/utils/errors";
import { isContinuousRunActive } from "@/utils/runs";

const PipelinePageRunActions: FC = () => {
  const { id } = usePipelineParams();
  const openFlow = useFilamentFlowOpen();

  const { data } = useSuspenseGetPipelineQuery({
    input: createGetPipelineInput(id),
  });
  const pipeline = data.pipeline;
  const currentVersion = pipeline?.currentVersion;
  const isContinuous = pipeline?.executionMode === ExecutionMode.CONTINUOUS;

  const { data: activeRunsData } = useSuspenseListActivePipelineRunsQuery(id);
  const { canInvoke } = useSuspensePipelineAccess(id);
  const canRun = canInvoke !== false;
  const activeRun = activeRunsData.runs.find((run) => !isContinuous || isContinuousRunActive(run));

  const validateInput = useMemo(
    () =>
      create(ValidatePipelineRequestSchema, {
        graph: currentVersion?.graph,
        executionMode: pipeline?.executionMode,
      }),
    [currentVersion, pipeline?.executionMode],
  );
  const { data: validation, error: validationError } = useValidatePipelineQuery({
    input: validateInput,
    options: { enabled: canRun },
  });
  const runErrors = useMemo(
    () =>
      validationError
        ? [getErrorMessage(validationError, "Failed to validate pipeline")]
        : getPipelineValidationErrors(validation),
    [validation, validationError],
  );

  if (!pipeline) {
    return null;
  }

  if (activeRun) {
    return <PipelinePageActiveRunActions run={activeRun} canSignal={canRun} />;
  }

  if (!canRun) {
    return null;
  }

  return (
    <PipelinePageRunButton
      runErrors={runErrors}
      isRunnable={isPipelineRunnable(currentVersion)}
      onClick={() => openFlow(Flow.RUN_PIPELINE, { pipelineId: pipeline.id })}
    />
  );
};

export default PipelinePageRunActions;
