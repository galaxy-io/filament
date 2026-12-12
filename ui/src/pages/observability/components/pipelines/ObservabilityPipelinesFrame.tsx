import { styled } from "@linaria/react";

import { t } from "@galaxy-io/dls/theme/tokens/t";

import {
  OBSERVABILITY_PIPELINES_COLUMNS_NAME_AND_TRACK,
  OBSERVABILITY_PIPELINES_COLUMNS_NO_LAST_RUN,
  OBSERVABILITY_PIPELINES_COLUMNS_NO_RECORDS,
  OBSERVABILITY_PIPELINES_CONTAINER_NAME,
  OBSERVABILITY_PIPELINES_HIDE_FLOW_MAX_WIDTH,
  OBSERVABILITY_PIPELINES_HIDE_LAST_RUN_MAX_WIDTH,
  OBSERVABILITY_PIPELINES_HIDE_RECORDS_MAX_WIDTH,
} from "@/pages/observability/components/pipelines/constants";
import ObservabilityPipelinesGrid from "@/pages/observability/components/pipelines/ObservabilityPipelinesGrid";
import { ObservabilityPipelinesColumn } from "@/pages/observability/components/pipelines/types";

const ObservabilityPipelinesFrame = styled.div<{ $trackWidth: number }>`
  --observability-pipelines-track: ${({ $trackWidth }) => `${$trackWidth}px`};
  container: ${OBSERVABILITY_PIPELINES_CONTAINER_NAME} / inline-size;
  width: 100%;
  background-color: ${t.color.background.primary};

  @container ${OBSERVABILITY_PIPELINES_CONTAINER_NAME} (max-width: ${OBSERVABILITY_PIPELINES_HIDE_RECORDS_MAX_WIDTH}px) {
    ${ObservabilityPipelinesGrid} {
      grid-template-columns: ${OBSERVABILITY_PIPELINES_COLUMNS_NO_RECORDS};
    }

    [data-pipelines-column="${ObservabilityPipelinesColumn.RECORDS}"] {
      display: none;
    }
  }

  @container ${OBSERVABILITY_PIPELINES_CONTAINER_NAME} (max-width: ${OBSERVABILITY_PIPELINES_HIDE_LAST_RUN_MAX_WIDTH}px) {
    ${ObservabilityPipelinesGrid} {
      grid-template-columns: ${OBSERVABILITY_PIPELINES_COLUMNS_NO_LAST_RUN};
    }

    [data-pipelines-column="${ObservabilityPipelinesColumn.LAST_RUN}"] {
      display: none;
    }
  }

  @container ${OBSERVABILITY_PIPELINES_CONTAINER_NAME} (max-width: ${OBSERVABILITY_PIPELINES_HIDE_FLOW_MAX_WIDTH}px) {
    ${ObservabilityPipelinesGrid} {
      grid-template-columns: ${OBSERVABILITY_PIPELINES_COLUMNS_NAME_AND_TRACK};
    }

    [data-pipelines-column="${ObservabilityPipelinesColumn.FLOW}"] {
      display: none;
    }
  }
`;

export default ObservabilityPipelinesFrame;
