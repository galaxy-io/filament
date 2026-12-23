import type { FC } from "react";

import Button, { ButtonSize, ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Alert, { AlertVariant } from "@galaxy-io/dls/feedback/Alert";

import { getCanvasEdgeKey } from "@/pages/pipelines/canvas/graph/serialize";
import { usePipelineCanvasEdgeSaved } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasEdgeSaved";
import { usePipelineCanvasReadOnly } from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import type { CanvasEdge } from "@/pages/pipelines/canvas/types";
import { formatPipelineSchemaTableStatus } from "@/pages/pipelines/components/schema/changes";
import { PIPELINE_SCHEMA_UNSAVED_HINT } from "@/pages/pipelines/components/schema/constants";
import { usePipelineSchemaChanges } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaChanges";
import { usePipelineHasUnsavedChanges } from "@/pages/pipelines/hooks/usePipelineHasUnsavedChanges";

import { useFilamentFlowOpen, usePipelineParams } from "@/module/hooks";
import { Flow } from "@/module/types";

import { createGetPipelineInput, useSuspenseGetPipelineQuery } from "@/api/queries/pipelines";

interface PipelineCanvasPanelResourceSchemaBannerProps {
  edge: CanvasEdge;
}

const PipelineCanvasPanelResourceSchemaBanner: FC<PipelineCanvasPanelResourceSchemaBannerProps> = ({
  edge,
}) => {
  const { id } = usePipelineParams();
  const openFlow = useFilamentFlowOpen();
  const isReadOnly = usePipelineCanvasReadOnly();
  const isSaved = usePipelineCanvasEdgeSaved(edge);
  const hasUnsavedChanges = usePipelineHasUnsavedChanges();
  const { data } = useSuspenseGetPipelineQuery({ input: createGetPipelineInput(id) });
  const { groups } = usePipelineSchemaChanges(data.pipeline);
  const group = groups.find((candidate) => candidate.id === getCanvasEdgeKey(edge));

  if (!group || !isSaved || isReadOnly) {
    return null;
  }

  return (
    <Alert
      isBanner
      variant={AlertVariant.WARNING}
      header={`${formatPipelineSchemaTableStatus(group.changes)} to review`}
      actions={
        <Button
          label="Review"
          size={ButtonSize.SMALL}
          variant={ButtonVariant.SECONDARY}
          isDisabled={hasUnsavedChanges}
          tooltip={hasUnsavedChanges ? PIPELINE_SCHEMA_UNSAVED_HINT : undefined}
          onClick={() => openFlow(Flow.REVIEW_SCHEMA)}
        />
      }
    />
  );
};

export default PipelineCanvasPanelResourceSchemaBanner;
