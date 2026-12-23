import type { RunInfo, SchemaTransition } from "@/gen/ingestion/v1/runs_pb";

export enum PipelineHistorySchemaState {
  OPEN = "OPEN",
  APPLIED = "APPLIED",
  DECLINED = "DECLINED",
}

export type PipelineHistorySettledState = Exclude<
  PipelineHistorySchemaState,
  PipelineHistorySchemaState.OPEN
>;

export interface PipelineHistorySchemaPhrase {
  noun: string;
  verb: string;
}

export interface PipelineHistorySchemaChange {
  state: PipelineHistorySchemaState;
  transition: SchemaTransition;
}

export type PipelineHistorySchemaChangesByRun = ReadonlyMap<
  RunInfo["id"],
  PipelineHistorySchemaChange[]
>;

export interface PipelineHistorySchemaDetail {
  id: SchemaTransition["proposalId"];
  name: string;
  detail: string;
}

export interface PipelineHistorySchemaSummary {
  label: string;
  isOpen: boolean;
  details: PipelineHistorySchemaDetail[];
}

export interface PipelineHistoryConnectionLabel {
  tag: string | undefined;
  label: string;
}
