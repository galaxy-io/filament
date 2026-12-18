import type { FC } from "react";

import { LockSimpleIcon } from "@phosphor-icons/react";
import { notFound } from "@tanstack/react-router";

import ErrorLayout from "@galaxy-io/dls/layout/ErrorLayout";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import ScrollArea from "@galaxy-io/dls/layout/ScrollArea";

import PipelineSettingsPageAdvanced from "@/pages/pipelines/settings/PipelineSettingsPageAdvanced";
import PipelineSettingsPageDanger from "@/pages/pipelines/settings/PipelineSettingsPageDanger";
import PipelineSettingsPageGeneral from "@/pages/pipelines/settings/PipelineSettingsPageGeneral";
import PipelineSettingsPageNotifications from "@/pages/pipelines/settings/PipelineSettingsPageNotifications";
import PipelineSettingsPageResourceFailures from "@/pages/pipelines/settings/PipelineSettingsPageResourceFailures";
import PipelineSettingsPageSchedule from "@/pages/pipelines/settings/PipelineSettingsPageSchedule";
import { hasPipelineSettingsAccess } from "@/pages/pipelines/utils";

import { usePipelineParams } from "@/module/hooks";

import { useSuspensePipelineAccess } from "@/api/queries/access";
import { createGetPipelineInput, useSuspenseGetPipelineQuery } from "@/api/queries/pipelines";

const PipelineSettingsPage: FC = () => {
  const { id } = usePipelineParams();

  const { data } = useSuspenseGetPipelineQuery({
    input: createGetPipelineInput(id),
  });
  const access = useSuspensePipelineAccess(id);
  const canUpdate = access.canUpdate !== false;
  const canSchedule = canUpdate && access.canInvoke !== false;
  const canDelete = access.canDelete !== false;

  if (!data.pipeline) {
    throw notFound();
  }

  if (!hasPipelineSettingsAccess(access)) {
    return (
      <ErrorLayout
        icon={LockSimpleIcon}
        header="No access to settings"
        description="Ask an admin of this organization for access to change this pipeline."
      />
    );
  }

  return (
    <ScrollArea>
      <Flex
        alignItems={AlignItems.STRETCH}
        direction={FlexDirection.COLUMN}
        gap={12}
        padding={16}
        minWidth={400}
        maxWidth={640}
      >
        {canUpdate && (
          <PipelineSettingsPageGeneral key={`${data.pipeline.name}:${data.pipeline.description}`} />
        )}
        {canSchedule && <PipelineSettingsPageSchedule />}
        {canUpdate && <PipelineSettingsPageNotifications />}
        {canUpdate && (
          <PipelineSettingsPageResourceFailures key={String(data.pipeline.failOnError)} />
        )}
        {canUpdate && <PipelineSettingsPageAdvanced />}
        {canDelete && <PipelineSettingsPageDanger />}
      </Flex>
    </ScrollArea>
  );
};

export default PipelineSettingsPage;
