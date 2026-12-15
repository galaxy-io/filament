import { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";

import type { FilamentFlowSeed } from "@/module/schemas";

export const CONNECTOR_GRID_MIN_COLUMN_WIDTH = 320;
export const CONNECTION_PIPELINES_PAGE_SIZE = 1000;
export const CREATE_CONNECTION_SELECTOR_GHOST_COUNT = 8;
export const CREATE_CONNECTION_SELECTOR_GRID_COLUMNS = "repeat(4, minmax(0, 1fr))";

export const CREATE_CONNECTION_SELECTOR_CARD_MIN_HEIGHT = 150;
export const CREATE_CONNECTION_SELECTOR_ALCHEMY_CARD_SPAN = 2;
export const CREATE_CONNECTION_SELECTOR_ALCHEMY_STATUS_ICON_SIZE = 14;
export const CREATE_CONNECTION_SELECTOR_ALCHEMY_WORDMARK_SIZE = 24;
export const CREATE_CONNECTION_SELECTOR_ALCHEMY_DESCRIPTION_MAX_WIDTH = 480;
export const CREATE_CONNECTION_SELECTOR_ALCHEMY_DESCRIPTION =
  "Build any source you can imagine. A function calls an API, search or page, and the rows it returns become a table you can load into any sink.";
export const CREATE_CONNECTION_SELECTOR_ALCHEMY_OFF_DESCRIPTION =
  "Build any source you can imagine. Alchemy comes with Galaxy and runs alongside Filament. Set it up to turn an API, search or page into rows you can load into any sink.";

export const CONNECTOR_KIND_TO_DESCRIPTION_MAP: Record<ConnectorKind, string> = {
  [ConnectorKind.UNSPECIFIED]: "All connector types",
  [ConnectorKind.SOURCE]: "Ingest data from external systems",
  [ConnectorKind.SINK]: "Send data to external destinations",
};

export const CONNECTOR_KIND_TO_DOCS_PATH_MAP: Record<ConnectorKind, string> = {
  [ConnectorKind.UNSPECIFIED]: "/pages/connectors/overview/introduction",
  [ConnectorKind.SOURCE]: "/pages/connectors/overview/introduction#sources",
  [ConnectorKind.SINK]: "/pages/connectors/overview/introduction#sinks",
};

export const CONNECTOR_KIND_TO_EMPTY_MESSAGE_MAP: Record<
  ConnectorKind.SOURCE | ConnectorKind.SINK,
  string
> = {
  [ConnectorKind.SOURCE]: "Connect data sources to move data in.",
  [ConnectorKind.SINK]: "Connect data sinks to move data out.",
};

export const CONNECTOR_KIND_TO_PIPELINE_SEED_MAP: Record<
  ConnectorKind,
  (connectionId: Connection["id"]) => FilamentFlowSeed
> = {
  [ConnectorKind.UNSPECIFIED]: () => ({}),
  [ConnectorKind.SOURCE]: (sourceId) => ({ sourceId }),
  [ConnectorKind.SINK]: (sinkId) => ({ sinkIds: [sinkId] }),
};
