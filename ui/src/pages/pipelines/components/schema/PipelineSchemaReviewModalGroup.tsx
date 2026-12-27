import { type FC, Fragment } from "react";

import Box, { BoxVariant } from "@galaxy-io/dls/layout/Box";
import Divider from "@galaxy-io/dls/layout/Divider";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";

import { PIPELINE_SCHEMA_REVIEW_GROUP_HEIGHT } from "@/pages/pipelines/components/schema/constants";
import PipelineSchemaReviewModalRow from "@/pages/pipelines/components/schema/PipelineSchemaReviewModalRow";
import type {
  PipelineSchemaChange,
  PipelineSchemaChangeGroup,
} from "@/pages/pipelines/components/schema/types";

interface PipelineSchemaReviewModalGroupProps {
  group: PipelineSchemaChangeGroup;
  sinkName?: string;
  hasDivider: boolean;
  tableDetail?: string;
  canExcludeColumns: boolean;
  approvedIds: Set<PipelineSchemaChange["id"]>;
  alternativeIds: Set<PipelineSchemaChange["id"]>;
  onApprovedChange: (id: PipelineSchemaChange["id"], isApproved: boolean) => void;
  onAlternativeChange: (id: PipelineSchemaChange["id"], isAlternative: boolean) => void;
  onEditTable: () => void;
}

const PipelineSchemaReviewModalGroup: FC<PipelineSchemaReviewModalGroupProps> = ({
  group,
  sinkName,
  hasDivider,
  tableDetail,
  canExcludeColumns,
  approvedIds,
  alternativeIds,
  onApprovedChange,
  onAlternativeChange,
  onEditTable,
}) => (
  <Flex direction={FlexDirection.COLUMN} fillWidth>
    {hasDivider && <Divider />}
    <Box variant={BoxVariant.SECONDARY} fillWidth>
      <Flex
        alignItems={AlignItems.CENTER}
        height={PIPELINE_SCHEMA_REVIEW_GROUP_HEIGHT}
        gap={8}
        padding={[0, 16]}
      >
        <Text
          size={TextSize.BODY_SM}
          family={FontFamily.MONO}
          variant={TextVariant.SECONDARY}
          lineClamp={1}
        >
          {group.resource}
        </Text>
        {sinkName && (
          <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY} lineClamp={1}>
            → {sinkName}
          </Text>
        )}
      </Flex>
    </Box>
    {group.changes.map((change) => (
      <Fragment key={change.id}>
        <Divider />
        <PipelineSchemaReviewModalRow
          change={change}
          sinkName={sinkName}
          tableDetail={tableDetail}
          canExcludeColumns={canExcludeColumns}
          isApproved={approvedIds.has(change.id)}
          isAlternative={alternativeIds.has(change.id)}
          onApprovedChange={(isApproved) => onApprovedChange(change.id, isApproved)}
          onAlternativeChange={(isAlternative) => onAlternativeChange(change.id, isAlternative)}
          onEditTable={onEditTable}
        />
      </Fragment>
    ))}
  </Flex>
);

export default PipelineSchemaReviewModalGroup;
