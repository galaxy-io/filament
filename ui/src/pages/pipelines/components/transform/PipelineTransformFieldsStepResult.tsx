import { type FC, Fragment } from "react";

import pluralize from "pluralize";
import { match } from "ts-pattern";

import Flex, { AlignItems } from "@galaxy-io/dls/layout/Flex";
import Text, { TextSize, TextVariant, TextWeight } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";

import type { ResourceColumn } from "@/gen/ingestion/v1/connectors_pb";

import {
  TRANSFORM_RESULT_KIND_TO_SIGN_MAP,
  TRANSFORM_RESULT_KIND_TO_TEXT_VARIANT_MAP,
} from "@/pages/pipelines/components/transform/constants";
import { getTransformOutputName } from "@/pages/pipelines/components/transform/grammar/serialize";
import PipelineTransformFieldsIssuesChip from "@/pages/pipelines/components/transform/PipelineTransformFieldsIssuesChip";
import {
  type TransformEditableStep,
  TransformResultKind,
  TransformStepKind,
} from "@/pages/pipelines/components/transform/types";

interface PipelineTransformFieldsStepResultProps {
  step: TransformEditableStep;
  columns: ResourceColumn[];
  issues: string[];
  warnings: string[];
  pending: string | null;
  typeSummary: string;
  isComplete: boolean;
  isLoading: boolean;
}

const PipelineTransformFieldsStepResult: FC<PipelineTransformFieldsStepResultProps> = ({
  step,
  columns,
  issues,
  warnings,
  pending,
  typeSummary,
  isComplete,
  isLoading,
}) => {
  if (issues.length > 0 || pending !== null) {
    return <PipelineTransformFieldsIssuesChip issues={issues} pending={pending} />;
  }
  if (!isComplete || isLoading) return null;

  const sign = (kind: TransformResultKind) => (
    <Text
      size={TextSize.BODY_LG}
      variant={TRANSFORM_RESULT_KIND_TO_TEXT_VARIANT_MAP[kind]}
      weight={TextWeight.MEDIUM}
      family={FontFamily.MONO}
    >
      {TRANSFORM_RESULT_KIND_TO_SIGN_MAP[kind]}
    </Text>
  );
  const note = (text: string) => (
    <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY} lineClamp={1}>
      {text}
    </Text>
  );

  const result = match(step)
    .with({ kind: TransformStepKind.COMPUTE }, (compute) => (
      <>
        {compute.outputs.map((output, index) => {
          const name = getTransformOutputName(output, compute.where !== null);
          const kind = columns.some((column) => column.name === name)
            ? TransformResultKind.REPLACE
            : TransformResultKind.ADD;
          return (
            // biome-ignore lint/suspicious/noArrayIndexKey: output order is its grammar identity
            <Fragment key={index}>
              {sign(kind)}
              <Text size={TextSize.BODY_SM} family={FontFamily.MONO} lineClamp={1}>
                {name}
              </Text>
            </Fragment>
          );
        })}
        {typeSummary !== "" && (
          <Text
            size={TextSize.BODY_SM}
            variant={TextVariant.TERTIARY}
            family={FontFamily.MONO}
            lineClamp={1}
          >
            {typeSummary}
          </Text>
        )}
      </>
    ))
    .with({ kind: TransformStepKind.RENAME }, (rename) =>
      note(`${pluralize("column", rename.pairs.length, true)} renamed`),
    )
    .with({ kind: TransformStepKind.DROP }, (drop) => (
      <>
        {sign(TransformResultKind.REMOVE)}
        {note(pluralize("column", drop.names.length, true))}
      </>
    ))
    .with({ kind: TransformStepKind.ALCHEMY }, () => null)
    .exhaustive();

  return (
    <Flex alignItems={AlignItems.CENTER} gap={8} minWidth={0}>
      {result}
      {warnings.length > 0 && <PipelineTransformFieldsIssuesChip issues={[]} warnings={warnings} />}
    </Flex>
  );
};

export default PipelineTransformFieldsStepResult;
