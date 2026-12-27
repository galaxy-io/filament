import { StrictMode } from "react";
import { createRoot } from "react-dom/client";

import App from "@/host/App";

import "@galaxy-io/dls/styles.css";
import "@galaxy-io/dls/tokens.css";
import "@galaxy-io/dls/fonts.css";
import "@galaxy-io/identity-ui/styles.css";
import "@/host/style.css";

import GalaxyProvider from "@galaxy-io/dls/theme/GalaxyProvider";

import TransportQueryClientProvider from "@/host/api/TransportQueryClientProvider";

const rootElement = document.getElementById("root");
if (!rootElement) {
  throw new Error("Root element not found");
}
const root = createRoot(rootElement);
root.render(
  <StrictMode>
    <GalaxyProvider>
      <TransportQueryClientProvider>
        <App />
      </TransportQueryClientProvider>
    </GalaxyProvider>
  </StrictMode>,
);
