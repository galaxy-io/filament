import type { ResourceColumn } from "@/gen/ingestion/v1/connectors_pb";
import type { PipelineEdge } from "@/gen/ingestion/v1/pipelines_pb";
import type { SchemaTransition } from "@/gen/ingestion/v1/runs_pb";

export enum PipelineSchemaMode {
  AUTO = "AUTO",
  ASK = "ASK",
  NEVER = "NEVER",
}

export interface PipelineSchemaRules {
  mode: PipelineSchemaMode | null;
  isHourly: boolean;
}

export enum PipelineSchemaChangeKind {
  COLUMN_ADDED = "COLUMN_ADDED",
  COLUMN_REMOVED = "COLUMN_REMOVED",
  TYPE_WIDENED = "TYPE_WIDENED",
  TYPE_CHANGED = "TYPE_CHANGED",
  KEY_CHANGED = "KEY_CHANGED",
  TABLE_ADDED = "TABLE_ADDED",
  OTHER = "OTHER",
}

export interface PipelineSchemaChange {
  id: string;
  kind: PipelineSchemaChangeKind;
  fromNode: PipelineEdge["fromNode"];
  toNode: PipelineEdge["toNode"];
  resource: PipelineEdge["resource"];
  column: SchemaTransition["column"];
  token: SchemaTransition["token"];
  detail: string;
  alternativeDetail: string;
  alternativeLabel: string;
  sourceColumns: ResourceColumn["name"][];
  canApply: boolean;
}

export interface PipelineSchemaChangeGroup {
  id: string;
  fromNode: PipelineEdge["fromNode"];
  toNode: PipelineEdge["toNode"];
  resource: PipelineEdge["resource"];
  changes: PipelineSchemaChange[];
}

export interface PipelineSchemaDecision {
  change: PipelineSchemaChange;
  isAlternative: boolean;
}

export interface PipelineSchemaAlternative {
  action: string;
  undoAction: string;
}
