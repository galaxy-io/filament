import type { FC, PropsWithChildren } from "react";

import { styled } from "@linaria/react";

import EmptyGraphicVeil, { EmptyGraphicVeilFade } from "@/components/EmptyGraphicVeil";

const EMPTY_GRAPHIC_WIDTH = 560;
const EMPTY_GRAPHIC_HEIGHT = 200;

const EmptyGraphicFrame = styled(EmptyGraphicVeil)`
  width: ${EMPTY_GRAPHIC_WIDTH}px;
  height: ${EMPTY_GRAPHIC_HEIGHT}px;

  overflow: hidden;
`;

const EmptyGraphic: FC<PropsWithChildren> = ({ children }) => (
  <EmptyGraphicFrame fade={EmptyGraphicVeilFade.BOTTOM} aria-hidden>
    {children}
  </EmptyGraphicFrame>
);

export default EmptyGraphic;
