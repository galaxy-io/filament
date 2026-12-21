import type { PipelineVersion } from "@/gen/ingestion/v1/pipelines_pb";

import type { CanvasEdge, CanvasNode } from "@/pages/pipelines/canvas/types";

export enum PipelineCanvasEditMode {
  ADD_NODE = "ADD_NODE",
}

export interface PipelineCanvasGraph {
  baseVersion: PipelineVersion | undefined;
  nodes: CanvasNode[];
  edges: CanvasEdge[];
}

export interface PipelineCanvasState extends PipelineCanvasGraph {
  activeMode: PipelineCanvasEditMode | null;
}
