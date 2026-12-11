import { type FC, useState } from "react";

import { CubeIcon, PlusIcon } from "@phosphor-icons/react";

import SelectInput, { type SelectOption } from "@galaxy-io/dls/inputs/SelectInput";

import type { AlchemyFunction } from "@/gen/ingestion/v1/alchemy_pb";

import AlchemyRuntimeIcon from "@/components/alchemy/AlchemyRuntimeIcon";
import { ALCHEMY_NEW_FUNCTION_OPTION_ID } from "@/components/alchemy/constants";
import { useAlchemyReturn } from "@/components/alchemy/hooks/useAlchemyReturn";
import {
  getAlchemyCreateFunctionHref,
  getAlchemyFunctionOption,
  getAlchemySourceFunctionDisabledReason,
  hasAlchemyRuntimeIcon,
} from "@/components/alchemy/utils";
import { INPUT_VARIANT_TO_SELECT_INPUT_VARIANT_MAP } from "@/components/fields/constants";
import type { FieldComponentProps } from "@/components/fields/types";

import { useGalaxyProductUrl } from "@/module/GalaxyProductsProvider";
import { GalaxyProduct } from "@/module/types";

import {
  createGetAlchemyFunctionInput,
  createListAlchemyFunctionsInput,
  useGetAlchemyFunctionQuery,
  useListAlchemyFunctionsInfiniteQuery,
} from "@/api/queries/alchemy";

const createFunctionOption = (fn: AlchemyFunction): SelectOption => ({
  ...getAlchemyFunctionOption(fn, getAlchemySourceFunctionDisabledReason),
  ...(hasAlchemyRuntimeIcon(fn)
    ? {
        leading: (
          <AlchemyRuntimeIcon
            label={fn.runtime}
            darkIconUrl={fn.runtimeDarkIconUrl}
            lightIconUrl={fn.runtimeLightIconUrl}
          />
        ),
      }
    : { icon: CubeIcon }),
});

const ConnectionFormAlchemyFunction: FC<FieldComponentProps> = ({
  field,
  value,
  onChange,
  variant,
  error,
  isDisabled = false,
  label,
}) => {
  const alchemyUrl = useGalaxyProductUrl(GalaxyProduct.ALCHEMY);
  const functionId = typeof value === "string" ? value : "";
  const [search, setSearch] = useState("");
  const [request, setRequest] = useState<string | null>(null);
  useAlchemyReturn(request, (createdId) => {
    setRequest(null);
    onChange(createdId);
  });
  const { data, isLoading, isError, hasNextPage, isFetchingNextPage, fetchNextPage } =
    useListAlchemyFunctionsInfiniteQuery({ input: createListAlchemyFunctionsInput(search) });
  const { data: selectedData } = useGetAlchemyFunctionQuery({
    input: createGetAlchemyFunctionInput(functionId),
    options: { enabled: functionId !== "" },
  });
  const functions = data?.pages.flatMap((page) => page.functions) ?? [];
  const selected = selectedData?.function;

  const functionOptions = functions.map(createFunctionOption);
  if (functionId !== "" && !functions.some((fn) => fn.id === functionId)) {
    functionOptions.push(
      selected
        ? createFunctionOption(selected)
        : { id: functionId, label: functionId, icon: CubeIcon },
    );
  }
  const pinned: SelectOption[] = alchemyUrl
    ? [{ id: ALCHEMY_NEW_FUNCTION_OPTION_ID, label: "New function", icon: PlusIcon }]
    : [];

  return (
    <SelectInput
      label={label}
      labelTooltip={field.help || undefined}
      isRequired={field.required}
      error={error}
      options={[...pinned, ...functionOptions]}
      value={functionId || null}
      onChange={(id) => {
        if (id !== ALCHEMY_NEW_FUNCTION_OPTION_ID) {
          onChange(id);
          return;
        }
        if (!alchemyUrl) return;
        const next = crypto.randomUUID();
        setRequest(next);
        window.open(
          getAlchemyCreateFunctionHref(alchemyUrl, window.location.href, next, undefined),
          "_blank",
          "noopener,noreferrer",
        );
      }}
      pinnedIds={pinned.map((option) => option.id)}
      isSearchable={!isDisabled}
      onSearch={setSearch}
      onEndReached={() => {
        if (hasNextPage) void fetchNextPage();
      }}
      isLoading={isLoading || isFetchingNextPage}
      placeholder={isError ? "Alchemy is unavailable" : `Select ${label}...`}
      emptyMessage={search ? "No matching functions" : "No functions yet"}
      variant={variant && INPUT_VARIANT_TO_SELECT_INPUT_VARIANT_MAP[variant]}
      isError={isError}
      isDisabled={isDisabled}
      fillWidth
    />
  );
};

export default ConnectionFormAlchemyFunction;
