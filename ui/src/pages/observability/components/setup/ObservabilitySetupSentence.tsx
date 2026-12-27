import { type FC, Fragment } from "react";

import Flex, { AlignItems, FlexWrap } from "@galaxy-io/dls/layout/Flex";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";

import { OBSERVABILITY_SETUP_STEP_TO_PREFIX_MAP } from "@/pages/observability/components/setup/constants";
import ObservabilitySetupStepButton from "@/pages/observability/components/setup/ObservabilitySetupStepButton";
import { useObservabilitySetup } from "@/pages/observability/hooks/useObservabilitySetup";

const ObservabilitySetupSentence: FC = () => {
  const { steps } = useObservabilitySetup();

  return (
    <Flex alignItems={AlignItems.CENTER} gap={12} wrap={FlexWrap.WRAP}>
      {steps.map((state) => (
        <Fragment key={state.step}>
          <Text as="span" size={TextSize.BODY_LG} variant={TextVariant.SECONDARY}>
            {OBSERVABILITY_SETUP_STEP_TO_PREFIX_MAP[state.step]}
          </Text>
          <ObservabilitySetupStepButton state={state} />
        </Fragment>
      ))}
    </Flex>
  );
};

export default ObservabilitySetupSentence;
