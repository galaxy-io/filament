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

import { formatPipelineName } from "@/components/pipelines/utils";

import { useRunPipelineMutation } from "@/api/queries/runs";

import { getErrorMessage } from "@/utils/errors";

interface PipelineRunOptions {
  workerConfiguration?: WorkerConfiguration;
  resources?: string[];
  resyncResources?: string[];
  onSuccess?: () => void;
}

export const usePipelineRun = () => {
  const { toast } = useToast();
  const { mutateAsync: runPipeline, isPending: isRunning } = useRunPipelineMutation();

  const [queue, setQueue] = useState<
    {
      request: RunPipelineRequest;
      pipelineName: string;
      reviews: StreamContinuityReview[];
      onSuccess?: () => void;
    }[]
  >([]);
  const pending = queue[0];
  const success = useCallback(
    () => toast({ header: "Run started", variant: ToastVariant.SUCCESS }),
    [toast],
  );

  const startRun = useCallback(
    (
      pipeline: Pipeline,
      { workerConfiguration, resources, resyncResources, onSuccess }: PipelineRunOptions = {},
    ) => {
      const request = create(RunPipelineRequestSchema, {
        pipelineId: pipeline.id,
        clientToken: globalThis.crypto?.randomUUID?.(),
        workerConfiguration,
        resources,
        resyncResources,
        options: { executionMode: pipeline.executionMode },
      });
      void runPipeline(request).then(
        () => {
          success();
          onSuccess?.();
        },
        (error: unknown) => {
          const reviews = ConnectError.from(error).findDetails(StreamContinuityReviewSchema);
          if (reviews.length) {
            setQueue((items) => [
              ...items,
              { request, pipelineName: formatPipelineName(pipeline), reviews, onSuccess },
            ]);
            return;
          }
          toast({
            header: "Start failed",
            description: getErrorMessage(error, "Failed to run pipeline"),
            variant: ToastVariant.ERROR,
          });
        },
      );
    },
    [runPipeline, toast, success],
  );

  const continuity = pending && {
    requestId: JSON.stringify([
      pending.request.clientToken || pending.request.pipelineId,
      ...pending.reviews.map((review) => review.token),
    ]),
    pipelineName: pending.pipelineName,
    reviews: pending.reviews,
    onClose: () => setQueue((items) => items.filter((item) => item !== pending)),
    onConfirm: async () => {
      try {
        await runPipeline({
          ...pending.request,
          newGenerationTokens: pending.reviews.map((review) => review.token),
        });
      } catch (error) {
        const reviews = ConnectError.from(error).findDetails(StreamContinuityReviewSchema);
        if (reviews.length) {
          setQueue((items) =>
            items.map((item) => (item === pending ? { ...item, reviews } : item)),
          );
        }
        throw error;
      }
      success();
      pending.onSuccess?.();
    },
  };
  return { startRun, isRunning, continuity };
};
