import { create } from "@bufbuild/protobuf";

import {
  ConnectorKind,
  ExecutionMode,
  ReadMode,
  ReplicationMode,
} from "@/gen/ingestion/v1/common_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import type { WebhookSpec } from "@/gen/ingestion/v1/connectors_pb";
import {
  type CreatePipelineNotifierRequest,
  CreatePipelineNotifierRequestSchema,
} from "@/gen/ingestion/v1/notifiers_pb";
import {
  type CreatePipelineRequest,
  CreatePipelineRequestSchema,
  type CreatePipelineVersionRequest,
  CreatePipelineVersionRequestSchema,
  type Pipeline,
  type PipelineEdge,
  PipelineEdgeSchema,
  PipelineGraphSchema,
  type PipelineNode,
  PipelineNodeSchema,
  type ResourceColumnSelection,
  type ResourceCursorConfig,
  ResourceCursorConfigSchema,
  type ResourcePartitionSelection,
} from "@/gen/ingestion/v1/pipelines_pb";

import type {
  CreatePipelineModalResourceRow,
  CreatePipelineModalSinkRow,
  CreatePipelineModalState,
} from "@/pages/pipelines/components/create/types";
import type { PipelineNodeConfig } from "@/pages/pipelines/components/node/types";
import type { PipelineNotifierState } from "@/pages/pipelines/components/notifier/types";
import { mapPipelineNotifierStateToInput } from "@/pages/pipelines/components/notifier/utils";
import {
  createResourceColumnSelections,
  createResourcePartitionSelections,
  createResourceSinkConfigs,
} from "@/pages/pipelines/components/resource/utils";
import { applyPipelineSchemaRules } from "@/pages/pipelines/components/schema/rules";
import type { PipelineSchemaRules } from "@/pages/pipelines/components/schema/types";
import { parseWorkerConfiguration } from "@/pages/pipelines/components/worker/utils";

const createNodes = (
  sourceConnection: Connection | null,
  sinks: CreatePipelineModalSinkRow[],
  nodeConfigs: Record<Connection["id"], PipelineNodeConfig>,
): PipelineNode[] => {
  if (!sourceConnection) return [];
  return [
    create(PipelineNodeSchema, {
      id: sourceConnection.id,
      kind: ConnectorKind.SOURCE,
      connectionId: sourceConnection.id,
      config: nodeConfigs[sourceConnection.id],
    }),
    ...sinks.map((sink) =>
      create(PipelineNodeSchema, {
        id: sink.connection.id,
        kind: ConnectorKind.SINK,
        connectionId: sink.connection.id,
        config: nodeConfigs[sink.connection.id],
      }),
    ),
  ];
};

const createCursors = (
  rows: CreatePipelineModalResourceRow[],
  readMode: ReadMode,
): ResourceCursorConfig[] => {
  if (readMode !== ReadMode.INCREMENTAL) return [];
  return rows
    .filter((row) => !row.managedIncremental && !!row.cursorField)
    .map((row) =>
      create(ResourceCursorConfigSchema, {
        resource: row.name,
        field: row.cursorField,
        start: row.cursorStart,
        lookbackSeconds: 0n,
      }),
    );
};

const createColumns = (row: CreatePipelineModalResourceRow): ResourceColumnSelection[] =>
  row.isColumnSelectable
    ? createResourceColumnSelections({
        resource: row.name,
        selected: row.selectedColumns,
        columns: row.columns,
      })
    : [];

const createPartitions = (
  row: CreatePipelineModalResourceRow,
  readMode: ReadMode,
): ResourcePartitionSelection[] =>
  readMode === ReadMode.INCREMENTAL
    ? []
    : createResourcePartitionSelections({
        resource: row.name,
        selected: row.selectedPartitions,
        partitions: row.partitions,
      });

const createSinkEdges = ({
  sourceId,
  rows,
  sink,
  hasReadLevers,
  webhook,
}: {
  sourceId: PipelineNode["id"];
  rows: CreatePipelineModalResourceRow[];
  sink: CreatePipelineModalSinkRow;
  hasReadLevers: boolean;
  webhook: WebhookSpec | undefined;
}): PipelineEdge[] =>
  rows
    .filter((row) => row.isSelected)
    .map((row) => {
      const isBounded =
        hasReadLevers && !(webhook?.splitsExecution && webhook.resources.includes(row.name));
      const readMode = isBounded ? row.readMode : ReadMode.UNSPECIFIED;
      return create(PipelineEdgeSchema, {
        fromNode: sourceId,
        resource: row.name,
        toNode: sink.connection.id,
        readMode,
        writeMode: hasReadLevers ? row.writeMode : sink.writeMode,
        cursors: isBounded ? createCursors([row], readMode) : [],
        columns: createColumns(row),
        partitions: createPartitions(row, readMode),
        sinkConfigs: createResourceSinkConfigs({ resource: row.name, config: row.sinkConfig }),
      });
    });

const createEdges = ({
  sourceConnection,
  rowsBySink,
  sinks,
  hasReadLevers,
  webhook,
}: {
  sourceConnection: Connection | null;
  rowsBySink: Record<Connection["id"], CreatePipelineModalResourceRow[]>;
  sinks: CreatePipelineModalSinkRow[];
  hasReadLevers: boolean;
  webhook: WebhookSpec | undefined;
}): PipelineEdge[] => {
  if (!sourceConnection) return [];
  return sinks.flatMap((sink) =>
    createSinkEdges({
      sourceId: sourceConnection.id,
      rows: rowsBySink[sink.connection.id] ?? [],
      sink,
      hasReadLevers,
      webhook,
    }),
  );
};

export const mapCreatePipelineStateToVersionRequest = ({
  sourceConnection,
  rowsBySink,
  sinks,
  nodeConfigs,
  replication,
  executionMode,
  pipelineId,
  webhook,
  schemaRules,
  schemaNodeIds,
}: {
  sourceConnection: Connection | null;
  rowsBySink: Record<Connection["id"], CreatePipelineModalResourceRow[]>;
  sinks: CreatePipelineModalSinkRow[];
  nodeConfigs: Record<Connection["id"], PipelineNodeConfig>;
  replication: ReplicationMode;
  executionMode: ExecutionMode;
  pipelineId: Pipeline["id"];
  webhook: WebhookSpec | undefined;
  schemaRules: PipelineSchemaRules;
  schemaNodeIds: Set<Connection["id"]>;
}): CreatePipelineVersionRequest =>
  create(CreatePipelineVersionRequestSchema, {
    pipelineId,
    graph: applyPipelineSchemaRules({
      rules: schemaRules,
      nodeIds: schemaNodeIds,
      resources: Object.values(rowsBySink)[0]?.map((row) => row.name) ?? [],
      graph: create(PipelineGraphSchema, {
        nodes: createNodes(sourceConnection, sinks, nodeConfigs),
        edges: createEdges({
          sourceConnection,
          rowsBySink,
          sinks,
          hasReadLevers:
            replication !== ReplicationMode.CDC && executionMode !== ExecutionMode.CONTINUOUS,
          webhook,
        }),
      }),
    }),
  });

export const mapCreatePipelineStateToRequest = (
  state: CreatePipelineModalState,
  name: Pipeline["name"],
): CreatePipelineRequest =>
  create(CreatePipelineRequestSchema, {
    executionMode: state.executionMode,
    name: name.trim(),
    description: state.description.trim(),
    schedule:
      state.executionMode !== ExecutionMode.CONTINUOUS && state.schedule.isEnabled
        ? {
            cron: state.schedule.cron.trim(),
            timezone: state.schedule.timezone,
            isEnabled: true,
          }
        : undefined,
    workerConfiguration: parseWorkerConfiguration(state.workerConfiguration).configuration,
    failOnError: state.failOnError,
  });

export const mapCreatePipelineNotifierToRequest = (
  notifier: PipelineNotifierState,
  pipelineId: Pipeline["id"],
): CreatePipelineNotifierRequest =>
  create(CreatePipelineNotifierRequestSchema, {
    pipelineId,
    notifier: mapPipelineNotifierStateToInput(notifier),
  });
