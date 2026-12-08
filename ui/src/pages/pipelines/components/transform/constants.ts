import {
  ArrowLineDownIcon,
  ArrowLineUpIcon,
  ArrowsDownUpIcon,
  ArrowsLeftRightIcon,
  ArrowsMergeIcon,
  CalendarBlankIcon,
  CalendarDotIcon,
  CalendarDotsIcon,
  CalendarIcon,
  CircleDashedIcon,
  DivideIcon,
  EqualsIcon,
  EraserIcon,
  FingerprintIcon,
  GreaterThanIcon,
  GreaterThanOrEqualIcon,
  HashIcon,
  IntersectIcon,
  LessThanIcon,
  LessThanOrEqualIcon,
  LinkSimpleIcon,
  MagnifyingGlassIcon,
  MinusIcon,
  NotEqualsIcon,
  PencilLineIcon,
  type Icon as PhosphorIcon,
  PlusIcon,
  PlusMinusIcon,
  ProhibitIcon,
  RulerIcon,
  ScissorsIcon,
  SelectionIcon,
  TextAaIcon,
  TextAUnderlineIcon,
  TextTIcon,
  ToggleLeftIcon,
  UniteIcon,
  XIcon,
} from "@phosphor-icons/react";

import { TextVariant } from "@galaxy-io/dls/text/Text";
import type { Space } from "@galaxy-io/dls/theme/enums";

import type { TransformFunction } from "@/gen/ingestion/v1/transformations_pb";

import {
  type TransformAction,
  TransformActionKind,
  TransformConditionJoin,
  TransformLiteralKind,
  TransformResultKind,
  TransformStepKind,
} from "@/pages/pipelines/components/transform/types";

export const TRANSFORM_HANDLE = 28;
export const TRANSFORM_GUTTER = 36;
export const TRANSFORM_COND_GUTTER = 56;
export const TRANSFORM_ACTION = 32;
export const TRANSFORM_ADD_ROW = 24;
export const TRANSFORM_MARKER_SIZE = 14;
export const TRANSFORM_GAP: Space = 8;
export const TRANSFORM_BOX_PAD: Space = 8;
export const TRANSFORM_HEADER_PADDING_X: Space = 12;
export const TRANSFORM_HEADER_PADDING_Y: Space = 8;
export const TRANSFORM_SELECT_SEARCH_THRESHOLD = 8;
export const TRANSFORM_YAML_ASIDE_WIDTH = 360;
export const TRANSFORM_YAML_ASIDE_MIN_HEIGHT = 200;
export const TRANSFORM_YAML_ASIDE_INSET = { top: 0, right: 0, bottom: 0, left: 0 };
export const TRANSFORM_DRAG_DISTANCE = 4;
export const TRANSFORM_NEW_COLUMN_SUFFIX = "_v2";
export const TRANSFORM_RAW_STEP_LABEL = "Defined outside the builder";
export const TRANSFORM_ALCHEMY_FUNCTIONS_PATH = "functions";
export const TRANSFORM_ALCHEMY_WORKBENCH_PATH = "workbench";
export const TRANSFORM_ALCHEMY_WORKBENCH_FILE_PARAM = "file";
export const TRANSFORM_ALCHEMY_WORKBENCH_SOURCE_PREFIX = "source:";
export const TRANSFORM_ALCHEMY_RETURN_CHANNEL = "filament:alchemy-return";
export const TRANSFORM_ALCHEMY_RETURN_LABEL = "Filament";
export const TRANSFORM_ALCHEMY_REQUEST_PARAM = "alchemyRequest";
export const TRANSFORM_ALCHEMY_NEW_FUNCTION_OPTION_ID = "alchemy:new-function";
export const TRANSFORM_ALCHEMY_UPDATE_VERSION_OPTION_ID = "alchemy:update-version";
export const TRANSFORM_ALCHEMY_RUNTIME_ICON_SIZE = 14;
export const TRANSFORM_ALCHEMY_LOGO_HEIGHT = 12;

export const TRANSFORM_LITERAL_KINDS = Object.values(TransformLiteralKind);

export const TRANSFORM_LITERAL_KIND_TO_LABEL_MAP: Record<TransformLiteralKind, string> = {
  [TransformLiteralKind.STRING]: "Set text",
  [TransformLiteralKind.NUMBER]: "Set number",
  [TransformLiteralKind.BOOLEAN]: "Set true/false",
};
export const TRANSFORM_LITERAL_KIND_TO_PLACEHOLDER_MAP: Record<TransformLiteralKind, string> = {
  [TransformLiteralKind.STRING]: "Enter text",
  [TransformLiteralKind.NUMBER]: "Enter a number",
  [TransformLiteralKind.BOOLEAN]: "Choose true or false",
};
export const TRANSFORM_LITERAL_KIND_TO_ICON_MAP: Record<TransformLiteralKind, PhosphorIcon> = {
  [TransformLiteralKind.STRING]: TextTIcon,
  [TransformLiteralKind.NUMBER]: HashIcon,
  [TransformLiteralKind.BOOLEAN]: ToggleLeftIcon,
};

export const TRANSFORM_STEP_KIND_TO_ACTION_MAP: Record<
  TransformStepKind.RENAME | TransformStepKind.DROP | TransformStepKind.ALCHEMY,
  TransformAction
> = {
  [TransformStepKind.RENAME]: { kind: TransformActionKind.RENAME },
  [TransformStepKind.DROP]: { kind: TransformActionKind.DROP },
  [TransformStepKind.ALCHEMY]: { kind: TransformActionKind.ALCHEMY },
};

export const TRANSFORM_CONDITION_JOIN_TO_OPPOSITE_MAP: Record<
  TransformConditionJoin,
  TransformConditionJoin
> = {
  [TransformConditionJoin.AND]: TransformConditionJoin.OR,
  [TransformConditionJoin.OR]: TransformConditionJoin.AND,
};

export const TRANSFORM_FUNCTION_TO_ICON_MAP = new Map<TransformFunction["name"], PhosphorIcon>([
  ["add", PlusIcon],
  ["sub", MinusIcon],
  ["mul", XIcon],
  ["div", DivideIcon],
  ["eq", EqualsIcon],
  ["neq", NotEqualsIcon],
  ["gt", GreaterThanIcon],
  ["gte", GreaterThanOrEqualIcon],
  ["lt", LessThanIcon],
  ["lte", LessThanOrEqualIcon],
  ["to_date", CalendarBlankIcon],
  ["lower", TextAaIcon],
  ["upper", TextAUnderlineIcon],
  ["trim", EraserIcon],
  ["length", RulerIcon],
  ["replace", ArrowsLeftRightIcon],
  ["substring", ScissorsIcon],
  ["concat", LinkSimpleIcon],
  ["regex_match", MagnifyingGlassIcon],
  ["regex_extract", SelectionIcon],
  ["regex_replace", PencilLineIcon],
  ["md5", FingerprintIcon],
  ["sha1", FingerprintIcon],
  ["sha256", FingerprintIcon],
  ["sha512", FingerprintIcon],
  ["abs", PlusMinusIcon],
  ["floor", ArrowLineDownIcon],
  ["ceil", ArrowLineUpIcon],
  ["round", ArrowsDownUpIcon],
  ["and", IntersectIcon],
  ["or", UniteIcon],
  ["not", ProhibitIcon],
  ["is_null", CircleDashedIcon],
  ["coalesce", ArrowsMergeIcon],
  ["year", CalendarIcon],
  ["month", CalendarDotsIcon],
  ["day", CalendarDotIcon],
]);

export const TRANSFORM_INTEGER_TYPES = new Set(["int16", "int32", "int64"]);
export const TRANSFORM_NUMBER_TYPES = new Set([
  ...TRANSFORM_INTEGER_TYPES,
  "float32",
  "float64",
  "decimal",
]);

export const TRANSFORM_RESULT_KIND_TO_SIGN_MAP: Record<TransformResultKind, string> = {
  [TransformResultKind.ADD]: "+",
  [TransformResultKind.REPLACE]: "~",
  [TransformResultKind.REMOVE]: "−",
};

export const TRANSFORM_RESULT_KIND_TO_TEXT_VARIANT_MAP: Record<TransformResultKind, TextVariant> = {
  [TransformResultKind.ADD]: TextVariant.SUCCESS,
  [TransformResultKind.REPLACE]: TextVariant.WARNING,
  [TransformResultKind.REMOVE]: TextVariant.ERROR,
};

export const TRANSFORM_PLACEHOLDER_COLUMN = "a column";
export const TRANSFORM_PLACEHOLDER_VALUE = "a value";
export const TRANSFORM_PLACEHOLDER_FUNCTION = "a function";
