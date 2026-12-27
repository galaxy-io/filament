import type { FC } from "react";

import { RouterProvider } from "@tanstack/react-router";

import IdentityProvider from "@galaxy-io/identity-ui/IdentityProvider";

import { IDENTITY_CONFIG } from "@/host/identity/constants";
import { router } from "@/host/router";

const App: FC = () => {
  return (
    <IdentityProvider config={IDENTITY_CONFIG}>
      <RouterProvider router={router} />
    </IdentityProvider>
  );
};

export default App;
