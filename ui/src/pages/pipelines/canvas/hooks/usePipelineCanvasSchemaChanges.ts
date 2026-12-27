import { useMemo } from "react";

import { usePipelineCanvasReadOnly } from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import { usePipelineSchemaChanges } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaChanges";
import type { PipelineSchemaChangeGroup } from "@/pages/pipelines/components/schema/types";

import { usePipelineParams } from "@/module/hooks";

import { createGetPipelineInput, useSuspenseGetPipelineQuery } from "@/api/queries/pipelines";

const NO_GROUPS: PipelineSchemaChangeGroup[] = [];

export const usePipelineCanvasSchemaChanges = () => {
  const { id } = usePipelineParams();
  const isReadOnly = usePipelineCanvasReadOnly();
  const { data } = useSuspenseGetPipelineQuery({ input: createGetPipelineInput(id) });
  const { groups: allGroups } = usePipelineSchemaChanges(data.pipeline);
  const groups = isReadOnly ? NO_GROUPS : allGroups;

  return useMemo(
    () => ({ groups, changedEdgeKeys: new Set(groups.map((group) => group.id)) }),
    [groups],
  );
};
