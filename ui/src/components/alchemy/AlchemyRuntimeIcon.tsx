import type { FC } from "react";

import { styled } from "@linaria/react";

import { GalaxyTheme } from "@galaxy-io/dls/theme/enums";
import { useGalaxyTheme } from "@galaxy-io/dls/theme/useGalaxyTheme";

import type { AlchemyRuntime } from "@/gen/ingestion/v1/alchemy_pb";

import { ALCHEMY_RUNTIME_ICON_SIZE } from "@/components/alchemy/constants";

const Icon = styled.img`
  flex-shrink: 0;
  width: ${ALCHEMY_RUNTIME_ICON_SIZE}px;
  height: ${ALCHEMY_RUNTIME_ICON_SIZE}px;
`;

interface AlchemyRuntimeIconProps {
  label: AlchemyRuntime["label"];
  darkIconUrl: AlchemyRuntime["darkIconUrl"];
  lightIconUrl: AlchemyRuntime["lightIconUrl"];
}

const AlchemyRuntimeIcon: FC<AlchemyRuntimeIconProps> = ({ label, darkIconUrl, lightIconUrl }) => {
  const { activeTheme } = useGalaxyTheme();
  return <Icon src={activeTheme === GalaxyTheme.DARK ? darkIconUrl : lightIconUrl} alt={label} />;
};

export default AlchemyRuntimeIcon;
