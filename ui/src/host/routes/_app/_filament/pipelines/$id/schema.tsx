import { createFileRoute } from "@tanstack/react-router";

import PipelineSchemaPage from "@/pages/pipelines/PipelineSchemaPage";

import { pipelineSchemaRouteOptions } from "@/module/routes";

export const Route = createFileRoute("/_app/_filament/pipelines/$id/schema")({
  ...pipelineSchemaRouteOptions,
  component: PipelineSchemaPage,
});
