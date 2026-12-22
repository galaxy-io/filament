import type { ResourceColumn } from "@/gen/ingestion/v1/connectors_pb";
import type { PipelineEdge } from "@/gen/ingestion/v1/pipelines_pb";
import type { SchemaColumn, SchemaTransition } from "@/gen/ingestion/v1/runs_pb";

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

export interface PipelineSchemaChangeDescription {
  kind: PipelineSchemaChangeKind;
  column: SchemaTransition["column"];
  detail: string;
  alternativeDetail: string;
  alternativeLabel: string;
  canApply: boolean;
}

export interface PipelineSchemaChange extends PipelineSchemaChangeDescription {
  id: string;
  fromNode: PipelineEdge["fromNode"];
  toNode: PipelineEdge["toNode"];
  resource: PipelineEdge["resource"];
  token: SchemaTransition["token"];
  sourceColumns: ResourceColumn["name"][];
}

export interface PipelineSchemaColumns {
  source: SchemaColumn[];
  destination: SchemaColumn[];
  removed: SchemaColumn[];
  changed: SchemaTransition["column"][];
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
