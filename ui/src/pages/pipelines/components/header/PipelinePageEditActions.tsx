import type { FC } from "react";

import { ArrowUUpLeftIcon, FloppyDiskIcon, WarningIcon } from "@phosphor-icons/react";
import pluralize from "pluralize";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Chip, { ChipVariant } from "@galaxy-io/dls/chips/Chip";
import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";
import Popover from "@galaxy-io/dls/overlays/Popover";
import { Placement } from "@galaxy-io/dls/theme/enums";

import { mapPipelineVersionToCanvasState } from "@/pages/pipelines/canvas/graph/serialize";
import { usePipelineCanvasActions } from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import PipelinePageSaveIssues from "@/pages/pipelines/components/header/PipelinePageSaveIssues";
import { usePipelineCanvasNavigate } from "@/pages/pipelines/hooks/usePipelineCanvasNavigate";
import { usePipelineSave } from "@/pages/pipelines/hooks/usePipelineSave";

const PipelinePageEditActions: FC = () => {
  const { loadGraph } = usePipelineCanvasActions();
  const navigateCanvas = usePipelineCanvasNavigate();
  const { saveIssues, isValidating, isSaving, handleSave, currentVersion } = usePipelineSave();
  const handleUndo = () => {
    loadGraph(mapPipelineVersionToCanvasState(currentVersion));
  };

  const handleSelectResource = (edgeId: string) => {
    navigateCanvas({ node: undefined, resource: edgeId, showPanel: true });
  };

  return (
    <>
      <Chip label="Unsaved changes" variant={ChipVariant.WARNING} hasDot isPill />
      <Button
        label="Undo"
        icon={ArrowUUpLeftIcon}
        variant={ButtonVariant.SECONDARY}
        onClick={handleUndo}
      />
      {saveIssues.length > 0 && (
        <Popover
          placement={Placement.BOTTOM_END}
          ariaLabel="Save issues"
          body={
            <PipelinePageSaveIssues issues={saveIssues} onSelectResource={handleSelectResource} />
          }
        >
          <Button
            label={saveIssues.length.toString()}
            ariaLabel={pluralize("save issue", saveIssues.length, true)}
            leading={<Icon component={WarningIcon} variant={IconVariant.ERROR} />}
            variant={ButtonVariant.TERTIARY}
          />
        </Popover>
      )}
      <Button
        label="Save"
        icon={FloppyDiskIcon}
        variant={ButtonVariant.PRIMARY}
        isLoading={isSaving || isValidating}
        isDisabled={saveIssues.length > 0}
        onClick={() => handleSave()}
      />
    </>
  );
};

export default PipelinePageEditActions;
