import type { FC } from "react";

import { styled } from "@linaria/react";

import Flex, { AlignItems } from "@galaxy-io/dls/layout/Flex";
import { FOCUS_RING, HAIRLINE_WIDTH, INTERACTIVE_RESET } from "@galaxy-io/dls/styles/mixins";
import Text, { TextSize, TextVariant, TextWeight } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import { t } from "@galaxy-io/dls/theme/tokens/t";

import { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";

import ConnectorTile from "@/components/connections/ConnectorTile";
import { ConnectorTileSize } from "@/components/connections/types";

import {
  PIPELINE_CANVAS_ROUTES_ISLAND_HEIGHT,
  PIPELINE_CANVAS_ROUTES_ROW_HEIGHT,
} from "@/pages/pipelines/canvas/routes/constants";
import PipelineCanvasRoutesEdgeSvg from "@/pages/pipelines/canvas/routes/PipelineCanvasRoutesEdgeSvg";
import PipelineSchemaIcon from "@/pages/pipelines/schema/PipelineSchemaIcon";
import { isBlocked, type ReviewRow } from "@/pages/pipelines/schema/useSchemaReviews";

const Route = styled.button`
  ${INTERACTIVE_RESET}
  ${FOCUS_RING}
  display: flex;
  align-items: center;
  height: ${PIPELINE_CANVAS_ROUTES_ROW_HEIGHT}px;
  width: 100%;
  text-align: left;
  cursor: pointer;
  container-type: inline-size;
`;

const Endpoint = styled.span`
  display: flex;
  align-items: center;
  gap: ${t.space[8]};
  height: ${PIPELINE_CANVAS_ROUTES_ISLAND_HEIGHT}px;
  padding: 0 ${t.space[8]} 0 ${t.space[4]};
  background: ${t.color.background.secondary};
  border: ${HAIRLINE_WIDTH} solid ${t.color.border.primary};
  border-radius: ${t.radius.lg};
  flex: 0 1 300px;
  min-width: 0;

  &:last-child {
    flex-basis: 180px;
    min-width: min(112px, 33%);
  }

  button:hover & {
    border-color: ${t.color.border.hovered};
  }

  button[aria-pressed="true"] & {
    border-color: ${t.color.solid.primary.background};
  }
`;

const SourceName = styled.span`
  min-width: 0;
  max-width: 42%;

  @container (max-width: 470px) {
    display: none;
  }
`;

const Link = styled.span`
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  height: 100%;
  flex: 1 0 176px;

  @container (max-width: 470px) {
    flex-basis: 120px;
  }

  @container (max-width: 340px) {
    flex-basis: 48px;
  }
`;

const Label = styled.span`
  position: relative;
  background: ${t.color.background.base};
  padding: 0 ${t.space[8]};
  white-space: nowrap;

  @container (max-width: 340px) {
    [data-summary] {
      display: none;
    }
  }
`;

const Summary = styled.span`
  @container (max-width: 470px) {
    display: none;
  }
`;

const Count = styled.span`
  @container (width > 470px) {
    display: none;
  }
`;

const summary = (row: ReviewRow) => {
  if (row.revision?.policy === "review") return "New table";
  const proposals = row.revision?.proposals ?? [];
  const added = proposals.filter((p) => p.kind === "add_field").length;
  const removed = proposals.filter((p) => p.kind === "drop_field").length;
  const modified = proposals.length - added - removed;
  if ((removed && added && modified) || proposals.length >= 100)
    return `${proposals.length} changes`;
  return (
    [modified && `${modified} modified`, added && `${added} added`, removed && `${removed} removed`]
      .filter(Boolean)
      .join(" · ") || "Review required"
  );
};

interface Props {
  row: ReviewRow;
  source?: Connection;
  sink?: Connection;
  done: boolean;
  added: boolean;
  selected: boolean;
  onSelect: () => void;
}
const PipelineSchemaRoute: FC<Props> = ({ row, source, sink, done, added, selected, onSelect }) => {
  const blocked = isBlocked(row) && !done;
  const kind = row.ignored
    ? "ignored"
    : done
      ? "reviewed"
      : blocked
        ? "blocked"
        : row.discovered
          ? "table"
          : "modified";
  const label = added
    ? "Approved"
    : row.ignored
      ? "Ignored"
      : done
        ? "Reviewed"
        : blocked
          ? "Blocked"
          : summary(row);
  const count = row.revision?.proposals.length ?? 0;
  const compact =
    kind === "modified" && count ? `${count} ${count === 1 ? "change" : "changes"}` : label;
  const from = source?.name ?? row.edge.source;
  const to = sink?.name ?? row.edge.target;
  const description = `${from} / ${row.resource} → ${to} · ${label}`;
  return (
    <Route
      type="button"
      aria-label={description}
      title={description}
      aria-pressed={selected}
      onClick={onSelect}
    >
      <Endpoint>
        <ConnectorTile
          connector={source?.connector ?? ""}
          kind={ConnectorKind.SOURCE}
          size={ConnectorTileSize.SMALL}
          isDeleted={!!source?.deletedAt}
        />
        <SourceName>
          <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY} lineClamp={1}>
            {from} /
          </Text>
        </SourceName>
        <Text
          family={FontFamily.MONO}
          size={TextSize.BODY_SM}
          weight={TextWeight.MEDIUM}
          lineClamp={1}
        >
          {row.resource}
        </Text>
      </Endpoint>
      <Link>
        <PipelineCanvasRoutesEdgeSvg groupIndex={0} isSelected={selected} isRunning={false} />
        <Label>
          <Flex alignItems={AlignItems.CENTER} gap={4}>
            <PipelineSchemaIcon kind={kind} />
            <Summary data-summary>
              <Text variant={TextVariant.SECONDARY} size={TextSize.BODY_SM}>
                {label}
              </Text>
            </Summary>
            <Count data-summary>
              <Text variant={TextVariant.SECONDARY} size={TextSize.BODY_SM}>
                {compact}
              </Text>
            </Count>
          </Flex>
        </Label>
      </Link>
      <Endpoint>
        <ConnectorTile
          connector={sink?.connector ?? ""}
          kind={ConnectorKind.SINK}
          size={ConnectorTileSize.SMALL}
          isDeleted={!!sink?.deletedAt}
        />
        <Text size={TextSize.BODY_SM} lineClamp={1}>
          {to}
        </Text>
      </Endpoint>
    </Route>
  );
};
export default PipelineSchemaRoute;
