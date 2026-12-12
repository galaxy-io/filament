import { useEffect } from "react";

import { parseAlchemyReturnSearch } from "@galaxy-io/alchemy-ui/links";

import { ALCHEMY_RETURN_CHANNEL } from "@/components/alchemy/constants";
import type { AlchemyReturnMessage } from "@/components/alchemy/types";

import { useFilamentLayoutSearch, useFilamentSearchUpdate } from "@/module/hooks";
import type { FilamentLayoutSearch } from "@/module/schemas";

export const useAlchemyReturnRelay = () => {
  const { alchemyRequest, alchemyFunctionId, alchemyFunctionVersion } = useFilamentLayoutSearch();
  const updateSearch = useFilamentSearchUpdate<FilamentLayoutSearch>();

  useEffect(() => {
    if (!alchemyRequest) return;
    const result = parseAlchemyReturnSearch({ alchemyFunctionId, alchemyFunctionVersion });
    if (result) {
      const channel = new BroadcastChannel(ALCHEMY_RETURN_CHANNEL);
      const message: AlchemyReturnMessage = {
        request: alchemyRequest,
        functionId: result.alchemyFunctionId,
        version: Number(result.alchemyFunctionVersion),
      };
      channel.postMessage(message);
      channel.close();
    }
    updateSearch(
      (prev) => ({
        ...prev,
        alchemyRequest: undefined,
        alchemyFunctionId: undefined,
        alchemyFunctionVersion: undefined,
      }),
      { replace: true },
    );
    window.close();
  }, [alchemyRequest, alchemyFunctionId, alchemyFunctionVersion, updateSearch]);
};
