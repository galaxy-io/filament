import type { FC } from "react";

import Widget from "@galaxy-io/dls/widget/Widget";

import {
  useCreatePipelineModalActions,
  useCreatePipelineModalState,
} from "@/pages/pipelines/components/create/CreatePipelineModalProvider";
import { PIPELINE_SCHEMA_HEADER } from "@/pages/pipelines/components/schema/constants";
import PipelineSchemaRulesFields from "@/pages/pipelines/components/schema/PipelineSchemaRulesFields";

const CreatePipelineModalDeliverySchema: FC = () => {
  const { schemaRules } = useCreatePipelineModalState();
  const { setSchemaRules } = useCreatePipelineModalActions();

  return (
    <Widget isCollapsible defaultIsOpen header={PIPELINE_SCHEMA_HEADER}>
      <PipelineSchemaRulesFields rules={schemaRules} onChange={setSchemaRules} />
    </Widget>
  );
};

export default CreatePipelineModalDeliverySchema;
