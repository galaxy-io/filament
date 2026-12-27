import type { FC } from "react";

import Flex, { AlignItems, FlexDirection, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";

import EmptyGraphicGhostBar from "@/components/EmptyGraphicGhostBar";

import {
  OBSERVABILITY_BAND_HEADER_HEIGHT,
  OBSERVABILITY_BAND_INFO_ICON_SIZE,
  OBSERVABILITY_BAND_VALUE_HEIGHT,
} from "@/pages/observability/components/band/constants";
import { OBSERVABILITY_SETUP_GHOST_ACTIONS_WIDTH } from "@/pages/observability/components/setup/constants";
import ObservabilitySetupGhostChart from "@/pages/observability/components/setup/ObservabilitySetupGhostChart";
import type { ObservabilitySetupGhostTileConfig } from "@/pages/observability/components/setup/types";

interface ObservabilitySetupGhostTileProps {
  tile: ObservabilitySetupGhostTileConfig;
}

const ObservabilitySetupGhostTile: FC<ObservabilitySetupGhostTileProps> = ({ tile }) => (
  <FlexItem grow={1} basis={0} minWidth={0}>
    <Flex direction={FlexDirection.COLUMN} gap={12} padding={16} fillWidth>
      <Flex
        alignItems={AlignItems.CENTER}
        justifyContent={JustifyContent.SPACE_BETWEEN}
        gap={8}
        height={OBSERVABILITY_BAND_HEADER_HEIGHT}
      >
        <Flex alignItems={AlignItems.CENTER} gap={4}>
          <EmptyGraphicGhostBar $width={tile.labelWidth} />
          <EmptyGraphicGhostBar $width={OBSERVABILITY_BAND_INFO_ICON_SIZE} />
        </Flex>
        <EmptyGraphicGhostBar $width={OBSERVABILITY_SETUP_GHOST_ACTIONS_WIDTH} />
      </Flex>
      <Flex alignItems={AlignItems.CENTER} gap={8} height={OBSERVABILITY_BAND_VALUE_HEIGHT}>
        <EmptyGraphicGhostBar $width={tile.valueWidth} />
        <EmptyGraphicGhostBar $width={tile.unitWidth} />
      </Flex>
      <ObservabilitySetupGhostChart mark={tile.mark} series={tile.series} />
    </Flex>
  </FlexItem>
);

export default ObservabilitySetupGhostTile;
