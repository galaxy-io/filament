import { useMemo } from "react";

import { ToastVariant } from "@galaxy-io/dls/toast/Toast";
import { useToast } from "@galaxy-io/dls/toast/useToast";

import { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import type { PipelineVersion } from "@/gen/ingestion/v1/pipelines_pb";

import { useWebhookEndpointSync } from "@/components/webhooks/hooks/useWebhookEndpointSync";

import { mapCanvasStateToVersionRequest } from "@/pages/pipelines/canvas/graph/serialize";
import { usePipelineCanvasConnections } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasConnections";
import { usePipelineCanvasValidation } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasValidation";
import {
  usePipelineCanvasActions,
  usePipelineCanvasState,
} from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import {
  type PipelineCanvasValidationIssue,
  PipelineCanvasValidationIssueKind,
} from "@/pages/pipelines/canvas/types";
import { isConnectionNode } from "@/pages/pipelines/canvas/utils";

import { usePipelineParams } from "@/module/hooks";

import { useCreatePipelineVersionMutation } from "@/api/queries/pipeline_versions";
import { createGetPipelineInput, useSuspenseGetPipelineQuery } from "@/api/queries/pipelines";

import { getErrorMessage } from "@/utils/errors";

export const usePipelineSave = () => {
  const { toast } = useToast();
  const { id } = usePipelineParams();
  const state = usePipelineCanvasState();
  const { settleGraph } = usePipelineCanvasActions();

  const { data } = useSuspenseGetPipelineQuery({
    input: createGetPipelineInput(id),
  });
  const pipeline = data.pipeline;
  const currentVersion = pipeline?.currentVersion;

  const { mutate: createPipelineVersion, isPending: isSaving } = useCreatePipelineVersionMutation();
  const { issues, isPending: isValidating, isError } = usePipelineCanvasValidation();
  const connectionByNodeId = usePipelineCanvasConnections();
  const syncWebhookEndpoint = useWebhookEndpointSync();
  const sourceConnection = [...connectionByNodeId.values()].find(
    (connection) => connection?.kind === ConnectorKind.SOURCE,
  );

  const saveIssues = useMemo<PipelineCanvasValidationIssue[]>(
    () => [
      ...issues,
      ...(isError
        ? [
            {
              kind: PipelineCanvasValidationIssueKind.GRAPH,
              message: "Unable to validate this pipeline.",
            },
          ]
        : []),
    ],
    [issues, isError],
  );

  const handleSave = (onSaved?: (version: PipelineVersion) => void) => {
    if (!pipeline) return;
    const savedNodeConfigs = new Set(
      state.nodes
        .filter(isConnectionNode)
        .flatMap((node) => (node.data.config ? [node.data.config] : [])),
    );
    const savedEdgeData = new Set(state.edges.flatMap((edge) => (edge.data ? [edge.data] : [])));
    createPipelineVersion(mapCanvasStateToVersionRequest(state, id, pipeline.executionMode), {
      onSuccess: ({ version }) => {
        if (version) {
          if (onSaved) onSaved(version);
          else settleGraph(version, savedNodeConfigs, savedEdgeData);
        }
        toast({
          header: "Pipeline saved",
          variant: ToastVariant.SUCCESS,
        });
        void syncWebhookEndpoint({ sourceConnection, pipelineId: id });
      },
      onError: (error) => {
        toast({
          header: "Save failed",
          description: getErrorMessage(error, "Failed to save pipeline"),
          variant: ToastVariant.ERROR,
        });
      },
    });
  };

  return { saveIssues, isValidating, isSaving, handleSave, currentVersion };
};
