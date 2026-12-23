import { createFileRoute } from "@tanstack/react-router";

import { identity } from "@/host/identity/routes";
import AppLayout from "@/host/layouts/app/AppLayout";

export const Route = createFileRoute("/_app")({
  beforeLoad: identity.requireSession,
  component: AppLayout,
});
