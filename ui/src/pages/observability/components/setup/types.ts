import type { Connection } from "@/gen/ingestion/v1/connections_pb";

import type { FilamentFlowSeed } from "@/module/schemas";

export enum ObservabilitySetupStep {
  SOURCE = "SOURCE",
  SINK = "SINK",
  PIPELINE = "PIPELINE",
}

export enum ObservabilitySetupStepStatus {
  COMPLETED = "COMPLETED",
  ACTIVE = "ACTIVE",
  UPCOMING = "UPCOMING",
}

export type ObservabilitySetupStepToConnection = Record<
  ObservabilitySetupStep,
  Connection | undefined
>;

export type ObservabilitySetupStepState =
  | {
      status: ObservabilitySetupStepStatus.COMPLETED;
      step: ObservabilitySetupStep;
      connection: Connection;
    }
  | {
      status: ObservabilitySetupStepStatus.ACTIVE;
      step: ObservabilitySetupStep;
      seed: FilamentFlowSeed;
    }
  | { status: ObservabilitySetupStepStatus.UPCOMING; step: ObservabilitySetupStep };

export enum ObservabilitySetupGhostChartMark {
  BAR = "BAR",
  AREA = "AREA",
  LINE = "LINE",
}

export interface ObservabilitySetupGhostTileConfig {
  labelWidth: number;
  valueWidth: number;
  unitWidth: number;
  mark: ObservabilitySetupGhostChartMark;
  series: number[][];
}

export interface ObservabilitySetupGhostTableRowConfig {
  sinkCount: number;
  nameWidth: number;
  lastRunWidth: number;
}
