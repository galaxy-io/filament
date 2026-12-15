import type { FC, HTMLAttributes } from "react";

import { css, cx } from "@linaria/core";

export enum EmptyGraphicVeilFade {
  TOP = "TOP",
  BOTTOM = "BOTTOM",
}

const EMPTY_GRAPHIC_VEIL_FADE_TO_CSS_MAP: Record<EmptyGraphicVeilFade, string> = {
  [EmptyGraphicVeilFade.TOP]: css`
    mask-image: linear-gradient(0deg, black 55%, transparent 110%);
    -webkit-mask-image: linear-gradient(0deg, black 55%, transparent 110%);
  `,
  [EmptyGraphicVeilFade.BOTTOM]: css`
    mask-image: linear-gradient(180deg, black 55%, transparent 110%);
    -webkit-mask-image: linear-gradient(180deg, black 55%, transparent 110%);
  `,
};

interface EmptyGraphicVeilProps extends HTMLAttributes<HTMLDivElement> {
  fade: EmptyGraphicVeilFade;
}

const EmptyGraphicVeil: FC<EmptyGraphicVeilProps> = ({ fade, className, ...rest }) => (
  <div className={cx(EMPTY_GRAPHIC_VEIL_FADE_TO_CSS_MAP[fade], className)} {...rest} />
);

export default EmptyGraphicVeil;
