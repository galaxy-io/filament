import type { Space } from "@galaxy-io/dls/theme/enums";

import { PipelineSchemaChangeKind } from "@/pages/pipelines/components/schema/types";
import {
  type PipelineHistorySchemaPhrase,
  PipelineHistorySchemaState,
  type PipelineHistorySettledState,
} from "@/pages/pipelines/history/types";

export const PIPELINE_HISTORY_RUN_TABLE_COLUMN_WIDTH_STATUS = 130;
export const PIPELINE_HISTORY_RUN_TABLE_COLUMN_WIDTH_STARTED = 250;
export const PIPELINE_HISTORY_RUN_TABLE_COLUMN_MIN_WIDTH_SCHEMA = 180;
export const PIPELINE_HISTORY_RUN_TABLE_COLUMN_WIDTH_VERSION = 160;
export const PIPELINE_HISTORY_RUN_TABLE_COLUMN_WIDTH_RECORDS = 110;
export const PIPELINE_HISTORY_RUN_TABLE_COLUMN_WIDTH_VOLUME = 120;
export const PIPELINE_HISTORY_RUN_TABLE_COLUMN_WIDTH_DURATION = 110;

export const PIPELINE_HISTORY_RUN_INFO_LOADING_WIDTH = 240;
export const PIPELINE_HISTORY_RUN_INFO_TABLE_INSET: Space = 4;
export const PIPELINE_HISTORY_RUN_INFO_COLUMN_WIDTH_SINK =
  PIPELINE_HISTORY_RUN_TABLE_COLUMN_WIDTH_VERSION - 2 * PIPELINE_HISTORY_RUN_INFO_TABLE_INSET;

export const PIPELINE_HISTORY_RUN_INFO_ALTERED_TOOLTIP_MIN_WIDTH = 240;
export const PIPELINE_HISTORY_RUN_INFO_RESOURCE_PATH_HEIGHT = 16;
export const PIPELINE_HISTORY_RUN_INFO_RESOURCE_PATH_LABEL_MIN_WIDTH = 40;
export const PIPELINE_HISTORY_RUN_INFO_CONNECTION_TAG_PATTERN = /^\[([^\]]+)\]\s+(\S.*)$/;

export const PIPELINE_HISTORY_SCHEMA_STATES = Object.values(PipelineHistorySchemaState);

export const PIPELINE_HISTORY_SCHEMA_STATE_TO_LABEL_MAP: Record<
  PipelineHistorySchemaState,
  string
> = {
  [PipelineHistorySchemaState.OPEN]: "to review",
  [PipelineHistorySchemaState.APPLIED]: "applied",
  [PipelineHistorySchemaState.DECLINED]: "not applied",
};

export const PIPELINE_HISTORY_SCHEMA_DEFAULT_PHRASE: PipelineHistorySchemaPhrase = {
  noun: "column",
  verb: "changed",
};

export const PIPELINE_HISTORY_SCHEMA_STATE_TO_KIND_TO_PHRASE_MAP: Record<
  PipelineHistorySettledState,
  Record<PipelineSchemaChangeKind, PipelineHistorySchemaPhrase>
> = {
  [PipelineHistorySchemaState.APPLIED]: {
    [PipelineSchemaChangeKind.COLUMN_ADDED]: { noun: "column", verb: "added" },
    [PipelineSchemaChangeKind.COLUMN_REMOVED]: { noun: "column", verb: "removed" },
    [PipelineSchemaChangeKind.TYPE_WIDENED]: { noun: "column", verb: "widened" },
    [PipelineSchemaChangeKind.TYPE_CHANGED]: PIPELINE_HISTORY_SCHEMA_DEFAULT_PHRASE,
    [PipelineSchemaChangeKind.KEY_CHANGED]: PIPELINE_HISTORY_SCHEMA_DEFAULT_PHRASE,
    [PipelineSchemaChangeKind.TABLE_ADDED]: { noun: "table", verb: "added" },
    [PipelineSchemaChangeKind.OTHER]: PIPELINE_HISTORY_SCHEMA_DEFAULT_PHRASE,
  },
  [PipelineHistorySchemaState.DECLINED]: {
    [PipelineSchemaChangeKind.COLUMN_ADDED]: { noun: "column", verb: "excluded" },
    [PipelineSchemaChangeKind.COLUMN_REMOVED]: { noun: "column", verb: "kept" },
    [PipelineSchemaChangeKind.TYPE_WIDENED]: { noun: "type", verb: "kept" },
    [PipelineSchemaChangeKind.TYPE_CHANGED]: { noun: "type", verb: "kept" },
    [PipelineSchemaChangeKind.KEY_CHANGED]: PIPELINE_HISTORY_SCHEMA_DEFAULT_PHRASE,
    [PipelineSchemaChangeKind.TABLE_ADDED]: { noun: "table", verb: "excluded" },
    [PipelineSchemaChangeKind.OTHER]: PIPELINE_HISTORY_SCHEMA_DEFAULT_PHRASE,
  },
};
