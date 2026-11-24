import type {
  ExecutionMode,
  ReadMode,
  ReplicationMode,
  WriteMode,
} from "@/gen/ingestion/v1/common_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import type { Resource, ResourceColumn, ResourceColumns } from "@/gen/ingestion/v1/connectors_pb";
import type { Pipeline, ResourceCursorConfig } from "@/gen/ingestion/v1/pipelines_pb";

import type { PipelineNodeConfig } from "@/pages/pipelines/components/node/types";
import type { PipelineNotifier } from "@/pages/pipelines/components/notifier/types";
import type {
  PipelineResourceSinkConfig,
  PipelineResourceStatus,
} from "@/pages/pipelines/components/resource/types";
import type { PipelineScheduleState } from "@/pages/pipelines/components/schedule/types";

import type { FilamentFlowSeed } from "@/module/schemas";

export enum CreatePipelineModalStep {
  CONNECTIONS = "CONNECTIONS",
  RESOURCES = "RESOURCES",
  DELIVERY = "DELIVERY",
  DETAILS = "DETAILS",
}

export interface CreatePipelineModalState {
  executionMode: ExecutionMode;
  manualResources: Resource["name"][];
  step: CreatePipelineModalStep;
  activeSinkId: Connection["id"];
  sourceConnection: Connection | null;
  sinkConnections: Connection[];
  resourceSelection: Record<Connection["id"], Record<Resource["name"], boolean>>;
  resourceReadModes: Record<Connection["id"], Record<Resource["name"], ReadMode>>;
  resourceCursors: Record<Connection["id"], Record<Resource["name"], ResourceColumn["name"]>>;
  resourceCustomCursors: Record<
    Connection["id"],
    Record<Resource["name"], CreatePipelineModalCustomCursor>
  >;
  resourceColumns: Record<Connection["id"], Record<Resource["name"], ResourceColumn["name"][]>>;
  resourcePartitions: Record<
    Connection["id"],
    Record<Resource["name"], ResourceColumns["partitions"]>
  >;
  resourceWriteModes: Record<Connection["id"], Record<Resource["name"], WriteMode>>;
  resourceSinkConfigs: Record<
    Connection["id"],
    Record<Resource["name"], PipelineResourceSinkConfig>
  >;
  sinkWriteModes: Record<Connection["id"], WriteMode>;
  nodeConfigs: Record<Connection["id"], PipelineNodeConfig>;
  name: Pipeline["name"];
  isNameTouched: boolean;
  description: Pipeline["description"];
  schedule: PipelineScheduleState;
  notifiers: PipelineNotifier[];
  workerConfiguration: string;
  failOnError: Pipeline["failOnError"];
  isSubmitting: boolean;
}

export type CreatePipelineModalSeed = Pick<
  CreatePipelineModalState,
  "sourceConnection" | "sinkConnections"
>;

export type CreatePipelineModalSeedSearch = Pick<FilamentFlowSeed, "sourceId" | "sinkIds">;

export interface CreatePipelineModalCustomCursor {
  expression: ResourceCursorConfig["expression"];
  start: ResourceCursorConfig["start"];
}

export interface CreatePipelineModalResourceRow {
  name: Resource["name"];
  displayName: Resource["displayName"];
  isSelectable: boolean;
  isSelected: boolean;
  readMode: ReadMode;
  readModeOptions: ReadMode[];
  writeMode: WriteMode;
  writeModeOptions: WriteMode[];
  cursorField: ResourceColumn["name"];
  cursorOptions: ResourceColumn[];
  cursorExpression: ResourceCursorConfig["expression"];
  cursorStart: ResourceCursorConfig["start"];
  hasCustomCursors: boolean;
  managedIncremental: boolean;
  columns: ResourceColumn[];
  selectedColumns: ResourceColumn["name"][];
  lockedColumns: ResourceColumn["name"][];
  isColumnSelectable: boolean;
  hasDetails: boolean;
  partitions: ResourceColumns["partitions"];
  selectedPartitions: ResourceColumns["partitions"];
  sinkConfig: PipelineResourceSinkConfig;
  status?: PipelineResourceStatus;
}

export interface CreatePipelineModalSinkRow {
  connection: Connection;
  writeMode: WriteMode;
  writeModeOptions: WriteMode[];
}

interface CreatePipelineModalDerivedState {
  supportedExecutionModes: ExecutionMode[];
  hasReadLevers: boolean;
  rowsBySink: Record<Connection["id"], CreatePipelineModalResourceRow[]>;
  sinks: CreatePipelineModalSinkRow[];
  replication: ReplicationMode;
  issuesBySink: Record<Connection["id"], string[]>;
  selectedCountBySink: Record<Connection["id"], number>;
  isLoading: boolean;
  discoverError?: Error | null;
  effectiveName: Pipeline["name"];
  nameError?: string;
  workerConfigurationError?: string;
  isNextDisabled: boolean;
  hints: string[];
  stepIndex: number;
  isBackVisible: boolean;
  isLastStep: boolean;
}

export type CreatePipelineModalContextValue = CreatePipelineModalState &
  CreatePipelineModalDerivedState;
