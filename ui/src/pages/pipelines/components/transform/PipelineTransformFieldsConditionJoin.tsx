import type { FC } from "react";

import { styled } from "@linaria/react";

import { FOCUS_RING, INTERACTIVE_RESET } from "@galaxy-io/dls/styles/mixins";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { t } from "@galaxy-io/dls/theme/tokens/t";

import { TRANSFORM_CONDITION_JOIN_TO_OPPOSITE_MAP } from "@/pages/pipelines/components/transform/constants";
import { usePipelineTransformFieldsEditor } from "@/pages/pipelines/components/transform/PipelineTransformFieldsProvider";
import type { TransformConditionJoin } from "@/pages/pipelines/components/transform/types";

const JoinButton = styled.button`
  ${INTERACTIVE_RESET}
  ${FOCUS_RING}
  border-radius: ${t.radius.md};

  &:hover:not(:disabled) {
    text-decoration: underline;
    text-decoration-color: ${t.color.text.tertiary};
  }

  &:disabled {
    cursor: default;
  }
`;

interface PipelineTransformFieldsConditionJoinProps {
  join: TransformConditionJoin;
  onChange: (join: TransformConditionJoin) => void;
}

const PipelineTransformFieldsConditionJoin: FC<PipelineTransformFieldsConditionJoinProps> = ({
  join,
  onChange,
}) => {
  const { isDisabled } = usePipelineTransformFieldsEditor();
  const opposite = TRANSFORM_CONDITION_JOIN_TO_OPPOSITE_MAP[join];
  return (
    <JoinButton
      type="button"
      aria-label={`Switch to ${opposite}`}
      disabled={isDisabled}
      onClick={() => onChange(opposite)}
    >
      <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY} lineClamp={1}>
        {join}
      </Text>
    </JoinButton>
  );
};

export default PipelineTransformFieldsConditionJoin;
