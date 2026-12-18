import type { FC } from "react";

import {
  CalendarCheckIcon,
  CalendarXIcon,
  CopyIcon,
  GearIcon,
  PencilSimpleIcon,
  PlayIcon,
} from "@phosphor-icons/react";

import { MenuItem, MenuSeparator } from "@galaxy-io/dls/menu/Menu";

import { ExecutionMode } from "@/gen/ingestion/v1/common_pb";
import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";

import { hasPipelineSettingsAccess } from "@/pages/pipelines/utils";

import { usePipelineAccess } from "@/api/queries/access";

import { ACTIVE_RUN_STATUSES } from "@/constants";

interface PipelinesTableRowActionsProps {
  pipeline: Pipeline;
  onRun: (pipeline: Pipeline) => void;
  onScheduleToggle: (pipeline: Pipeline) => void;
  onEdit: (pipeline: Pipeline) => void;
  onSettings: (pipeline: Pipeline) => void;
  onCopyId: (pipeline: Pipeline) => void;
}

const PipelinesTableRowActions: FC<PipelinesTableRowActionsProps> = ({
  pipeline,
  onRun,
  onScheduleToggle,
  onEdit,
  onSettings,
  onCopyId,
}) => {
  const access = usePipelineAccess({ pipelineId: pipeline.id });
  const canRun = access.canInvoke !== false;
  const canEdit = access.canUpdate !== false;
  const canToggleSchedule = canRun && canEdit;
  const hasSettings = hasPipelineSettingsAccess(access);
  const isActive = pipeline.lastRun ? ACTIVE_RUN_STATUSES.has(pipeline.lastRun.status) : false;
  const scheduleConfig =
    pipeline.executionMode === ExecutionMode.CONTINUOUS ? undefined : pipeline.schedule?.config;

  return (
    <>
      {canRun && (
        <MenuItem
          label="Run now"
          icon={PlayIcon}
          onSelect={() => onRun(pipeline)}
          isDisabled={isActive}
        />
      )}
      {scheduleConfig && canToggleSchedule && (
        <MenuItem
          label={scheduleConfig.isEnabled ? "Pause schedule" : "Resume schedule"}
          icon={scheduleConfig.isEnabled ? CalendarXIcon : CalendarCheckIcon}
          onSelect={() => onScheduleToggle(pipeline)}
        />
      )}
      {canRun && <MenuSeparator />}
      {canEdit && (
        <MenuItem label="Edit pipeline" icon={PencilSimpleIcon} onSelect={() => onEdit(pipeline)} />
      )}
      {hasSettings && (
        <MenuItem label="Settings" icon={GearIcon} onSelect={() => onSettings(pipeline)} />
      )}
      {hasSettings && <MenuSeparator />}
      <MenuItem label="Copy pipeline ID" icon={CopyIcon} onSelect={() => onCopyId(pipeline)} />
    </>
  );
};

export default PipelinesTableRowActions;
