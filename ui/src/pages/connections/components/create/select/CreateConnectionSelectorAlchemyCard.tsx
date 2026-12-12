import { type FC, useCallback } from "react";

import { css } from "@linaria/core";
import { CheckCircleIcon, MinusCircleIcon, XCircleIcon } from "@phosphor-icons/react";
import { match } from "ts-pattern";

import GridBackground, { GridBackgroundSize } from "@galaxy-io/dls/backgrounds/GridBackground";
import GalaxyAlchemyWordmark from "@galaxy-io/dls/brand/GalaxyAlchemyWordmark";
import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import { ChipSize } from "@galaxy-io/dls/chips/Chip";
import Spinner from "@galaxy-io/dls/feedback/Spinner";
import Icon, { IconVariant, IconWeight } from "@galaxy-io/dls/icons/Icon";
import Flex, { AlignItems, FlexDirection, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import Widget, { WidgetVariant } from "@galaxy-io/dls/widget/Widget";

import type { ConnectorSpec } from "@/gen/ingestion/v1/connectors_pb";

import AlchemyRuntimeIcon from "@/components/alchemy/AlchemyRuntimeIcon";
import ConnectionKindChip from "@/components/connections/ConnectionKindChip";
import ConnectorPreviewChip from "@/components/connections/ConnectorPreviewChip";
import { CONNECTOR_TILE_SIZE_TO_SIZE_MAP } from "@/components/connections/constants";
import { ConnectorTileSize } from "@/components/connections/types";
import { getConnectorDocsPath } from "@/components/connections/utils";

import {
  CREATE_CONNECTION_SELECTOR_ALCHEMY_CARD_SPAN,
  CREATE_CONNECTION_SELECTOR_ALCHEMY_DESCRIPTION,
  CREATE_CONNECTION_SELECTOR_ALCHEMY_DESCRIPTION_MAX_WIDTH,
  CREATE_CONNECTION_SELECTOR_ALCHEMY_OFF_DESCRIPTION,
  CREATE_CONNECTION_SELECTOR_ALCHEMY_STATUS_ICON_SIZE,
  CREATE_CONNECTION_SELECTOR_ALCHEMY_WORDMARK_SIZE,
  CREATE_CONNECTION_SELECTOR_CARD_MIN_HEIGHT,
} from "@/pages/connections/constants";

import { useListAlchemyFunctionsInfiniteQuery } from "@/api/queries/alchemy";

import { DOCUMENTATION_URL } from "@/constants";

import { getErrorMessage } from "@/utils/errors";

const CREATE_CONNECTION_SELECTOR_ALCHEMY_CARD_CSS = css`
  grid-column: span ${CREATE_CONNECTION_SELECTOR_ALCHEMY_CARD_SPAN};
  position: relative;
  isolation: isolate;
`;

const CREATE_CONNECTION_SELECTOR_ALCHEMY_TEXTURE_CSS = css`
  position: absolute;
  inset: 0;
  z-index: -1;
  mask-image: radial-gradient(ellipse at top right, black, transparent 70%);
`;

const CREATE_CONNECTION_SELECTOR_ALCHEMY_DOCS_CSS = css`
  pointer-events: auto;
`;

interface CreateConnectionSelectorAlchemyCardProps {
  connector: ConnectorSpec;
  onConnectorSelect: (connector: ConnectorSpec) => void;
}

const CreateConnectionSelectorAlchemyCard: FC<CreateConnectionSelectorAlchemyCardProps> = ({
  connector,
  onConnectorSelect,
}) => {
  const { data, isLoading, isError, error } = useListAlchemyFunctionsInfiniteQuery();
  const page = data?.pages[0];
  const isOff = page?.enabled === false;
  const isConnectable = page?.enabled === true && !isError;

  const handleConnect = useCallback(() => {
    onConnectorSelect(connector);
  }, [connector, onConnectorSelect]);

  const interactivity = isConnectable
    ? { isInteractive: true as const, onClick: handleConnect, ariaLabel: "Connect Alchemy" }
    : { isInteractive: false as const };

  const status = match({ isLoading, isError, isOff })
    .with({ isLoading: true }, () => (
      <Flex alignItems={AlignItems.CENTER} gap={8}>
        <Spinner ariaLabel="Checking Alchemy" />
        <Text variant={TextVariant.SECONDARY}>Checking</Text>
      </Flex>
    ))
    .with({ isError: true }, () => (
      <Flex direction={FlexDirection.COLUMN} gap={4} minWidth={0}>
        <Flex alignItems={AlignItems.CENTER} gap={8}>
          <Icon
            component={XCircleIcon}
            size={CREATE_CONNECTION_SELECTOR_ALCHEMY_STATUS_ICON_SIZE}
            weight={IconWeight.FILL}
            variant={IconVariant.ERROR}
          />
          <Text variant={TextVariant.SECONDARY}>Not responding</Text>
        </Flex>
        <Text size={TextSize.CAPTION} family={FontFamily.MONO} isSelectable>
          {getErrorMessage(error, "Alchemy did not respond.")}
        </Text>
      </Flex>
    ))
    .with({ isOff: true }, () => (
      <Flex alignItems={AlignItems.CENTER} gap={8}>
        <Icon
          component={MinusCircleIcon}
          size={CREATE_CONNECTION_SELECTOR_ALCHEMY_STATUS_ICON_SIZE}
          variant={IconVariant.TERTIARY}
        />
        <Text variant={TextVariant.SECONDARY}>Not configured</Text>
      </Flex>
    ))
    .otherwise(() => (
      <Flex alignItems={AlignItems.CENTER} gap={8}>
        <Icon
          component={CheckCircleIcon}
          size={CREATE_CONNECTION_SELECTOR_ALCHEMY_STATUS_ICON_SIZE}
          weight={IconWeight.FILL}
          variant={IconVariant.SUCCESS}
        />
        <Text variant={TextVariant.SECONDARY}>Available</Text>
        {page?.runtimes.map((runtime) => (
          <AlchemyRuntimeIcon
            key={runtime.id}
            label={runtime.label}
            darkIconUrl={runtime.darkIconUrl}
            lightIconUrl={runtime.lightIconUrl}
          />
        ))}
      </Flex>
    ));

  return (
    <Widget
      variant={WidgetVariant.PRIMARY}
      className={CREATE_CONNECTION_SELECTOR_ALCHEMY_CARD_CSS}
      {...interactivity}
    >
      {!isOff && (
        <GridBackground
          size={GridBackgroundSize.SMALL}
          className={CREATE_CONNECTION_SELECTOR_ALCHEMY_TEXTURE_CSS}
        />
      )}
      <Flex
        alignItems={AlignItems.STRETCH}
        direction={FlexDirection.COLUMN}
        gap={12}
        grow={1}
        minHeight={CREATE_CONNECTION_SELECTOR_CARD_MIN_HEIGHT}
        padding={[0, 0, 0, 4]}
      >
        <Flex
          justifyContent={JustifyContent.SPACE_BETWEEN}
          alignItems={AlignItems.CENTER}
          gap={8}
          minHeight={CONNECTOR_TILE_SIZE_TO_SIZE_MAP[ConnectorTileSize.LARGE]}
        >
          <GalaxyAlchemyWordmark size={CREATE_CONNECTION_SELECTOR_ALCHEMY_WORDMARK_SIZE} />
          <Flex alignItems={AlignItems.CENTER} gap={4}>
            <ConnectorPreviewChip isPreview={connector.isPreview} />
            <ConnectionKindChip kind={connector.kind} size={ChipSize.SMALL} />
          </Flex>
        </Flex>
        <FlexItem grow={1} maxWidth={CREATE_CONNECTION_SELECTOR_ALCHEMY_DESCRIPTION_MAX_WIDTH}>
          <Text variant={TextVariant.TERTIARY} size={TextSize.BODY_LG}>
            {isOff
              ? CREATE_CONNECTION_SELECTOR_ALCHEMY_OFF_DESCRIPTION
              : CREATE_CONNECTION_SELECTOR_ALCHEMY_DESCRIPTION}
          </Text>
        </FlexItem>
        <Flex justifyContent={JustifyContent.SPACE_BETWEEN} alignItems={AlignItems.CENTER} gap={16}>
          {status}
          <Flex alignItems={AlignItems.CENTER} gap={8}>
            <Button
              label="Read the docs"
              variant={ButtonVariant.SECONDARY}
              className={CREATE_CONNECTION_SELECTOR_ALCHEMY_DOCS_CSS}
              href={`${DOCUMENTATION_URL}${getConnectorDocsPath(connector.name, connector.kind)}`}
              isExternal
            />
            <Button
              label="Connect"
              variant={ButtonVariant.PRIMARY}
              isDisabled={!isConnectable}
              onClick={handleConnect}
            />
          </Flex>
        </Flex>
      </Flex>
    </Widget>
  );
};

export default CreateConnectionSelectorAlchemyCard;
