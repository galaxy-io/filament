import type { ExecutionMode } from "@/gen/ingestion/v1/common_pb";

import {
  type AddNotifierAction,
  type AddResourceAction,
  type CreatePipelineModalAction,
  CreatePipelineModalActionType,
  type GoToStepAction,
  type RemoveNotifierAction,
  type SelectSourceAction,
  type SetActiveSinkAction,
  type SetDescriptionAction,
  type SetExecutionModeAction,
  type SetFailOnErrorAction,
  type SetNameAction,
  type SetNodeConfigAction,
  type SetResourceColumnsAction,
  type SetResourceCursorAction,
  type SetResourceCursorStartAction,
  type SetResourcePartitionsAction,
  type SetResourceReadModeAction,
  type SetResourceSelectionAction,
  type SetResourceSinkConfigAction,
  type SetResourceWriteModeAction,
  type SetScheduleAction,
  type SetSchemaRulesAction,
  type SetSinkWriteModeAction,
  type SetSubmittingAction,
  type SetWorkerConfigurationAction,
  type ToggleSinkAction,
  type UpdateNotifierAction,
} from "@/pages/pipelines/components/create/actions";
import { CREATE_PIPELINE_MODAL_STEP_ORDER } from "@/pages/pipelines/components/create/constants";
import type { CreatePipelineModalState } from "@/pages/pipelines/components/create/types";
import { getSupportedExecutionModes } from "@/pages/pipelines/utils";

function applyExecutionMode(
  state: CreatePipelineModalState,
  executionMode: ExecutionMode,
): CreatePipelineModalState {
  if (executionMode === state.executionMode) return state;
  return {
    ...state,
    executionMode,
    sinkConnections: state.sinkConnections.filter((sink) =>
      sink.executionModes.includes(executionMode),
    ),
    manualResources: [],
    resourceSelection: {},
    resourceReadModes: {},
    resourceCursors: {},
    resourceCursorStarts: {},
    resourceColumns: {},
    resourcePartitions: {},
    resourceWriteModes: {},
    resourceSinkConfigs: {},
    sinkWriteModes: {},
  };
}

function reconcileExecutionMode(state: CreatePipelineModalState): CreatePipelineModalState {
  const supported = getSupportedExecutionModes(state.sourceConnection);
  if (supported.includes(state.executionMode)) return state;
  return applyExecutionMode(state, supported[0] ?? state.executionMode);
}

function selectSource(
  state: CreatePipelineModalState,
  action: SelectSourceAction,
): CreatePipelineModalState {
  return reconcileExecutionMode({
    ...state,
    sourceConnection: state.sourceConnection?.id === action.payload.id ? null : action.payload,
    manualResources: [],
    resourceSelection: {},
    resourceReadModes: {},
    resourceCursors: {},
    resourceCursorStarts: {},
    resourceColumns: {},
    resourcePartitions: {},
    resourceWriteModes: {},
    resourceSinkConfigs: {},
  });
}

function toggleSink(
  state: CreatePipelineModalState,
  action: ToggleSinkAction,
): CreatePipelineModalState {
  return {
    ...state,
    sinkConnections: state.sinkConnections.some((sink) => sink.id === action.payload.id)
      ? state.sinkConnections.filter((sink) => sink.id !== action.payload.id)
      : [...state.sinkConnections, action.payload],
  };
}

function setExecutionMode(
  state: CreatePipelineModalState,
  action: SetExecutionModeAction,
): CreatePipelineModalState {
  return applyExecutionMode(state, action.payload);
}

function addResource(
  state: CreatePipelineModalState,
  action: AddResourceAction,
): CreatePipelineModalState {
  const { sinkId, name } = action.payload;
  return {
    ...state,
    manualResources: state.manualResources.includes(name)
      ? state.manualResources
      : [...state.manualResources, name],
    resourceSelection: {
      ...state.resourceSelection,
      [sinkId]: { ...state.resourceSelection[sinkId], [name]: true },
    },
  };
}

function setActiveSink(
  state: CreatePipelineModalState,
  action: SetActiveSinkAction,
): CreatePipelineModalState {
  return { ...state, activeSinkId: action.payload };
}

function setResourceSelection(
  state: CreatePipelineModalState,
  action: SetResourceSelectionAction,
): CreatePipelineModalState {
  const { sinkId, visibleNames, selection } = action.payload;
  return {
    ...state,
    resourceSelection: {
      ...state.resourceSelection,
      [sinkId]: {
        ...state.resourceSelection[sinkId],
        ...Object.fromEntries(visibleNames.map((name) => [name, !!selection[name]])),
      },
    },
  };
}

function setResourceReadMode(
  state: CreatePipelineModalState,
  action: SetResourceReadModeAction,
): CreatePipelineModalState {
  const { sinkId, resource, readMode } = action.payload;
  return {
    ...state,
    resourceReadModes: {
      ...state.resourceReadModes,
      [sinkId]: { ...state.resourceReadModes[sinkId], [resource]: readMode },
    },
  };
}

function setResourceWriteMode(
  state: CreatePipelineModalState,
  action: SetResourceWriteModeAction,
): CreatePipelineModalState {
  const { sinkId, resource, writeMode } = action.payload;
  return {
    ...state,
    resourceWriteModes: {
      ...state.resourceWriteModes,
      [sinkId]: { ...state.resourceWriteModes[sinkId], [resource]: writeMode },
    },
  };
}

function setSinkWriteMode(
  state: CreatePipelineModalState,
  action: SetSinkWriteModeAction,
): CreatePipelineModalState {
  return {
    ...state,
    sinkWriteModes: { ...state.sinkWriteModes, [action.payload.sinkId]: action.payload.writeMode },
  };
}

function setNodeConfig(
  state: CreatePipelineModalState,
  action: SetNodeConfigAction,
): CreatePipelineModalState {
  return {
    ...state,
    nodeConfigs: { ...state.nodeConfigs, [action.payload.connectionId]: action.payload.config },
  };
}

function setResourceCursor(
  state: CreatePipelineModalState,
  action: SetResourceCursorAction,
): CreatePipelineModalState {
  const { sinkId, resource, cursorField } = action.payload;
  const isSameField = state.resourceCursors[sinkId]?.[resource] === cursorField;
  return {
    ...state,
    resourceCursors: {
      ...state.resourceCursors,
      [sinkId]: { ...state.resourceCursors[sinkId], [resource]: cursorField },
    },
    resourceCursorStarts: isSameField
      ? state.resourceCursorStarts
      : {
          ...state.resourceCursorStarts,
          [sinkId]: { ...state.resourceCursorStarts[sinkId], [resource]: "" },
        },
  };
}

function setResourceCursorStart(
  state: CreatePipelineModalState,
  action: SetResourceCursorStartAction,
): CreatePipelineModalState {
  const { sinkId, resource, start } = action.payload;
  return {
    ...state,
    resourceCursorStarts: {
      ...state.resourceCursorStarts,
      [sinkId]: { ...state.resourceCursorStarts[sinkId], [resource]: start },
    },
  };
}

function setResourceColumns(
  state: CreatePipelineModalState,
  action: SetResourceColumnsAction,
): CreatePipelineModalState {
  const { sinkId, resource, columns } = action.payload;
  return {
    ...state,
    resourceColumns: {
      ...state.resourceColumns,
      [sinkId]: { ...state.resourceColumns[sinkId], [resource]: columns },
    },
  };
}

function setResourceSinkConfig(
  state: CreatePipelineModalState,
  action: SetResourceSinkConfigAction,
): CreatePipelineModalState {
  const { sinkId, resource, config } = action.payload;
  return {
    ...state,
    resourceSinkConfigs: {
      ...state.resourceSinkConfigs,
      [sinkId]: { ...state.resourceSinkConfigs[sinkId], [resource]: config },
    },
  };
}

function setResourcePartitions(
  state: CreatePipelineModalState,
  action: SetResourcePartitionsAction,
): CreatePipelineModalState {
  const { sinkId, resource, partitions } = action.payload;
  return {
    ...state,
    resourcePartitions: {
      ...state.resourcePartitions,
      [sinkId]: { ...state.resourcePartitions[sinkId], [resource]: partitions },
    },
  };
}

function setName(state: CreatePipelineModalState, action: SetNameAction): CreatePipelineModalState {
  return { ...state, name: action.payload, isNameTouched: true };
}

function setDescription(
  state: CreatePipelineModalState,
  action: SetDescriptionAction,
): CreatePipelineModalState {
  return { ...state, description: action.payload };
}

function setSchedule(
  state: CreatePipelineModalState,
  action: SetScheduleAction,
): CreatePipelineModalState {
  return { ...state, schedule: { ...state.schedule, ...action.payload } };
}

function addNotifier(
  state: CreatePipelineModalState,
  action: AddNotifierAction,
): CreatePipelineModalState {
  return { ...state, notifiers: [...state.notifiers, action.payload] };
}

function updateNotifier(
  state: CreatePipelineModalState,
  action: UpdateNotifierAction,
): CreatePipelineModalState {
  return {
    ...state,
    notifiers: state.notifiers.map((notifier) =>
      notifier.id === action.payload.id ? { ...notifier, ...action.payload.partial } : notifier,
    ),
  };
}

function removeNotifier(
  state: CreatePipelineModalState,
  action: RemoveNotifierAction,
): CreatePipelineModalState {
  return {
    ...state,
    notifiers: state.notifiers.filter((notifier) => notifier.id !== action.payload),
  };
}

function setWorkerConfiguration(
  state: CreatePipelineModalState,
  action: SetWorkerConfigurationAction,
): CreatePipelineModalState {
  return { ...state, workerConfiguration: action.payload };
}

function setFailOnError(
  state: CreatePipelineModalState,
  action: SetFailOnErrorAction,
): CreatePipelineModalState {
  return { ...state, failOnError: action.payload };
}

function setSchemaRules(
  state: CreatePipelineModalState,
  action: SetSchemaRulesAction,
): CreatePipelineModalState {
  return { ...state, schemaRules: action.payload };
}

function goToStep(
  state: CreatePipelineModalState,
  action: GoToStepAction,
): CreatePipelineModalState {
  return { ...state, step: action.payload };
}

function goBack(state: CreatePipelineModalState): CreatePipelineModalState {
  const stepIndex = CREATE_PIPELINE_MODAL_STEP_ORDER.indexOf(state.step);
  return { ...state, step: CREATE_PIPELINE_MODAL_STEP_ORDER[stepIndex - 1] ?? state.step };
}

function goNext(state: CreatePipelineModalState): CreatePipelineModalState {
  const stepIndex = CREATE_PIPELINE_MODAL_STEP_ORDER.indexOf(state.step);
  return { ...state, step: CREATE_PIPELINE_MODAL_STEP_ORDER[stepIndex + 1] ?? state.step };
}

function setSubmitting(
  state: CreatePipelineModalState,
  action: SetSubmittingAction,
): CreatePipelineModalState {
  return { ...state, isSubmitting: action.payload };
}

const createPipelineModalReducer = (
  state: CreatePipelineModalState,
  action: CreatePipelineModalAction,
): CreatePipelineModalState => {
  switch (action.type) {
    case CreatePipelineModalActionType.SELECT_SOURCE:
      return selectSource(state, action);
    case CreatePipelineModalActionType.TOGGLE_SINK:
      return toggleSink(state, action);
    case CreatePipelineModalActionType.SET_ACTIVE_SINK:
      return setActiveSink(state, action);
    case CreatePipelineModalActionType.SET_EXECUTION_MODE:
      return setExecutionMode(state, action);
    case CreatePipelineModalActionType.ADD_RESOURCE:
      return addResource(state, action);
    case CreatePipelineModalActionType.SET_RESOURCE_SELECTION:
      return setResourceSelection(state, action);
    case CreatePipelineModalActionType.SET_RESOURCE_READ_MODE:
      return setResourceReadMode(state, action);
    case CreatePipelineModalActionType.SET_RESOURCE_CURSOR:
      return setResourceCursor(state, action);
    case CreatePipelineModalActionType.SET_RESOURCE_CURSOR_START:
      return setResourceCursorStart(state, action);
    case CreatePipelineModalActionType.SET_RESOURCE_COLUMNS:
      return setResourceColumns(state, action);
    case CreatePipelineModalActionType.SET_RESOURCE_PARTITIONS:
      return setResourcePartitions(state, action);
    case CreatePipelineModalActionType.SET_RESOURCE_WRITE_MODE:
      return setResourceWriteMode(state, action);
    case CreatePipelineModalActionType.SET_RESOURCE_SINK_CONFIG:
      return setResourceSinkConfig(state, action);
    case CreatePipelineModalActionType.SET_SINK_WRITE_MODE:
      return setSinkWriteMode(state, action);
    case CreatePipelineModalActionType.SET_NODE_CONFIG:
      return setNodeConfig(state, action);
    case CreatePipelineModalActionType.SET_NAME:
      return setName(state, action);
    case CreatePipelineModalActionType.SET_DESCRIPTION:
      return setDescription(state, action);
    case CreatePipelineModalActionType.SET_SCHEDULE:
      return setSchedule(state, action);
    case CreatePipelineModalActionType.ADD_NOTIFIER:
      return addNotifier(state, action);
    case CreatePipelineModalActionType.UPDATE_NOTIFIER:
      return updateNotifier(state, action);
    case CreatePipelineModalActionType.REMOVE_NOTIFIER:
      return removeNotifier(state, action);
    case CreatePipelineModalActionType.SET_WORKER_CONFIGURATION:
      return setWorkerConfiguration(state, action);
    case CreatePipelineModalActionType.SET_FAIL_ON_ERROR:
      return setFailOnError(state, action);
    case CreatePipelineModalActionType.SET_SCHEMA_RULES:
      return setSchemaRules(state, action);
    case CreatePipelineModalActionType.GO_TO_STEP:
      return goToStep(state, action);
    case CreatePipelineModalActionType.GO_BACK:
      return goBack(state);
    case CreatePipelineModalActionType.GO_NEXT:
      return goNext(state);
    case CreatePipelineModalActionType.SET_SUBMITTING:
      return setSubmitting(state, action);
  }
};

export default createPipelineModalReducer;
