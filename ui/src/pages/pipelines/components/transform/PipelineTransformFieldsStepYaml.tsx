import type { FC } from "react";

import { CodeIcon } from "@phosphor-icons/react";

import CodeEditor, { CodeEditorLanguage } from "@galaxy-io/dls/editor/CodeEditor";
import Box from "@galaxy-io/dls/layout/Box";
import Divider from "@galaxy-io/dls/layout/Divider";
import EmptyLayout, { EmptyLayoutSize } from "@galaxy-io/dls/layout/EmptyLayout";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";

import BaseHeader, { BaseHeaderSize } from "@/components/BaseHeader";

import { TRANSFORM_YAML_ASIDE_WIDTH } from "@/pages/pipelines/components/transform/constants";

interface PipelineTransformFieldsStepYamlProps {
  yaml: string;
  onClose: () => void;
}

const PipelineTransformFieldsStepYaml: FC<PipelineTransformFieldsStepYamlProps> = ({
  yaml,
  onClose,
}) => (
  <Box width={TRANSFORM_YAML_ASIDE_WIDTH} minWidth="100%" height="100%">
    <Flex direction={FlexDirection.COLUMN} height="100%">
      <Flex alignItems={AlignItems.CENTER} padding={[12, 12, 12, 16]} shrink={0}>
        <BaseHeader title="YAML" icon={CodeIcon} size={BaseHeaderSize.MEDIUM} onClose={onClose} />
      </Flex>
      <Divider />
      <FlexItem grow={1} minHeight={0}>
        <Box height="100%">
          {yaml === "" ? (
            <EmptyLayout
              size={EmptyLayoutSize.SMALL}
              icon={CodeIcon}
              header="No YAML yet"
              description="Complete the step to see it here."
            />
          ) : (
            <CodeEditor
              value={yaml}
              language={CodeEditorLanguage.YAML}
              ariaLabel="Transform YAML"
              isReadOnly
              isGhost
            />
          )}
        </Box>
      </FlexItem>
    </Flex>
  </Box>
);

export default PipelineTransformFieldsStepYaml;
