import type { FC } from "react";

import { ShieldCheckIcon } from "@phosphor-icons/react";

import Button, { ButtonSize, ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Alert from "@galaxy-io/dls/feedback/Alert";

import { useGalaxyProductUrl } from "@/module/GalaxyProductsProvider";
import { GalaxyProduct } from "@/module/types";

const SettingsLatchkeyBanner: FC = () => {
  const latchkeyUrl = useGalaxyProductUrl(GalaxyProduct.LATCHKEY);

  return (
    <Alert
      isBanner
      icon={ShieldCheckIcon}
      header="Roles are managed in Latchkey"
      actions={
        latchkeyUrl && (
          <Button
            label="Open Latchkey"
            size={ButtonSize.SMALL}
            variant={ButtonVariant.SECONDARY}
            href={latchkeyUrl}
            isExternal
          />
        )
      }
    >
      Filament reads what each member and service account can do from Latchkey.
    </Alert>
  );
};

export default SettingsLatchkeyBanner;
