import type { FC, MouseEvent } from "react";

import { CubeIcon } from "@phosphor-icons/react";

import Chip, { ChipSize, ChipVariant } from "@galaxy-io/dls/chips/Chip";

import type { AlchemyFunction } from "@/gen/ingestion/v1/alchemy_pb";

import AlchemyRuntimeIcon from "@/components/alchemy/AlchemyRuntimeIcon";
import { formatAlchemyFunctionName, hasAlchemyRuntimeIcon } from "@/components/alchemy/utils";

import { getAlchemyWorkbenchUrl } from "@/pages/pipelines/components/transform/utils";

import { useGalaxyProductUrl } from "@/module/GalaxyProductsProvider";
import { GalaxyProduct } from "@/module/types";

import { createGetAlchemyFunctionInput, useGetAlchemyFunctionQuery } from "@/api/queries/alchemy";

interface PipelineTransformFieldsAlchemyFunctionChipProps {
  functionId: AlchemyFunction["id"];
  version: number;
}

const PipelineTransformFieldsAlchemyFunctionChip: FC<
  PipelineTransformFieldsAlchemyFunctionChipProps
> = ({ functionId, version }) => {
  const { data } = useGetAlchemyFunctionQuery({ input: createGetAlchemyFunctionInput(functionId) });
  const alchemyUrl = useGalaxyProductUrl(GalaxyProduct.ALCHEMY);
  const fn = data?.function;
  const workbenchUrl = alchemyUrl
    ? getAlchemyWorkbenchUrl(alchemyUrl, functionId, fn?.runtimeHandlerPath)
    : undefined;
  return (
    <Chip
      label={formatAlchemyFunctionName(fn?.name ?? "", functionId, version)}
      variant={ChipVariant.TERTIARY}
      size={ChipSize.SMALL}
      hasBorder
      {...(workbenchUrl && {
        tooltip: "Open in alchemy",
        onClick: (event: MouseEvent<HTMLButtonElement>) => {
          event.stopPropagation();
          window.open(workbenchUrl, "_blank", "noopener,noreferrer");
        },
      })}
      {...(fn && hasAlchemyRuntimeIcon(fn)
        ? {
            leading: (
              <AlchemyRuntimeIcon
                label={fn.runtime}
                darkIconUrl={fn.runtimeDarkIconUrl}
                lightIconUrl={fn.runtimeLightIconUrl}
              />
            ),
          }
        : { icon: CubeIcon })}
    />
  );
};

export default PipelineTransformFieldsAlchemyFunctionChip;
