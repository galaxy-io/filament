import { create } from "@bufbuild/protobuf";
import { match } from "ts-pattern";

import { formatDate } from "@galaxy-io/dls/utils/format";

import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";
import { RunStatus } from "@/gen/ingestion/v1/runs_pb";
import {
  type Metric,
  MetricDimension,
  type MetricFilter,
  MetricFilterSchema,
  MetricGranularity,
  type QueryTimeseriesRequest,
  QueryTimeseriesRequestSchema,
  type TimeseriesPoint,
} from "@/gen/metrics/v1/metrics_pb";

import { isPipelineRunBlocked } from "@/components/runs/utils";

import {
  OBSERVABILITY_DAY_BUCKET_MIDPOINT_MS,
  OBSERVABILITY_GRANULARITY_TO_DURATION_MS_MAP,
  OBSERVABILITY_HOUR_MS,
  OBSERVABILITY_SCROLL_END_TOLERANCE_PX,
  OBSERVABILITY_TIMEFRAME_TO_QUERY_MAP,
  OBSERVABILITY_WHEEL_LINE_PX,
} from "@/pages/observability/constants";
import {
  ObservabilityPipelineHealth,
  type ObservabilityTimeframe,
} from "@/pages/observability/types";

import { isRunActive } from "@/utils/runs";

export const formatBucketKey = (bucketStartMs: TimeseriesPoint["bucketStartMs"]) =>
  bucketStartMs.toString();

const formatHourBucketLabel = (bucketKey: string) =>
  formatDate(Number(bucketKey), { style: "time", hour12: false });

const formatDayBucketLabel = (bucketKey: string) => {
  const date = new Date(Number(bucketKey) + OBSERVABILITY_DAY_BUCKET_MIDPOINT_MS);
  return `${(date.getMonth() + 1).toString().padStart(2, "0")}/${date.getDate().toString().padStart(2, "0")}`;
};

export const getBucketLabelFormatter = (granularity: MetricGranularity) =>
  match(granularity)
    .with(MetricGranularity.DAY, () => formatDayBucketLabel)
    .otherwise(() => formatHourBucketLabel);

export const getBucketStart = (granularity: MetricGranularity, date: Date) =>
  match(granularity)
    .with(
      MetricGranularity.DAY,
      () => new Date(date.getFullYear(), date.getMonth(), date.getDate()),
    )
    .otherwise(
      () => new Date(date.getFullYear(), date.getMonth(), date.getDate(), date.getHours()),
    );

export const getBucketOffset = (granularity: MetricGranularity, start: Date, index: number) =>
  match(granularity)
    .with(MetricGranularity.DAY, () =>
      new Date(start.getFullYear(), start.getMonth(), start.getDate() + index).getTime(),
    )
    .otherwise(() => start.getTime() + index * OBSERVABILITY_HOUR_MS);

export const getObservabilityBucketCount = (timeframe: ObservabilityTimeframe) => {
  const { durationMs, granularity } = OBSERVABILITY_TIMEFRAME_TO_QUERY_MAP[timeframe];
  return Math.round(durationMs / OBSERVABILITY_GRANULARITY_TO_DURATION_MS_MAP[granularity]);
};

export const createTimeframeSince = (
  timeframe: ObservabilityTimeframe,
  bucketStartMs: number,
): bigint => {
  const { durationMs, granularity } = OBSERVABILITY_TIMEFRAME_TO_QUERY_MAP[timeframe];
  return BigInt(
    bucketStartMs + OBSERVABILITY_GRANULARITY_TO_DURATION_MS_MAP[granularity] - durationMs,
  );
};

const getObservabilityTzOffsetMinutes = (bucketStartMs: number) =>
  -new Date(bucketStartMs).getTimezoneOffset();

export const getObservabilityBucketStarts = (
  timeframe: ObservabilityTimeframe,
  bucketStartMs: number,
): TimeseriesPoint["bucketStartMs"][] => {
  const { granularity } = OBSERVABILITY_TIMEFRAME_TO_QUERY_MAP[timeframe];
  const bucketDurationMs = OBSERVABILITY_GRANULARITY_TO_DURATION_MS_MAP[granularity];
  const tzOffsetMs = (getObservabilityTzOffsetMinutes(bucketStartMs) * OBSERVABILITY_HOUR_MS) / 60;
  const sinceMs = Number(createTimeframeSince(timeframe, bucketStartMs));
  const firstBucketStartMs =
    Math.floor((sinceMs + tzOffsetMs) / bucketDurationMs) * bucketDurationMs - tzOffsetMs;
  return Array.from({ length: getObservabilityBucketCount(timeframe) }, (_, index) =>
    BigInt(firstBucketStartMs + index * bucketDurationMs),
  );
};

export const createObservabilityTimeseriesInput = (
  timeframe: ObservabilityTimeframe,
  bucketStartMs: number,
  init: { metrics: Metric[]; groupBy: MetricDimension; filters?: MetricFilter[] },
): QueryTimeseriesRequest =>
  create(QueryTimeseriesRequestSchema, {
    ...init,
    sinceMs: createTimeframeSince(timeframe, bucketStartMs),
    granularity: OBSERVABILITY_TIMEFRAME_TO_QUERY_MAP[timeframe].granularity,
    tzOffsetMinutes: getObservabilityTzOffsetMinutes(bucketStartMs),
  });

export const isObservabilityScrolledToEnd = (scroll: HTMLElement) =>
  scroll.scrollTop + scroll.clientHeight >=
  scroll.scrollHeight - OBSERVABILITY_SCROLL_END_TOLERANCE_PX;

export const getObservabilityWheelDeltaPx = (event: WheelEvent, pageHeight: number) =>
  match(event.deltaMode)
    .with(WheelEvent.DOM_DELTA_LINE, () => event.deltaY * OBSERVABILITY_WHEEL_LINE_PX)
    .with(WheelEvent.DOM_DELTA_PAGE, () => event.deltaY * pageHeight)
    .otherwise(() => event.deltaY);

export const createObservabilityStatusFilter = (statuses: RunStatus[]) =>
  create(MetricFilterSchema, {
    dimension: MetricDimension.STATUS,
    values: statuses.map(String),
  });

export const getObservabilityPipelineHealth = (pipeline: Pipeline): ObservabilityPipelineHealth => {
  const { lastRun } = pipeline;
  if (lastRun && isPipelineRunBlocked(lastRun)) {
    return ObservabilityPipelineHealth.FAILING;
  }
  if (lastRun && isRunActive(lastRun)) {
    return ObservabilityPipelineHealth.RUNNING;
  }
  if (lastRun?.status === RunStatus.FAILED) {
    return ObservabilityPipelineHealth.FAILING;
  }
  return ObservabilityPipelineHealth.HEALTHY;
};
