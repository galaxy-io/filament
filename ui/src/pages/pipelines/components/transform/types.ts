import type { JsonObject, JsonValue } from "@bufbuild/protobuf";
import type { DraggableAttributes, DraggableSyntheticListeners } from "@dnd-kit/core";

import type { SelectOption } from "@galaxy-io/dls/inputs/SelectInput";

import type { AlchemyFunction } from "@/gen/ingestion/v1/alchemy_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import type { Resource, ResourceColumn } from "@/gen/ingestion/v1/connectors_pb";
import type {
  ListTransformFunctionsResponse,
  TransformFunction,
} from "@/gen/ingestion/v1/transformations_pb";

export type TransformDefinition = JsonObject;

export enum TransformExprKind {
  EMPTY = "empty",
  COLUMN = "column",
  LITERAL = "literal",
  CALL = "call",
}

export enum TransformLiteralKind {
  STRING = "string",
  NUMBER = "number",
  BOOLEAN = "boolean",
}

export type TransformExpr =
  | { kind: TransformExprKind.EMPTY }
  | { kind: TransformExprKind.COLUMN; name: ResourceColumn["name"] }
  | { kind: TransformExprKind.LITERAL; literalKind: TransformLiteralKind; value: string | null }
  | { kind: TransformExprKind.CALL; fn: TransformFunction["name"]; args: TransformExpr[] };

type TransformCallExpr = Extract<TransformExpr, { kind: TransformExprKind.CALL }>;
export type TransformLiteralExpr = Extract<TransformExpr, { kind: TransformExprKind.LITERAL }>;
export type TransformLeafExpr = Exclude<TransformExpr, TransformCallExpr>;

export interface TransformChainCall {
  fn: TransformFunction["name"];
  args: TransformExpr[];
}

export interface TransformChain {
  root: TransformLeafExpr;
  calls: TransformChainCall[];
}

export enum TransformConditionJoin {
  AND = "and",
  OR = "or",
}

export enum TransformStepKind {
  RENAME = "rename",
  DROP = "drop",
  COMPUTE = "compute",
  ALCHEMY = "alchemy",
  RAW = "raw",
}

export interface TransformRenamePair {
  from: ResourceColumn["name"];
  to: ResourceColumn["name"];
}

export interface TransformComputeOutput {
  name: ResourceColumn["name"];
  expr: TransformExpr;
}

export type TransformStep =
  | { id: string; kind: TransformStepKind.RENAME; pairs: TransformRenamePair[] }
  | { id: string; kind: TransformStepKind.DROP; names: ResourceColumn["name"][] }
  | {
      id: string;
      kind: TransformStepKind.COMPUTE;
      outputs: TransformComputeOutput[];
      where: TransformExpr | null;
    }
  | {
      id: string;
      kind: TransformStepKind.ALCHEMY;
      function: AlchemyFunction["id"];
      version: number;
    }
  | { id: string; kind: TransformStepKind.RAW; json: JsonValue };

export type TransformEditableStep = Exclude<TransformStep, { kind: TransformStepKind.RAW }>;
export type TransformRenameStep = Extract<TransformStep, { kind: TransformStepKind.RENAME }>;
export type TransformDropStep = Extract<TransformStep, { kind: TransformStepKind.DROP }>;
export type TransformComputeStep = Extract<TransformStep, { kind: TransformStepKind.COMPUTE }>;
export interface TransformAlchemyReturnMessage {
  request: string;
  functionId: string;
  version: number;
}

export type TransformAlchemyStep = Extract<TransformStep, { kind: TransformStepKind.ALCHEMY }>;

export enum TransformActionKind {
  RENAME = "rename",
  DROP = "drop",
  ALCHEMY = "alchemy",
  COPY = "copy",
  LITERAL = "literal",
  FUNCTION = "function",
}

export type TransformAction =
  | { kind: TransformActionKind.RENAME }
  | { kind: TransformActionKind.DROP }
  | { kind: TransformActionKind.ALCHEMY }
  | { kind: TransformActionKind.COPY }
  | { kind: TransformActionKind.LITERAL; literalKind: TransformLiteralKind }
  | { kind: TransformActionKind.FUNCTION; fn: TransformFunction["name"] };

export enum TransformResultKind {
  ADD = "ADD",
  REPLACE = "REPLACE",
  REMOVE = "REMOVE",
}

export interface PipelineTransformFieldsDraft {
  id: TransformStep["id"] | null;
  step: TransformEditableStep;
}

export interface PipelineTransformFieldsState {
  steps: TransformStep[];
  draft: PipelineTransformFieldsDraft | null;
}

export interface PipelineTransformFieldsEnvironment {
  resource: Resource["name"];
  columns: ResourceColumn[];
  columnSelection: ResourceColumn["name"][];
  sourceConnectionId: Connection["id"];
  functionsByName: Map<TransformFunction["name"], TransformFunction>;
  grammarVersion: ListTransformFunctionsResponse["grammarVersion"];
  isReadOnly: boolean;
}

export interface PipelineTransformFieldsEditor {
  columns: ResourceColumn[];
  arrowSchema: Uint8Array | undefined;
  types: Map<string, string>;
  errors: Map<string, string[]>;
  isDisabled: boolean;
}

export interface PipelineTransformFieldsStepHandle {
  ref: (element: HTMLElement | null) => void;
  attributes: DraggableAttributes;
  listeners: DraggableSyntheticListeners;
}

export interface TransformSelectEntry<T> {
  option: SelectOption;
  payload: T;
}

export interface TransformSelectModel<T> {
  options: SelectOption[];
  payloadById: Map<SelectOption["id"], T>;
}
