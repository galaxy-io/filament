import { type AlchemyFlowContract, createAlchemyFunctionHref } from "@galaxy-io/alchemy-ui/links";
import type { SelectOption } from "@galaxy-io/dls/inputs/SelectInput";

import { AlchemyContractKind, type AlchemyFunction } from "@/gen/ingestion/v1/alchemy_pb";

import { ALCHEMY_REQUEST_PARAM, ALCHEMY_RETURN_LABEL } from "@/components/alchemy/constants";
import type { AlchemyReturnMessage } from "@/components/alchemy/types";

export const getAlchemyFunctionDisabledReason = (fn: AlchemyFunction): string | undefined => {
  if (fn.contractKind !== AlchemyContractKind.ARROW) return "Needs an Arrow contract";
  if (fn.currentVersion === 0n) return "No version is ready yet";
  return undefined;
};

export const hasAlchemyRuntimeIcon = (fn: {
  runtimeDarkIconUrl: string;
  runtimeLightIconUrl: string;
}): boolean => fn.runtimeDarkIconUrl !== "" && fn.runtimeLightIconUrl !== "";

export const getAlchemyFunctionOption = (fn: AlchemyFunction): SelectOption => {
  const disabledReason = getAlchemyFunctionDisabledReason(fn);
  return {
    id: fn.id,
    label: fn.name || fn.id,
    description: [fn.runtime, fn.currentVersion > 0n ? `v${fn.currentVersion}` : ""]
      .filter(Boolean)
      .join(" "),
    isDisabled: disabledReason !== undefined,
    disabledReason,
  };
};

export const getAlchemyCreateFunctionHref = (
  alchemyUrl: string,
  returnTo: string,
  request: string,
  contract: AlchemyFlowContract | undefined,
): string => {
  const url = new URL(returnTo);
  url.searchParams.set(ALCHEMY_REQUEST_PARAM, request);
  return createAlchemyFunctionHref(alchemyUrl, url.toString(), {
    contract,
    returnLabel: ALCHEMY_RETURN_LABEL,
  });
};

export const parseAlchemyReturnMessage = (data: unknown): AlchemyReturnMessage | undefined => {
  if (typeof data !== "object" || data === null) return undefined;
  const { request, functionId, version } = data as Record<string, unknown>;
  return typeof request === "string" &&
    typeof functionId === "string" &&
    typeof version === "number"
    ? { request, functionId, version }
    : undefined;
};
