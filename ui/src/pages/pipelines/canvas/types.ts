import type { JsonObject } from "@bufbuild/protobuf";
import type { Edge, Node } from "@xyflow/react";

import type { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import type { Resource } from "@/gen/ingestion/v1/connectors_pb";
import type { PipelineEdge, PipelineNode } from "@/gen/ingestion/v1/pipelines_pb";

export enum PipelineCanvasNodeType {
  SOURCE = "SOURCE",
  SINK = "SINK",
  PLACEHOLDER = "PLACEHOLDER",
}

export enum PipelineCanvasView {
  CANVAS = "canvas",
  ROUTES = "routes",
}

export interface PipelineCanvasNodeTableInfo {
  name: Resource["name"];
  isConnected: boolean;
  hasTransform: boolean;
  isInvalid: boolean;
  schemaStatus?: string;
}

type PipelineCanvasConnectionNodeData = {
  connectionId: PipelineNode["connectionId"];
  config?: NonNullable<PipelineNode["config"]>;
};

type PipelineCanvasPlaceholderNodeData = {
  kind: ConnectorKind;
};

export type PipelineCanvasSourceNode = Node<
  PipelineCanvasConnectionNodeData,
  PipelineCanvasNodeType.SOURCE
>;
export type PipelineCanvasSinkNode = Node<
  PipelineCanvasConnectionNodeData,
  PipelineCanvasNodeType.SINK
>;
export type PipelineCanvasPlaceholderNode = Node<
  PipelineCanvasPlaceholderNodeData,
  PipelineCanvasNodeType.PLACEHOLDER
>;
export type CanvasNode =
  | PipelineCanvasSourceNode
  | PipelineCanvasSinkNode
  | PipelineCanvasPlaceholderNode;

export type PipelineCanvasEdgeTransform = JsonObject;

export type PipelineCanvasEdgeData = Pick<PipelineEdge, "readMode" | "writeMode" | "cursors"> & {
  columns?: PipelineEdge["columns"];
  partitions?: PipelineEdge["partitions"];
  sinkConfigs?: PipelineEdge["sinkConfigs"];
  transform?: PipelineCanvasEdgeTransform;
  destinationResource?: string;
};

export type CanvasEdge = Edge<PipelineCanvasEdgeData>;

export enum PipelineCanvasValidationIssueKind {
  TRANSFORM = "TRANSFORM",
  EDGE = "EDGE",
  GRAPH = "GRAPH",
}

export interface PipelineCanvasValidationIssue {
  kind: PipelineCanvasValidationIssueKind;
  resource?: string;
  edgeId?: CanvasEdge["id"];
  invalidSteps?: number;
  message: string;
}
