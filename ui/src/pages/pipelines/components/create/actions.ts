import type { ExecutionMode, ReadMode, WriteMode } from "@/gen/ingestion/v1/common_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import type { Resource, ResourceColumn, ResourceColumns } from "@/gen/ingestion/v1/connectors_pb";
import type { Pipeline, ResourceCursorConfig } from "@/gen/ingestion/v1/pipelines_pb";

import type { CreatePipelineModalStep } from "@/pages/pipelines/components/create/types";
import type { PipelineNodeConfig } from "@/pages/pipelines/components/node/types";
import type {
  PipelineNotifier,
  PipelineNotifierState,
} from "@/pages/pipelines/components/notifier/types";
import type { PipelineResourceSinkConfig } from "@/pages/pipelines/components/resource/types";
import type { PipelineScheduleState } from "@/pages/pipelines/components/schedule/types";
import type { PipelineSchemaRules } from "@/pages/pipelines/components/schema/types";

export enum CreatePipelineModalActionType {
  SELECT_SOURCE = "SELECT_SOURCE",
  TOGGLE_SINK = "TOGGLE_SINK",
  SET_ACTIVE_SINK = "SET_ACTIVE_SINK",
  SET_EXECUTION_MODE = "SET_EXECUTION_MODE",
  ADD_RESOURCE = "ADD_RESOURCE",
  SET_RESOURCE_SELECTION = "SET_RESOURCE_SELECTION",
  SET_RESOURCE_READ_MODE = "SET_RESOURCE_READ_MODE",
  SET_RESOURCE_CURSOR = "SET_RESOURCE_CURSOR",
  SET_RESOURCE_CURSOR_START = "SET_RESOURCE_CURSOR_START",
  SET_RESOURCE_COLUMNS = "SET_RESOURCE_COLUMNS",
  SET_RESOURCE_PARTITIONS = "SET_RESOURCE_PARTITIONS",
  SET_RESOURCE_WRITE_MODE = "SET_RESOURCE_WRITE_MODE",
  SET_RESOURCE_SINK_CONFIG = "SET_RESOURCE_SINK_CONFIG",
  SET_SINK_WRITE_MODE = "SET_SINK_WRITE_MODE",
  SET_NODE_CONFIG = "SET_NODE_CONFIG",
  SET_NAME = "SET_NAME",
  SET_DESCRIPTION = "SET_DESCRIPTION",
  SET_SCHEDULE = "SET_SCHEDULE",
  ADD_NOTIFIER = "ADD_NOTIFIER",
  UPDATE_NOTIFIER = "UPDATE_NOTIFIER",
  REMOVE_NOTIFIER = "REMOVE_NOTIFIER",
  SET_WORKER_CONFIGURATION = "SET_WORKER_CONFIGURATION",
  SET_FAIL_ON_ERROR = "SET_FAIL_ON_ERROR",
  SET_SCHEMA_RULES = "SET_SCHEMA_RULES",
  GO_TO_STEP = "GO_TO_STEP",
  GO_BACK = "GO_BACK",
  GO_NEXT = "GO_NEXT",
  SET_SUBMITTING = "SET_SUBMITTING",
}

export interface SelectSourceAction {
  type: CreatePipelineModalActionType.SELECT_SOURCE;
  payload: Connection;
}

export interface ToggleSinkAction {
  type: CreatePipelineModalActionType.TOGGLE_SINK;
  payload: Connection;
}

export interface SetActiveSinkAction {
  type: CreatePipelineModalActionType.SET_ACTIVE_SINK;
  payload: Connection["id"];
}

export interface SetExecutionModeAction {
  type: CreatePipelineModalActionType.SET_EXECUTION_MODE;
  payload: ExecutionMode;
}

export interface AddResourceAction {
  type: CreatePipelineModalActionType.ADD_RESOURCE;
  payload: { sinkId: Connection["id"]; name: Resource["name"] };
}

export interface SetResourceSelectionAction {
  type: CreatePipelineModalActionType.SET_RESOURCE_SELECTION;
  payload: {
    sinkId: Connection["id"];
    visibleNames: Resource["name"][];
    selection: Record<Resource["name"], boolean>;
  };
}

export interface SetResourceReadModeAction {
  type: CreatePipelineModalActionType.SET_RESOURCE_READ_MODE;
  payload: { sinkId: Connection["id"]; resource: Resource["name"]; readMode: ReadMode };
}

export interface SetResourceCursorAction {
  type: CreatePipelineModalActionType.SET_RESOURCE_CURSOR;
  payload: {
    sinkId: Connection["id"];
    resource: Resource["name"];
    cursorField: ResourceColumn["name"];
  };
}

export interface SetResourceCursorStartAction {
  type: CreatePipelineModalActionType.SET_RESOURCE_CURSOR_START;
  payload: {
    sinkId: Connection["id"];
    resource: Resource["name"];
    start: ResourceCursorConfig["start"];
  };
}

export interface SetResourceColumnsAction {
  type: CreatePipelineModalActionType.SET_RESOURCE_COLUMNS;
  payload: {
    sinkId: Connection["id"];
    resource: Resource["name"];
    columns: ResourceColumn["name"][];
  };
}

export interface SetResourcePartitionsAction {
  type: CreatePipelineModalActionType.SET_RESOURCE_PARTITIONS;
  payload: {
    sinkId: Connection["id"];
    resource: Resource["name"];
    partitions: ResourceColumns["partitions"];
  };
}

export interface SetResourceWriteModeAction {
  type: CreatePipelineModalActionType.SET_RESOURCE_WRITE_MODE;
  payload: { sinkId: Connection["id"]; resource: Resource["name"]; writeMode: WriteMode };
}

export interface SetResourceSinkConfigAction {
  type: CreatePipelineModalActionType.SET_RESOURCE_SINK_CONFIG;
  payload: {
    sinkId: Connection["id"];
    resource: Resource["name"];
    config: PipelineResourceSinkConfig;
  };
}

export interface SetSinkWriteModeAction {
  type: CreatePipelineModalActionType.SET_SINK_WRITE_MODE;
  payload: { sinkId: Connection["id"]; writeMode: WriteMode };
}

export interface SetNodeConfigAction {
  type: CreatePipelineModalActionType.SET_NODE_CONFIG;
  payload: { connectionId: Connection["id"]; config: PipelineNodeConfig };
}

export interface SetNameAction {
  type: CreatePipelineModalActionType.SET_NAME;
  payload: Pipeline["name"];
}

export interface SetDescriptionAction {
  type: CreatePipelineModalActionType.SET_DESCRIPTION;
  payload: Pipeline["description"];
}

export interface SetScheduleAction {
  type: CreatePipelineModalActionType.SET_SCHEDULE;
  payload: Partial<PipelineScheduleState>;
}

export interface AddNotifierAction {
  type: CreatePipelineModalActionType.ADD_NOTIFIER;
  payload: PipelineNotifier;
}

export interface UpdateNotifierAction {
  type: CreatePipelineModalActionType.UPDATE_NOTIFIER;
  payload: { id: PipelineNotifier["id"]; partial: Partial<PipelineNotifierState> };
}

export interface RemoveNotifierAction {
  type: CreatePipelineModalActionType.REMOVE_NOTIFIER;
  payload: PipelineNotifier["id"];
}

export interface SetWorkerConfigurationAction {
  type: CreatePipelineModalActionType.SET_WORKER_CONFIGURATION;
  payload: string;
}

export interface SetFailOnErrorAction {
  type: CreatePipelineModalActionType.SET_FAIL_ON_ERROR;
  payload: Pipeline["failOnError"];
}

export interface SetSchemaRulesAction {
  type: CreatePipelineModalActionType.SET_SCHEMA_RULES;
  payload: PipelineSchemaRules;
}

export interface GoToStepAction {
  type: CreatePipelineModalActionType.GO_TO_STEP;
  payload: CreatePipelineModalStep;
}

interface GoBackAction {
  type: CreatePipelineModalActionType.GO_BACK;
}

interface GoNextAction {
  type: CreatePipelineModalActionType.GO_NEXT;
}

export interface SetSubmittingAction {
  type: CreatePipelineModalActionType.SET_SUBMITTING;
  payload: boolean;
}

export type CreatePipelineModalAction =
  | SelectSourceAction
  | ToggleSinkAction
  | SetActiveSinkAction
  | SetExecutionModeAction
  | AddResourceAction
  | SetResourceSelectionAction
  | SetResourceReadModeAction
  | SetResourceCursorAction
  | SetResourceCursorStartAction
  | SetResourceColumnsAction
  | SetResourcePartitionsAction
  | SetResourceWriteModeAction
  | SetResourceSinkConfigAction
  | SetSinkWriteModeAction
  | SetNodeConfigAction
  | SetNameAction
  | SetDescriptionAction
  | SetScheduleAction
  | AddNotifierAction
  | UpdateNotifierAction
  | RemoveNotifierAction
  | SetWorkerConfigurationAction
  | SetFailOnErrorAction
  | SetSchemaRulesAction
  | GoToStepAction
  | GoBackAction
  | GoNextAction
  | SetSubmittingAction;
