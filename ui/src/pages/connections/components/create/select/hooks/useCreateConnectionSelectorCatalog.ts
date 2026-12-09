import { useMemo } from "react";

import { isSearchMatch } from "@galaxy-io/dls/utils/search";

import { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import type { ConnectorSpec } from "@/gen/ingestion/v1/connectors_pb";

import { formatConnectorName, getConnectorFamily } from "@/components/connections/utils";

import { useListConnectorsQuery } from "@/api/queries/connectors";
import { MAX_LIST_SEARCH_LENGTH } from "@/api/utils";

export const useCreateConnectionSelectorCatalog = (
  kind: ConnectorKind,
  connectorSearch: string,
) => {
  const { data, error, isLoading } = useListConnectorsQuery();

  const families = useMemo(() => {
    const catalog = data?.connectors ?? [];
    const byKey = new Map<string, ConnectorSpec>();
    for (const connector of catalog) {
      if (kind !== ConnectorKind.UNSPECIFIED && connector.kind !== kind) continue;
      const family = getConnectorFamily(connector, catalog);
      byKey.set(`${family.kind}:${family.name}`, family);
    }
    return [...byKey.values()].sort((a, b) =>
      formatConnectorName(a).localeCompare(formatConnectorName(b)),
    );
  }, [data?.connectors, kind]);

  const searchedFamilies = useMemo(() => {
    const term = connectorSearch.slice(0, MAX_LIST_SEARCH_LENGTH);
    return families.filter((connector) =>
      isSearchMatch(term, connector.name, connector.displayName, connector.description),
    );
  }, [families, connectorSearch]);

  return { familyCount: families.length, searchedFamilies, error, isLoading };
};
