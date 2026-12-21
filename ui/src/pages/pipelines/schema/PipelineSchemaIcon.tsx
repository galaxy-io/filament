import type { FC } from "react";

import {
  ArrowCounterClockwiseIcon,
  ArrowsLeftRightIcon,
  CheckCircleIcon,
  CheckIcon,
  ChecksIcon,
  ClockIcon,
  EyeSlashIcon,
  FloppyDiskIcon,
  GearIcon,
  LightningIcon,
  MinusIcon,
  PencilSimpleIcon,
  type Icon as PhosphorIcon,
  PlusIcon,
  ProhibitIcon,
  TableIcon,
  WarningCircleIcon,
  WarningIcon,
} from "@phosphor-icons/react";

import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";

const icons: Record<string, PhosphorIcon> = {
  add_field: PlusIcon,
  drop_field: MinusIcon,
  table: PlusIcon,
  type: ArrowsLeftRightIcon,
  modified: PencilSimpleIcon,
  pending: ClockIcon,
  "pending approval": ClockIcon,
  "review needed": ClockIcon,
  approved: CheckCircleIcon,
  applied: ChecksIcon,
  reviewed: CheckIcon,
  checked: CheckIcon,
  prepared: CheckIcon,
  configured: GearIcon,
  automatic: LightningIcon,
  saved: FloppyDiskIcon,
  superseded: ArrowCounterClockwiseIcon,
  rejected: ProhibitIcon,
  ignored: EyeSlashIcon,
  blocked: WarningIcon,
  failed: WarningCircleIcon,
};

const PipelineSchemaIcon: FC<{ kind: string; label?: string }> = ({ kind, label }) => {
  const variant =
    kind === "failed"
      ? IconVariant.ERROR
      : kind === "blocked" || kind === "review needed" || kind === "pending approval"
        ? IconVariant.WARNING
        : IconVariant.SECONDARY;
  return (
    <Icon
      component={icons[kind] ?? TableIcon}
      size={16}
      variant={variant}
      ariaLabel={label}
      tooltip={label}
    />
  );
};
export default PipelineSchemaIcon;
