import type { FC } from "react";

import { LockSimpleIcon } from "@phosphor-icons/react";

import ErrorLayout from "@galaxy-io/dls/layout/ErrorLayout";
import PageLayout from "@galaxy-io/dls/layout/PageLayout";

import SettingsServiceAccountsContent from "@/pages/settings/components/service-accounts/SettingsServiceAccountsContent";

import { useSuspenseTeamAccess } from "@/api/queries/access";

const ServiceAccountsPage: FC = () => {
  const { canManage, isEnforced } = useSuspenseTeamAccess();

  if (canManage !== true) {
    return (
      <PageLayout header="Service accounts">
        <ErrorLayout
          icon={LockSimpleIcon}
          header="Admins only"
          description="Ask an admin of this organization to manage service accounts."
        />
      </PageLayout>
    );
  }

  return <SettingsServiceAccountsContent hasRoles={!isEnforced} />;
};

export default ServiceAccountsPage;
