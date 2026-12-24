import type { FC } from "react";

import { GithubLogoIcon } from "@phosphor-icons/react";

import { MenuItem } from "@galaxy-io/dls/menu/Menu";
import IdentityAccountMenu from "@galaxy-io/identity-ui/IdentityAccountMenu";

import { useIsMainLayoutSidebarCollapsed } from "@/layouts/main/MainLayoutSidebarProvider";

import { IDENTITY_SETTINGS_BASE } from "@/host/identity/constants";

import { GITHUB_REPO_URL } from "@/constants";

const AppLayoutAccountMenu: FC = () => {
  const isCollapsed = useIsMainLayoutSidebarCollapsed();

  return (
    <IdentityAccountMenu
      base={IDENTITY_SETTINGS_BASE}
      isCollapsed={isCollapsed}
      items={
        <MenuItem label="Star on GitHub" icon={GithubLogoIcon} href={GITHUB_REPO_URL} isExternal />
      }
    />
  );
};

export default AppLayoutAccountMenu;
