import type { FC } from "react";

import { CodeIcon } from "@phosphor-icons/react";

import CodeDiff from "@galaxy-io/dls/editor/CodeDiff";
import { CodeEditorLanguage } from "@galaxy-io/dls/editor/CodeEditor";
import Box from "@galaxy-io/dls/layout/Box";
import Divider from "@galaxy-io/dls/layout/Divider";
import EmptyLayout, { EmptyLayoutSize } from "@galaxy-io/dls/layout/EmptyLayout";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";

import BaseHeader, { BaseHeaderSize } from "@/components/BaseHeader";

import {
  TRANSFORM_YAML_ASIDE_INSET,
  TRANSFORM_YAML_ASIDE_MIN_HEIGHT,
  TRANSFORM_YAML_ASIDE_WIDTH,
} from "@/pages/pipelines/components/transform/constants";
import { usePipelineTransformFieldsAppliedYaml } from "@/pages/pipelines/components/transform/hooks/usePipelineTransformFieldsAppliedYaml";

interface PipelineTransformFieldsStepYamlProps {
  yaml: string;
  onClose: () => void;
}

const PipelineTransformFieldsStepYaml: FC<PipelineTransformFieldsStepYamlProps> = ({
  yaml,
  onClose,
}) => {
  const appliedYaml = usePipelineTransformFieldsAppliedYaml();
  const currentYaml = yaml === "" ? (appliedYaml ?? "") : yaml;

  return (
    <Box width={TRANSFORM_YAML_ASIDE_WIDTH} minWidth="100%" height="100%">
      <Flex direction={FlexDirection.COLUMN} height="100%">
        <Flex alignItems={AlignItems.CENTER} padding={[12, 12, 12, 16]} shrink={0}>
          <BaseHeader title="YAML" icon={CodeIcon} size={BaseHeaderSize.MEDIUM} onClose={onClose} />
        </Flex>
        <Divider />
        <FlexItem grow={1} minHeight={0}>
          <Box height="100%">
            {currentYaml === "" ? (
              <EmptyLayout
                size={EmptyLayoutSize.SMALL}
                icon={CodeIcon}
                header="No YAML yet"
                description="Complete the step to see it here."
              />
            ) : (
              <Box position="relative" height="100%" minHeight={TRANSFORM_YAML_ASIDE_MIN_HEIGHT}>
                <Box position="absolute" inset={TRANSFORM_YAML_ASIDE_INSET}>
                  <CodeDiff
                    value={currentYaml}
                    originalValue={appliedYaml ?? currentYaml}
                    language={CodeEditorLanguage.YAML}
                    ariaLabel="Transform YAML"
                    isGhost
                  />
                </Box>
              </Box>
            )}
          </Box>
        </FlexItem>
      </Flex>
    </Box>
  );
};

export default PipelineTransformFieldsStepYaml;
