import type { Icon as PhosphorIcon } from "@phosphor-icons/react";
import { EyeIcon, LightningIcon, LockIcon } from "@phosphor-icons/react";

import {
  type PipelineSchemaAlternative,
  PipelineSchemaChangeKind,
  PipelineSchemaMode,
  type PipelineSchemaRules,
} from "@/pages/pipelines/components/schema/types";

export const PIPELINE_SCHEMA_HEADER = "Schema changes";

export const PIPELINE_SCHEMA_CONNECTORS = ["postgres", "mysql"];

export const PIPELINE_SCHEMA_POLICY_FIELD = "schema_evolution";

export const PIPELINE_SCHEMA_POLICY_DISABLED = "disabled";

export const PIPELINE_SCHEMA_OPEN_STATES = ["pending", "blocked"];

export const PIPELINE_SCHEMA_PREPARED_OUTCOME = "prepared";

export const PIPELINE_SCHEMA_MATCH_ALL_PATTERN = "*";

export const PIPELINE_SCHEMA_MODES = Object.values(PipelineSchemaMode);

export const PIPELINE_SCHEMA_DEFAULT_RULES: PipelineSchemaRules = {
  mode: PipelineSchemaMode.ASK,
  isHourly: true,
};

export const PIPELINE_SCHEMA_MODE_TO_POLICY_MAP: Record<PipelineSchemaMode, string> = {
  [PipelineSchemaMode.AUTO]: "safe_widen",
  [PipelineSchemaMode.ASK]: "safe_widen",
  [PipelineSchemaMode.NEVER]: "strict",
};

export const PIPELINE_SCHEMA_MODE_TO_ICON_MAP: Record<PipelineSchemaMode, PhosphorIcon> = {
  [PipelineSchemaMode.AUTO]: LightningIcon,
  [PipelineSchemaMode.ASK]: EyeIcon,
  [PipelineSchemaMode.NEVER]: LockIcon,
};

export const PIPELINE_SCHEMA_MODE_TO_LABEL_MAP: Record<PipelineSchemaMode, string> = {
  [PipelineSchemaMode.AUTO]: "Apply automatically",
  [PipelineSchemaMode.ASK]: "Ask first",
  [PipelineSchemaMode.NEVER]: "Never change",
};

export const PIPELINE_SCHEMA_MODE_TO_DESCRIPTION_MAP: Record<PipelineSchemaMode, string> = {
  [PipelineSchemaMode.AUTO]: "Keeps the destination in step",
  [PipelineSchemaMode.ASK]: "Waits for your approval",
  [PipelineSchemaMode.NEVER]: "Leaves the destination as is",
};

export const PIPELINE_SCHEMA_MODE_TO_DETAILS_MAP: Record<PipelineSchemaMode, string> = {
  [PipelineSchemaMode.AUTO]: "New columns and wider types are applied on the next run.",
  [PipelineSchemaMode.ASK]: "The table pauses and you approve each change before it is applied.",
  [PipelineSchemaMode.NEVER]: "Nothing is applied. A table whose columns change pauses.",
};

export const PIPELINE_SCHEMA_CHANGE_KIND_TO_LABEL_MAP: Record<PipelineSchemaChangeKind, string> = {
  [PipelineSchemaChangeKind.COLUMN_ADDED]: "New column",
  [PipelineSchemaChangeKind.COLUMN_REMOVED]: "Removed, keep in destination",
  [PipelineSchemaChangeKind.TYPE_WIDENED]: "Wider type",
  [PipelineSchemaChangeKind.TYPE_CHANGED]: "Type changed",
  [PipelineSchemaChangeKind.KEY_CHANGED]: "Primary key changed",
  [PipelineSchemaChangeKind.TABLE_ADDED]: "New table",
  [PipelineSchemaChangeKind.OTHER]: "Table definition changed",
};

export const PIPELINE_SCHEMA_CHANGE_KIND_TO_ALTERNATIVE_MAP: Partial<
  Record<PipelineSchemaChangeKind, PipelineSchemaAlternative>
> = {
  [PipelineSchemaChangeKind.COLUMN_ADDED]: {
    action: "Exclude column",
    undoAction: "Add column",
  },
  [PipelineSchemaChangeKind.TYPE_WIDENED]: {
    action: "Keep current type",
    undoAction: "Widen type",
  },
  [PipelineSchemaChangeKind.TABLE_ADDED]: {
    action: "Exclude table",
    undoAction: "Copy table",
  },
};

export const PIPELINE_SCHEMA_REVIEW_ROW_HEIGHT = 48;
export const PIPELINE_SCHEMA_REVIEW_GROUP_HEIGHT = 32;
export const PIPELINE_SCHEMA_REVIEW_NAME_WIDTH = 200;

export const PIPELINE_SCHEMA_REVIEW_TITLE = "Review schema changes";

export const PIPELINE_SCHEMA_UNSAVED_HINT = "Save or undo your edits first";

export const PIPELINE_SCHEMA_RULES_TILE_SIZE = 24;
