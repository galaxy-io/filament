import type { FC } from "react";

import { BookOpenIcon } from "@phosphor-icons/react";

import Button, { ButtonSize, ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Flex, { AlignItems, FlexDirection, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";

import { OBSERVABILITY_SETUP_DOCS_PATH } from "@/pages/observability/components/setup/constants";
import ObservabilitySetupGhostBand from "@/pages/observability/components/setup/ObservabilitySetupGhostBand";
import ObservabilitySetupGhostTable from "@/pages/observability/components/setup/ObservabilitySetupGhostTable";
import ObservabilitySetupSentence from "@/pages/observability/components/setup/ObservabilitySetupSentence";

import { DOCUMENTATION_URL } from "@/constants";

const ObservabilitySetup: FC = () => (
  <Flex direction={FlexDirection.COLUMN} gap={12} padding={16} height="100%" fillWidth>
    <Flex direction={FlexDirection.COLUMN} gap={24} padding={32}>
      <Flex direction={FlexDirection.COLUMN} gap={4}>
        <Text as="h1" family={FontFamily.SERIF} size={TextSize.HEADING_LG}>
          Run your first pipeline
        </Text>
        <Text size={TextSize.BODY_LG} variant={TextVariant.SECONDARY}>
          Connect a source and a sink, then create a pipeline to move data between them.
        </Text>
      </Flex>
      <Flex alignItems={AlignItems.END} justifyContent={JustifyContent.SPACE_BETWEEN} gap={12}>
        <ObservabilitySetupSentence />
        <Button
          label="Read the docs"
          variant={ButtonVariant.TERTIARY}
          size={ButtonSize.X_LARGE}
          icon={BookOpenIcon}
          href={`${DOCUMENTATION_URL}${OBSERVABILITY_SETUP_DOCS_PATH}`}
          isExternal
        />
      </Flex>
    </Flex>
    <ObservabilitySetupGhostBand />
    <FlexItem grow={1} minHeight={0}>
      <ObservabilitySetupGhostTable />
    </FlexItem>
  </Flex>
);

export default ObservabilitySetup;
