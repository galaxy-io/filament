import { useCallback } from "react";

import type { Connection } from "@xyflow/react";

import {
  PIPELINE_CANVAS_NODE_SINK_HANDLE_ID,
  PIPELINE_CANVAS_NODE_SOURCE_HANDLE_ID,
} from "@/pages/pipelines/canvas/constants";
import { getCanvasEdgeKey } from "@/pages/pipelines/canvas/graph/serialize";
import {
  usePipelineCanvasActions,
  usePipelineCanvasState,
} from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import type { CanvasEdge } from "@/pages/pipelines/canvas/types";
import type { PipelineSchemaChangeGroup } from "@/pages/pipelines/components/schema/types";
import { usePipelineCanvasNavigate } from "@/pages/pipelines/hooks/usePipelineCanvasNavigate";

import { createFilamentFlowSearch } from "@/module/paths";

export const usePipelineSchemaTableEdit = () => {
  const { edges } = usePipelineCanvasState();
  const { connect } = usePipelineCanvasActions();
  const navigateCanvas = usePipelineCanvasNavigate();

  return useCallback(
    ({ fromNode, toNode, resource, id }: PipelineSchemaChangeGroup) => {
      const connection: CanvasEdge & Connection = {
        id,
        source: fromNode,
        target: toNode,
        sourceHandle: resource || PIPELINE_CANVAS_NODE_SOURCE_HANDLE_ID,
        targetHandle: PIPELINE_CANVAS_NODE_SINK_HANDLE_ID,
      };
      const existing = edges.find(
        (edge) => getCanvasEdgeKey(edge) === getCanvasEdgeKey(connection),
      );
      if (!existing) connect([connection]);
      navigateCanvas({
        ...createFilamentFlowSearch(),
        node: undefined,
        resource: existing?.id ?? id,
        showPanel: true,
      });
    },
    [edges, connect, navigateCanvas],
  );
};
