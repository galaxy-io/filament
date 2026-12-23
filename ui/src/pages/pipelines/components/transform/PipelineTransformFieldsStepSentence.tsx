import { type FC, Fragment } from "react";

import { match } from "ts-pattern";

import Span, { SpanVariant } from "@galaxy-io/dls/text/Span";
import { FontFamily } from "@galaxy-io/dls/theme/enums";

import {
  formatTransformStep,
  TransformSummaryPartKind,
} from "@/pages/pipelines/components/transform/grammar/format";
import PipelineTransformFieldsAlchemyFunctionChip from "@/pages/pipelines/components/transform/PipelineTransformFieldsAlchemyFunctionChip";
import { usePipelineTransformFieldsEnvironment } from "@/pages/pipelines/components/transform/PipelineTransformFieldsProvider";
import type { TransformStep } from "@/pages/pipelines/components/transform/types";
import { getTransformStepPlaceholderNoun } from "@/pages/pipelines/components/transform/utils";

interface PipelineTransformFieldsStepSentenceProps {
  step: TransformStep;
}

const PipelineTransformFieldsStepSentence: FC<PipelineTransformFieldsStepSentenceProps> = ({
  step,
}) => {
  const { functionsByName } = usePipelineTransformFieldsEnvironment();
  const parts = formatTransformStep(step, functionsByName);
  const noun = getTransformStepPlaceholderNoun(step);

  const verb = parts.find((part) => part.kind === TransformSummaryPartKind.VERB);

  if (noun !== null && verb !== undefined) {
    return (
      <>
        {verb.text} <Span variant={SpanVariant.TERTIARY}>{noun}</Span>
      </>
    );
  }

  return parts.map((part, index) =>
    match(part.kind)
      .with(
        TransformSummaryPartKind.COLUMN,
        TransformSummaryPartKind.OUTPUT,
        TransformSummaryPartKind.REMOVED,
        TransformSummaryPartKind.VALUE,
        () => (
          // biome-ignore lint/suspicious/noArrayIndexKey: parts are positional
          <Span key={index} variant={SpanVariant.PRIMARY} family={FontFamily.MONO}>
            {part.text}
          </Span>
        ),
      )
      .with(TransformSummaryPartKind.FUNCTION, () => (
        <PipelineTransformFieldsAlchemyFunctionChip
          // biome-ignore lint/suspicious/noArrayIndexKey: parts are positional
          key={index}
          functionId={part.text}
          version={part.version ?? 0}
        />
      ))
      .with(TransformSummaryPartKind.VERB, TransformSummaryPartKind.TEXT, () => (
        // biome-ignore lint/suspicious/noArrayIndexKey: parts are positional
        <Fragment key={index}>{part.text}</Fragment>
      ))
      .exhaustive(),
  );
};

export default PipelineTransformFieldsStepSentence;
