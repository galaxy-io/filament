import { useCallback, useState } from "react";

import { create } from "@bufbuild/protobuf";
import { ConnectError } from "@connectrpc/connect";

import { ToastVariant } from "@galaxy-io/dls/toast/Toast";
import { useToast } from "@galaxy-io/dls/toast/useToast";

import type { WorkerConfiguration } from "@/gen/ingestion/v1/common_pb";
import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";
import {
  type RunPipelineRequest,
  RunPipelineRequestSchema,
  type StreamContinuityReview,
  StreamContinuityReviewSchema,
} from "@/gen/ingestion/v1/runs_pb";

import { useRunPipelineMutation } from "@/api/queries/runs";

import { getErrorMessage } from "@/utils/errors";

interface PipelineRunOptions {
  workerConfiguration?: WorkerConfiguration;
  resources?: string[];
  resyncResources?: string[];
  onSuccess?: () => void;
}

interface PipelineRunContinuity {
  request: RunPipelineRequest;
  tokens: StreamContinuityReview["token"][];
  onSuccess?: () => void;
}

interface PipelineRunState {
  continuity: PipelineRunContinuity | null;
}

const DEFAULT_STATE: PipelineRunState = { continuity: null };

const getContinuityTokens = (error: unknown): StreamContinuityReview["token"][] =>
  ConnectError.from(error)
    .findDetails(StreamContinuityReviewSchema)
    .map((review) => review.token);

export const usePipelineRun = () => {
  const { toast, dismiss } = useToast();
  const { mutateAsync: runPipeline, isPending: isRunning } = useRunPipelineMutation();
  const [{ continuity }, setState] = useState<PipelineRunState>(DEFAULT_STATE);

  const submitRun = useCallback(
    async (request: RunPipelineRequest, onSuccess?: () => void) => {
      const id = toast({ header: "Starting run...", isLoading: true });
      try {
        await runPipeline(request);
      } catch (error) {
        const tokens = getContinuityTokens(error);
        if (tokens.length > 0) {
          dismiss(id);
          setState({ continuity: { request, tokens, onSuccess } });
          return;
        }
        toast({
          id,
          header: "Start failed",
          description: getErrorMessage(error, "Failed to run pipeline"),
          variant: ToastVariant.ERROR,
        });
        return;
      }
      toast({ id, header: "Run started", variant: ToastVariant.SUCCESS });
      onSuccess?.();
    },
    [runPipeline, toast, dismiss],
  );

  const startRun = useCallback(
    (
      pipeline: Pipeline,
      { workerConfiguration, resources, resyncResources, onSuccess }: PipelineRunOptions = {},
    ) =>
      void submitRun(
        create(RunPipelineRequestSchema, {
          pipelineId: pipeline.id,
          workerConfiguration,
          resources,
          resyncResources,
          options: { executionMode: pipeline.executionMode },
        }),
        onSuccess,
      ),
    [submitRun],
  );

  const cancelNewStream = useCallback(() => setState(DEFAULT_STATE), []);

  const startNewStream = useCallback(() => {
    if (!continuity) return;
    setState(DEFAULT_STATE);
    void submitRun(
      create(RunPipelineRequestSchema, {
        ...continuity.request,
        newGenerationTokens: continuity.tokens,
      }),
      continuity.onSuccess,
    );
  }, [continuity, submitRun]);

  return {
    startRun,
    isRunning,
    needsNewStream: continuity !== null,
    startNewStream,
    cancelNewStream,
  };
};
