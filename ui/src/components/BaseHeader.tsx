import type { FC } from "react";

import type { Icon as PhosphorIcon } from "@phosphor-icons/react";
import { XIcon } from "@phosphor-icons/react";

import Button, { ButtonSize, ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";
import Flex, { AlignItems, FlexDirection, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text, { TextSize, TextVariant, TextWeight } from "@galaxy-io/dls/text/Text";
import type { FontFamily, Space } from "@galaxy-io/dls/theme/enums";

export enum BaseHeaderSize {
  SMALL = "SMALL",
  MEDIUM = "MEDIUM",
  LARGE = "LARGE",
}

interface BaseHeaderProps {
  title: string;
  family?: FontFamily;
  size?: BaseHeaderSize;
  icon?: PhosphorIcon;
  description?: string;
  actions?: React.ReactNode[];
  onClose?: () => void;
}

const BASE_HEADER_SIZE_TO_TITLE_SIZE_MAP: Record<BaseHeaderSize, TextSize> = {
  [BaseHeaderSize.SMALL]: TextSize.BODY_MD,
  [BaseHeaderSize.MEDIUM]: TextSize.BODY_LG,
  [BaseHeaderSize.LARGE]: TextSize.HEADING_SM,
};

const BASE_HEADER_SIZE_TO_ICON_SIZE_MAP: Record<BaseHeaderSize, number> = {
  [BaseHeaderSize.SMALL]: 14,
  [BaseHeaderSize.MEDIUM]: 15,
  [BaseHeaderSize.LARGE]: 20,
};

const BASE_HEADER_SIZE_TO_ICON_SLOT_MAP: Record<BaseHeaderSize, number> = {
  [BaseHeaderSize.SMALL]: 14,
  [BaseHeaderSize.MEDIUM]: 16,
  [BaseHeaderSize.LARGE]: 20,
};

const BASE_HEADER_SIZE_TO_GAP_MAP: Record<BaseHeaderSize, Space> = {
  [BaseHeaderSize.SMALL]: 8,
  [BaseHeaderSize.MEDIUM]: 8,
  [BaseHeaderSize.LARGE]: 16,
};

const BaseHeader: FC<BaseHeaderProps> = ({
  title,
  family,
  icon,
  description,
  actions,
  size = BaseHeaderSize.MEDIUM,
  onClose,
}) => {
  const alignItems = onClose && description ? AlignItems.START : AlignItems.CENTER;
  return (
    <Flex alignItems={alignItems} gap={8} fillWidth>
      <Flex
        direction={FlexDirection.COLUMN}
        gap={2}
        grow={1}
        basis={0}
        minWidth={0}
        overflow="hidden"
      >
        <Flex
          alignItems={AlignItems.CENTER}
          gap={BASE_HEADER_SIZE_TO_GAP_MAP[size]}
          minWidth={0}
          fillWidth
        >
          {icon && (
            <Flex
              justifyContent={JustifyContent.CENTER}
              width={BASE_HEADER_SIZE_TO_ICON_SLOT_MAP[size]}
              shrink={0}
            >
              <Icon
                component={icon}
                size={BASE_HEADER_SIZE_TO_ICON_SIZE_MAP[size]}
                variant={IconVariant.SECONDARY}
              />
            </Flex>
          )}
          <FlexItem grow={1} minWidth={0}>
            <Text
              size={BASE_HEADER_SIZE_TO_TITLE_SIZE_MAP[size]}
              family={family}
              weight={TextWeight.MEDIUM}
              lineClamp={1}
            >
              {title}
            </Text>
          </FlexItem>
        </Flex>
        {description && (
          <Text isProse variant={TextVariant.SECONDARY}>
            {description}
          </Text>
        )}
      </Flex>
      <Flex alignItems={AlignItems.CENTER} gap={8} shrink={0}>
        {actions}
        {onClose && (
          <Button
            icon={XIcon}
            ariaLabel="Close"
            variant={ButtonVariant.TERTIARY}
            size={ButtonSize.SMALL}
            onClick={onClose}
          />
        )}
      </Flex>
    </Flex>
  );
};

export default BaseHeader;
