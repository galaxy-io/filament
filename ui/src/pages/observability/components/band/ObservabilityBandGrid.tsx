import { styled } from "@linaria/react";

import { HAIRLINE_WIDTH } from "@galaxy-io/dls/styles/mixins";
import { t } from "@galaxy-io/dls/theme/tokens/t";

const ObservabilityBandGrid = styled.div`
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  width: 100%;

  & > * + * {
    border-left: ${HAIRLINE_WIDTH} solid ${t.color.border.primary};
  }
`;

export default ObservabilityBandGrid;
