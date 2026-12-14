import { styled } from "@linaria/react";

import { HAIRLINE_WIDTH } from "@galaxy-io/dls/styles/mixins";
import { t } from "@galaxy-io/dls/theme/tokens/t";

import { OBSERVABILITY_PIPELINES_COLUMNS } from "@/pages/observability/components/pipelines/constants";

const ObservabilityPipelinesGrid = styled.div`
  display: grid;
  grid-template-columns: ${OBSERVABILITY_PIPELINES_COLUMNS};
  column-gap: ${t.space[16]};
  align-items: center;
  padding: 0 ${t.space[12]};
  border-bottom: ${HAIRLINE_WIDTH} solid ${t.color.border.primary};
`;

export default ObservabilityPipelinesGrid;
