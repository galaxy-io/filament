import type { FC } from "react";

import { styled } from "@linaria/react";
import { match } from "ts-pattern";

import Flex, { AlignItems } from "@galaxy-io/dls/layout/Flex";
import { HAIRLINE_WIDTH } from "@galaxy-io/dls/styles/mixins";
import { t } from "@galaxy-io/dls/theme/tokens/t";

import { OBSERVABILITY_BAND_CHART_HEIGHT } from "@/pages/observability/components/band/constants";
import {
  OBSERVABILITY_SETUP_GHOST_BAR_GAP,
  OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX,
} from "@/pages/observability/components/setup/constants";
import { ObservabilitySetupGhostChartMark } from "@/pages/observability/components/setup/types";
import {
  createObservabilitySetupGhostAreaPoints,
  mapObservabilitySetupGhostLinePoints,
} from "@/pages/observability/components/setup/utils";

const GhostBar = styled.div<{ $height: number }>`
  flex: 1;
  height: ${({ $height }) => $height}%;

  background-color: ${t.color.background.secondary};
  border-radius: ${t.radius.sm} ${t.radius.sm} 0 0;
`;

const GhostSvg = styled.svg`
  display: block;
  width: 100%;
  height: ${OBSERVABILITY_BAND_CHART_HEIGHT}px;
  overflow: visible;

  & polygon {
    fill: ${t.color.background.secondary};
  }

  & polyline {
    fill: none;
    stroke: ${t.color.border.primary};
    stroke-width: ${HAIRLINE_WIDTH};
    stroke-linejoin: round;
    vector-effect: non-scaling-stroke;
  }
`;

interface ObservabilitySetupGhostChartProps {
  mark: ObservabilitySetupGhostChartMark;
  series: number[][];
}

const ObservabilitySetupGhostChart: FC<ObservabilitySetupGhostChartProps> = ({ mark, series }) =>
  match(mark)
    .with(ObservabilitySetupGhostChartMark.BAR, () => (
      <Flex
        alignItems={AlignItems.END}
        gap={OBSERVABILITY_SETUP_GHOST_BAR_GAP}
        height={OBSERVABILITY_BAND_CHART_HEIGHT}
        fillWidth
      >
        {series[0].map((height, index) => (
          // biome-ignore lint/suspicious/noArrayIndexKey: static ghost bars
          <GhostBar key={index} $height={height} />
        ))}
      </Flex>
    ))
    .with(ObservabilitySetupGhostChartMark.AREA, () => (
      <GhostSvg viewBox={OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX} preserveAspectRatio="none">
        <polygon points={createObservabilitySetupGhostAreaPoints(series[0])} />
        <polyline points={mapObservabilitySetupGhostLinePoints(series[0])} />
      </GhostSvg>
    ))
    .with(ObservabilitySetupGhostChartMark.LINE, () => (
      <GhostSvg viewBox={OBSERVABILITY_SETUP_GHOST_LINE_VIEWBOX} preserveAspectRatio="none">
        {series.map(mapObservabilitySetupGhostLinePoints).map((points) => (
          <polyline key={points} points={points} />
        ))}
      </GhostSvg>
    ))
    .exhaustive();

export default ObservabilitySetupGhostChart;
