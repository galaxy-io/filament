import type { FC } from "react";

import Widget from "@galaxy-io/dls/widget/Widget";

import EmptyGraphicVeil, { EmptyGraphicVeilFade } from "@/components/EmptyGraphicVeil";

import ObservabilityBandGrid from "@/pages/observability/components/band/ObservabilityBandGrid";
import { OBSERVABILITY_SETUP_GHOST_TILES } from "@/pages/observability/components/setup/constants";
import ObservabilitySetupGhostTile from "@/pages/observability/components/setup/ObservabilitySetupGhostTile";

const ObservabilitySetupGhostBand: FC = () => (
  <EmptyGraphicVeil fade={EmptyGraphicVeilFade.TOP} aria-hidden>
    <Widget isFlush>
      <ObservabilityBandGrid>
        {OBSERVABILITY_SETUP_GHOST_TILES.map((tile) => (
          <ObservabilitySetupGhostTile key={tile.mark} tile={tile} />
        ))}
      </ObservabilityBandGrid>
    </Widget>
  </EmptyGraphicVeil>
);

export default ObservabilitySetupGhostBand;
