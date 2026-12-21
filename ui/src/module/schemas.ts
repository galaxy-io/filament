import z from "zod";

import { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import { RunStatus } from "@/gen/ingestion/v1/runs_pb";
import { SortBy, SortOrder } from "@/gen/ingestion/v1/sorting_pb";
import { MetricDimension } from "@/gen/metrics/v1/metrics_pb";

import {
  ObservabilityRefreshInterval,
  ObservabilityRunsView,
  ObservabilityThroughputView,
  ObservabilityTimeframe,
  ObservabilityUsageView,
} from "@/pages/observability/types";
import { PipelineCanvasView } from "@/pages/pipelines/canvas/types";
import { SettingsTeamView } from "@/pages/settings/types";

import { Flow } from "@/module/types";

export const listSearchParamsSchema = z.object({
  q: z.string().optional().catch(undefined),
  sortBy: z.enum(SortBy).optional().catch(undefined),
  sortOrder: z.enum(SortOrder).optional().catch(undefined),
});

export type ListSearchParams = z.infer<typeof listSearchParamsSchema>;

export const filamentLayoutSearchSchema = z.object({
  flow: z.enum(Flow).optional().catch(undefined),
  connectionId: z.string().optional().catch(undefined),
  pipelineId: z.string().optional().catch(undefined),
  connectorKind: z.enum(ConnectorKind).optional().catch(undefined),
  connector: z.string().optional().catch(undefined),
  connectorSearch: z.string().optional().catch(undefined),
  sourceId: z.string().optional().catch(undefined),
  sinkIds: z.array(z.string()).optional().catch(undefined),
  resources: z.array(z.string()).optional().catch(undefined),
  resyncResources: z.array(z.string()).optional().catch(undefined),
  returnFlow: z.literal(Flow.CREATE_PIPELINE).optional().catch(undefined),
  alchemyRequest: z.string().optional().catch(undefined),
  alchemyFunctionId: z.string().optional().catch(undefined),
  alchemyFunctionVersion: z.coerce.string().optional().catch(undefined),
});

export type FilamentLayoutSearch = z.infer<typeof filamentLayoutSearchSchema>;

export type FilamentFlowSeed = Omit<
  FilamentLayoutSearch,
  "flow" | "connectionId" | "alchemyRequest" | "alchemyFunctionId" | "alchemyFunctionVersion"
>;

export const teamSearchSchema = z.object({
  view: z.enum(SettingsTeamView).optional().catch(undefined),
  inviteToken: z.string().optional().catch(undefined),
});

export type TeamSearch = z.infer<typeof teamSearchSchema>;

export const observabilitySearchSchema = z.object({
  timeframe: z.enum(ObservabilityTimeframe).optional().catch(undefined),
  refreshInterval: z.enum(ObservabilityRefreshInterval).optional().catch(undefined),
  runs: z.enum(ObservabilityRunsView).optional().catch(undefined),
  throughput: z.enum(ObservabilityThroughputView).optional().catch(undefined),
  throughputPivot: z.enum(MetricDimension).optional().catch(undefined),
  usage: z.enum(ObservabilityUsageView).optional().catch(undefined),
  usagePivot: z.enum(MetricDimension).optional().catch(undefined),
  statuses: z.array(z.enum(RunStatus)).optional().catch(undefined),
  pipelinesPage: z.coerce.number().int().positive().optional().catch(undefined),
});

export type ObservabilitySearch = z.infer<typeof observabilitySearchSchema>;

export const pipelinesSearchSchema = listSearchParamsSchema;

export type PipelinesSearch = z.infer<typeof pipelinesSearchSchema>;

export const connectionsSearchSchema = listSearchParamsSchema.pick({ q: true });

export type ConnectionsSearch = z.infer<typeof connectionsSearchSchema>;

export const pipelineParamsSchema = z.object({ id: z.string() });

export const pipelineSearchSchema = z.object({
  version: z.coerce.bigint().positive().optional().catch(undefined),
});

export type PipelineSearch = z.infer<typeof pipelineSearchSchema>;

export const pipelineCanvasSearchSchema = z.object({
  node: z.string().optional().catch(undefined),
  resource: z.string().optional().catch(undefined),
  showPanel: z.boolean().optional().catch(undefined),
  showActivity: z.boolean().optional().catch(undefined),
  view: z.enum(PipelineCanvasView).optional().catch(undefined),
  sinks: z.array(z.string()).optional().catch(undefined),
});

export type PipelineCanvasSearch = z.infer<typeof pipelineCanvasSearchSchema>;

export const pipelineSchemaSearchSchema = z.object({
  schemaView: z.enum(["tables", "history"]).optional().catch(undefined),
  schemaSearch: z.string().optional().catch(undefined),
  schemaHistory: z.enum(["all", "proposals", "settings", "runs"]).optional().catch(undefined),
  schemaRun: z.string().min(1).optional().catch(undefined),
});
export type PipelineSchemaSearch = z.infer<typeof pipelineSchemaSearchSchema>;

export const pipelineHistorySearchSchema = z.object({
  runId: z.array(z.string()).optional().catch(undefined),
});

export type PipelineHistorySearch = z.infer<typeof pipelineHistorySearchSchema>;
