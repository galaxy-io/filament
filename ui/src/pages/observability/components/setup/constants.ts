import { create } from "@bufbuild/protobuf";
import type { Icon as PhosphorIcon } from "@phosphor-icons/react";
import { DatabaseIcon, FlowArrowIcon, TrayArrowDownIcon } from "@phosphor-icons/react";

import { JustifyContent } from "@galaxy-io/dls/layout/Flex";

import { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import { ListConnectionsRequestSchema } from "@/gen/ingestion/v1/connections_pb";
import { ListPipelinesRequestSchema } from "@/gen/ingestion/v1/pipelines_pb";

import { PIPELINE_CREATE_TITLE } from "@/components/pipelines/constants";

import type { OBSERVABILITY_PIPELINES_COLUMN_TO_ALIGN_MAP } from "@/pages/observability/components/pipelines/constants";
import { ObservabilityPipelinesColumn } from "@/pages/observability/components/pipelines/types";
import {
  ObservabilitySetupGhostChartMark,
  type ObservabilitySetupGhostTableRowConfig,
  type ObservabilitySetupGhostTileConfig,
  ObservabilitySetupStep,
  type ObservabilitySetupStepToConnection,
} from "@/pages/observability/components/setup/types";

import type { FilamentFlowSeed } from "@/module/schemas";
import { Flow } from "@/module/types";

export const OBSERVABILITY_SETUP_STEP_ORDER: ObservabilitySetupStep[] = [
  ObservabilitySetupStep.SOURCE,
  ObservabilitySetupStep.SINK,
  ObservabilitySetupStep.PIPELINE,
];

export const OBSERVABILITY_SETUP_STEP_TO_PREFIX_MAP: Record<ObservabilitySetupStep, string> = {
  [ObservabilitySetupStep.SOURCE]: "Move data from",
  [ObservabilitySetupStep.SINK]: "to",
  [ObservabilitySetupStep.PIPELINE]: "with a",
};

export const OBSERVABILITY_SETUP_STEP_TO_LABEL_MAP: Record<ObservabilitySetupStep, string> = {
  [ObservabilitySetupStep.SOURCE]: "Choose a source",
  [ObservabilitySetupStep.SINK]: "Choose a sink",
  [ObservabilitySetupStep.PIPELINE]: PIPELINE_CREATE_TITLE,
};

export const OBSERVABILITY_SETUP_STEP_TO_ICON_MAP: Record<ObservabilitySetupStep, PhosphorIcon> = {
  [ObservabilitySetupStep.SOURCE]: DatabaseIcon,
  [ObservabilitySetupStep.SINK]: TrayArrowDownIcon,
  [ObservabilitySetupStep.PIPELINE]: FlowArrowIcon,
};

export const OBSERVABILITY_SETUP_STEP_TO_FLOW_MAP: Record<ObservabilitySetupStep, Flow> = {
  [ObservabilitySetupStep.SOURCE]: Flow.CREATE_CONNECTION,
  [ObservabilitySetupStep.SINK]: Flow.CREATE_CONNECTION,
  [ObservabilitySetupStep.PIPELINE]: Flow.CREATE_PIPELINE,
};

export const OBSERVABILITY_SETUP_STEP_TO_FLOW_SEED_MAP: Record<
  ObservabilitySetupStep,
  (stepToConnection: ObservabilitySetupStepToConnection) => FilamentFlowSeed
> = {
  [ObservabilitySetupStep.SOURCE]: () => ({ connectorKind: ConnectorKind.SOURCE }),
  [ObservabilitySetupStep.SINK]: () => ({ connectorKind: ConnectorKind.SINK }),
  [ObservabilitySetupStep.PIPELINE]: ({
    [ObservabilitySetupStep.SOURCE]: source,
    [ObservabilitySetupStep.SINK]: sink,
  }) => ({ sourceId: source?.id, sinkIds: sink && [sink.id] }),
};

export const OBSERVABILITY_SETUP_DOCS_PATH = "/pages/how-to/first-pipeline";

const OBSERVABILITY_SETUP_EXISTS_PAGINATION = { pageSize: 1 };

export const OBSERVABILITY_SETUP_SOURCES_INPUT = create(ListConnectionsRequestSchema, {
  kind: ConnectorKind.SOURCE,
  pagination: OBSERVABILITY_SETUP_EXISTS_PAGINATION,
});

export const OBSERVABILITY_SETUP_SINKS_INPUT = create(ListConnectionsRequestSchema, {
  kind: ConnectorKind.SINK,
  pagination: OBSERVABILITY_SETUP_EXISTS_PAGINATION,
});

export const OBSERVABILITY_SETUP_PIPELINES_INPUT = create(ListPipelinesRequestSchema, {
  includeDeleted: true,
  pagination: OBSERVABILITY_SETUP_EXISTS_PAGINATION,
});

export const OBSERVABILITY_SETUP_GHOST_BAR_GAP = 4;
export const OBSERVABILITY_SETUP_GHOST_ACTIONS_WIDTH = 72;
export const OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX_WIDTH = 360;
export const OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX_HEIGHT = 100;
export const OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX = `0 0 ${OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX_WIDTH} ${OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX_HEIGHT}`;

export const OBSERVABILITY_SETUP_GHOST_TILES: ObservabilitySetupGhostTileConfig[] = [
  {
    labelWidth: 32,
    valueWidth: 40,
    unitWidth: 56,
    mark: ObservabilitySetupGhostChartMark.BAR,
    series: [
      [
        38, 52, 30, 64, 46, 58, 34, 72, 50, 42, 66, 36, 54, 60, 40, 70, 48, 32, 62, 44, 56, 38, 68,
        50,
      ],
    ],
  },
  {
    labelWidth: 64,
    valueWidth: 56,
    unitWidth: 48,
    mark: ObservabilitySetupGhostChartMark.AREA,
    series: [[30, 34, 28, 40, 36, 46, 42, 50, 44, 56, 48, 52, 46, 58, 54, 62]],
  },
  {
    labelWidth: 40,
    valueWidth: 48,
    unitWidth: 40,
    mark: ObservabilitySetupGhostChartMark.LINE,
    series: [
      [20, 22, 20, 25, 23, 27, 30, 28, 32, 35, 33, 38, 36, 40, 38, 43],
      [12, 14, 13, 16, 15, 18, 17, 20, 19, 22, 21, 24, 23, 25, 24, 27],
      [6, 7, 6, 8, 8, 9, 10, 9, 11, 12, 11, 13, 13, 14, 13, 15],
    ],
  },
];

export const OBSERVABILITY_SETUP_GHOST_TABLE_TITLE_WIDTH = 72;
export const OBSERVABILITY_SETUP_GHOST_TABLE_RECORDS_WIDTH = 40;
export const OBSERVABILITY_SETUP_GHOST_TABLE_SINK_SLOTS = [0, 1, 2];

export const OBSERVABILITY_SETUP_GHOST_TABLE_COLUMN_TO_HEADER_WIDTH_MAP: Record<
  ObservabilityPipelinesColumn,
  number
> = {
  [ObservabilityPipelinesColumn.FLOW]: 32,
  [ObservabilityPipelinesColumn.PIPELINE]: 48,
  [ObservabilityPipelinesColumn.RUNS]: 72,
  [ObservabilityPipelinesColumn.LAST_RUN]: 48,
  [ObservabilityPipelinesColumn.RECORDS]: 48,
};

export const OBSERVABILITY_SETUP_GHOST_TABLE_ALIGN_TO_JUSTIFY_MAP: Record<
  (typeof OBSERVABILITY_PIPELINES_COLUMN_TO_ALIGN_MAP)[ObservabilityPipelinesColumn],
  JustifyContent
> = {
  left: JustifyContent.START,
  right: JustifyContent.END,
};

export const OBSERVABILITY_SETUP_GHOST_TABLE_ROWS: ObservabilitySetupGhostTableRowConfig[] = [
  { sinkCount: 1, nameWidth: 112, lastRunWidth: 48 },
  { sinkCount: 2, nameWidth: 136, lastRunWidth: 40 },
  { sinkCount: 1, nameWidth: 96, lastRunWidth: 56 },
  { sinkCount: 1, nameWidth: 152, lastRunWidth: 48 },
  { sinkCount: 3, nameWidth: 120, lastRunWidth: 40 },
  { sinkCount: 1, nameWidth: 88, lastRunWidth: 56 },
  { sinkCount: 2, nameWidth: 144, lastRunWidth: 48 },
  { sinkCount: 1, nameWidth: 104, lastRunWidth: 40 },
  { sinkCount: 1, nameWidth: 128, lastRunWidth: 56 },
  { sinkCount: 2, nameWidth: 92, lastRunWidth: 48 },
  { sinkCount: 1, nameWidth: 140, lastRunWidth: 40 },
  { sinkCount: 1, nameWidth: 116, lastRunWidth: 56 },
];
