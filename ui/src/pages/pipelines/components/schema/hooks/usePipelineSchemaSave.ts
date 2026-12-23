import { useCallback } from "react";

import { create } from "@bufbuild/protobuf";

import {
  CreatePipelineVersionRequestSchema,
  type Pipeline,
  type PipelineGraph,
} from "@/gen/ingestion/v1/pipelines_pb";

import { mapPipelineVersionToCanvasState } from "@/pages/pipelines/canvas/graph/serialize";
import { usePipelineCanvasActions } from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";

import { useCreatePipelineVersionMutation } from "@/api/queries/pipeline_versions";

interface PipelineSchemaSaveOptions {
  onSuccess: () => void;
  onError: (error: Error) => void;
}

export const usePipelineSchemaSave = (pipeline: Pipeline | undefined) => {
  const { loadGraph } = usePipelineCanvasActions();
  const { mutate: createPipelineVersion, isPending: isSaving } = useCreatePipelineVersionMutation();
  const pipelineId = pipeline?.id;
  const expectedVersionId = pipeline?.currentVersion?.id;

  const save = useCallback(
    (graph: PipelineGraph, { onSuccess, onError }: PipelineSchemaSaveOptions) =>
      createPipelineVersion(
        create(CreatePipelineVersionRequestSchema, { pipelineId, expectedVersionId, graph }),
        {
          onSuccess: ({ version }) => {
            if (version) loadGraph(mapPipelineVersionToCanvasState(version));
            onSuccess();
          },
          onError,
        },
      ),
    [createPipelineVersion, loadGraph, pipelineId, expectedVersionId],
  );

  return { save, isSaving };
};
