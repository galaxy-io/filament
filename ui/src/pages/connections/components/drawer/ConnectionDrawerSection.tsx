import type { ComponentProps, FC, PropsWithChildren, ReactNode } from "react";

import Chip, { ChipSize, ChipVariant } from "@galaxy-io/dls/chips/Chip";
import Box from "@galaxy-io/dls/layout/Box";
import EmptyLayout, { EmptyLayoutSize } from "@galaxy-io/dls/layout/EmptyLayout";
import Flex, { AlignItems } from "@galaxy-io/dls/layout/Flex";
import Widget from "@galaxy-io/dls/widget/Widget";

interface ConnectionDrawerSectionProps {
  header: string;
  icon: ComponentProps<typeof Widget>["icon"];
  count: number | undefined;
  emptyHeader: string;
  emptyMessage: string;
  actions?: ReactNode;
  emptyActions?: ReactNode;
  isOpenInitial?: boolean;
  isFlush?: boolean;
}

const ConnectionDrawerSection: FC<PropsWithChildren<ConnectionDrawerSectionProps>> = ({
  header,
  icon,
  count,
  emptyHeader,
  emptyMessage,
  actions,
  emptyActions,
  isOpenInitial = false,
  isFlush = false,
  children,
}) => {
  return (
    <Widget
      isCollapsible
      header={header}
      icon={icon}
      actions={
        <Flex alignItems={AlignItems.CENTER} gap={8}>
          {actions}
          {count !== undefined && (
            <Chip
              hasBorder
              isPill
              count={count}
              size={ChipSize.SMALL}
              variant={ChipVariant.SECONDARY}
            />
          )}
        </Flex>
      }
      defaultIsOpen={isOpenInitial}
      isFlush={count !== 0 && isFlush}
    >
      {count === 0 ? (
        <Box padding={12}>
          <EmptyLayout
            size={EmptyLayoutSize.SMALL}
            header={emptyHeader}
            description={emptyMessage}
            actions={emptyActions}
          />
        </Box>
      ) : (
        children
      )}
    </Widget>
  );
};

export default ConnectionDrawerSection;
