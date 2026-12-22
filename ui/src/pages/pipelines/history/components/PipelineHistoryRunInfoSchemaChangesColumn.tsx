import { type FC, Fragment } from "react";

import { InfoIcon } from "@phosphor-icons/react";

import Chip, { ChipSize, ChipVariant } from "@galaxy-io/dls/chips/Chip";
import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";
import Flex, { AlignItems } from "@galaxy-io/dls/layout/Flex";
import Grid, { GridAlignItems } from "@galaxy-io/dls/layout/Grid";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import { EMPTY_VALUE } from "@galaxy-io/dls/utils/format";

import type { SchemaRevision } from "@/gen/ingestion/v1/runs_pb";

import { summarizePipelineHistoryResourceChanges } from "@/pages/pipelines/history/schema";
import type { PipelineHistorySchemaChange } from "@/pages/pipelines/history/types";

interface PipelineHistoryRunInfoSchemaChangesColumnProps {
  changes: PipelineHistorySchemaChange[];
  revision?: SchemaRevision;
}

const PipelineHistoryRunInfoSchemaChangesColumn: FC<
  PipelineHistoryRunInfoSchemaChangesColumnProps
> = ({ changes, revision }) => {
  const summary = summarizePipelineHistoryResourceChanges(changes, revision);

  if (!summary) {
    return (
      <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY}>
        {EMPTY_VALUE}
      </Text>
    );
  }

  return (
    <Flex alignItems={AlignItems.CENTER} gap={8}>
      <Chip
        label={summary.label}
        variant={summary.isOpen ? ChipVariant.WARNING : ChipVariant.SECONDARY}
        size={ChipSize.SMALL}
      />
      {summary.details.length > 0 && (
        <Icon
          component={InfoIcon}
          variant={IconVariant.TERTIARY}
          size={14}
          ariaLabel="Schema change details"
          tooltip={
            <Grid columns="auto auto" gap={[4, 12]} alignItems={GridAlignItems.CENTER}>
              {summary.details.map(({ id, name, detail }) => (
                <Fragment key={id}>
                  <Text size={TextSize.BODY_SM} family={FontFamily.MONO}>
                    {name}
                  </Text>
                  <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
                    {detail}
                  </Text>
                </Fragment>
              ))}
            </Grid>
          }
        />
      )}
    </Flex>
  );
};

export default PipelineHistoryRunInfoSchemaChangesColumn;
