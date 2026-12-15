import type { FC, PropsWithChildren } from "react";

import Flex, { AlignItems } from "@galaxy-io/dls/layout/Flex";

import { OBSERVABILITY_PIPELINES_COLUMN_TO_ALIGN_MAP } from "@/pages/observability/components/pipelines/constants";
import ObservabilityPipelinesColumnCell from "@/pages/observability/components/pipelines/ObservabilityPipelinesColumnCell";
import type { ObservabilityPipelinesColumn } from "@/pages/observability/components/pipelines/types";
import { OBSERVABILITY_SETUP_GHOST_TABLE_ALIGN_TO_JUSTIFY_MAP } from "@/pages/observability/components/setup/constants";

interface ObservabilitySetupGhostTableCellProps {
  column: ObservabilityPipelinesColumn;
}

const ObservabilitySetupGhostTableCell: FC<
  PropsWithChildren<ObservabilitySetupGhostTableCellProps>
> = ({ column, children }) => (
  <ObservabilityPipelinesColumnCell column={column}>
    <Flex
      alignItems={AlignItems.CENTER}
      justifyContent={
        OBSERVABILITY_SETUP_GHOST_TABLE_ALIGN_TO_JUSTIFY_MAP[
          OBSERVABILITY_PIPELINES_COLUMN_TO_ALIGN_MAP[column]
        ]
      }
    >
      {children}
    </Flex>
  </ObservabilityPipelinesColumnCell>
);

export default ObservabilitySetupGhostTableCell;
