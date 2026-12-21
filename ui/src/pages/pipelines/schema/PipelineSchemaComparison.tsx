import { type FC, type ReactNode, useState } from "react";

import { ArrowRightIcon, KeyIcon } from "@phosphor-icons/react";

import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";
import ToggleInput, {
  ToggleInputSize,
  ToggleInputVariant,
} from "@galaxy-io/dls/inputs/ToggleInput";
import Divider from "@galaxy-io/dls/layout/Divider";
import Flex, { AlignItems, FlexDirection, FlexWrap } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text, { TextSize, TextVariant, TextWeight } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";

import type { SchemaColumn } from "@/gen/ingestion/v1/runs_pb";

import PipelineSchemaIcon from "@/pages/pipelines/schema/PipelineSchemaIcon";
import type { ReviewRow } from "@/pages/pipelines/schema/useSchemaReviews";

import { usePipelineParams } from "@/module/hooks";

import { createGetPipelineInput, useSuspenseGetPipelineQuery } from "@/api/queries/pipelines";

interface Props {
  row: ReviewRow;
  decision: (name: string, impact?: string) => ReactNode;
  editor?: (name: string) => ReactNode;
}

const columnLabels: Record<string, string> = {
  blocked: "Blocked",
  rejected: "Rejected",
  ignored: "Excluded",
  add_field: "New column",
  drop_field: "Removed column",
  type: "Type change",
  modified: "Modified column",
};

const format = (column: SchemaColumn) => {
  if (column.resolutionMicros) return `${column.type} · ${column.resolutionMicros} µs`;
  if (column.precision) return `${column.type}(${column.precision}, ${column.scale})`;
  if (column.length) return `${column.type}(${column.length})`;
  return column.type;
};
const describe = (
  column: SchemaColumn | undefined,
  other: SchemaColumn | undefined,
  override?: string,
) => {
  if (!column) return "Absent";
  const parts = [override || format(column)];
  if (other && column.nullable !== other.nullable)
    parts.push(column.nullable ? "Nullable" : "Not null");
  if (other && column.primaryKey !== other.primaryKey)
    parts.push(column.primaryKey ? "Primary key" : "Non-key");
  return parts.join(" · ");
};

const impact = (col: SchemaColumn, strict: boolean) => {
  if (strict) return "The table fails if a value needs adjustment.";
  if (col.length) return `Values longer than ${col.length} characters will be truncated.`;
  if (col.precision)
    return `Values will be rounded to ${col.scale} decimal places. Overflow ${col.nullable ? "becomes null" : "fails the table"}.`;
  return "";
};

const PipelineSchemaComparison: FC<Props> = ({ row, decision, editor }) => {
  const { id } = usePipelineParams();
  const { data } = useSuspenseGetPipelineQuery({ input: createGetPipelineInput(id) });
  const [view, setView] = useState<"changes" | "all">("changes");
  const { revision, edge, resource } = row;
  if (!revision) return null;
  const draft = edge.data;
  const columns = draft?.columns?.find((c) => c.resource === resource)?.columns;
  const source = new Map(revision.source.map((f) => [f.name, f]));
  const before = new Map(revision.destinationBefore.map((f) => [f.name, f]));
  const proposed = new Map(revision.landed.map((f) => [f.name, f]));
  const changes = new Map<string, typeof revision.proposals>();
  for (const proposal of revision.proposals) {
    if (!proposal.column) continue;
    const group = changes.get(proposal.column) ?? [];
    group.push(proposal);
    changes.set(proposal.column, group);
  }
  const names = [
    ...new Set([...source.keys(), ...proposed.keys(), ...before.keys(), ...changes.keys()]),
  ];
  const full = view === "all" || !changes.size;
  const visible = full ? names : names.filter((name) => changes.has(name));
  return (
    <Flex direction={FlexDirection.COLUMN} fillWidth>
      <Flex alignItems={AlignItems.CENTER} padding={[12, 16]} gap={12} fillWidth>
        <ToggleInput<"changes" | "all">
          ariaLabel="Columns to show"
          size={ToggleInputSize.SMALL}
          variant={ToggleInputVariant.PRIMARY}
          options={[
            { id: "changes", label: `Changes (${changes.size})` },
            { id: "all", label: `Full schema (${names.length})` },
          ]}
          value={changes.size ? view : "all"}
          onChange={setView}
        />
        <FlexItem grow={1} />
        <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
          {full ? "Source → Expected output" : "Current → Proposed"}
        </Text>
      </Flex>
      {!changes.size && (
        <Flex padding={[8, 16]}>
          <Text variant={TextVariant.SECONDARY}>
            Check the destination schema and key settings before retrying.
          </Text>
        </Flex>
      )}
      {visible.map((name) => {
        const previous = before.get(name);
        const group = changes.get(name) ?? [];
        const change = group.find((p) => p.kind === "type") ?? group[0];
        const nullabilityBlocked = group.some((p) => p.kind === "nullability" && !p.allowed);
        const kept = draft?.keepLimits?.includes(name) || draft?.retainColumns?.includes(name);
        const rejected = change && draft?.rejectedChanges?.[name] === change.token;
        const excluded = change?.kind === "add_field" && columns && !columns.includes(name);
        const size = draft?.columnTypes?.[name];
        const out = excluded ? undefined : kept || rejected ? previous : proposed.get(name);
        const addition = change?.kind === "add_field";
        const removed = change?.kind === "drop_field";
        const blocked = nullabilityBlocked || (change && !change.allowed && !kept && !excluded);
        const kind = blocked
          ? "blocked"
          : rejected
            ? "rejected"
            : excluded
              ? "ignored"
              : addition || removed || change?.kind === "type"
                ? change.kind
                : "modified";
        const left = full ? source.get(name) : previous;
        const current = describe(left, out);
        const next = describe(out, left, kept || rejected ? undefined : size);
        const showPair = full || (left && out && current !== next);
        const hint =
          previous && kept && change?.kind === "type"
            ? impact(previous, !!data.pipeline?.disableConformance)
            : "";
        return (
          <Flex key={name} direction={FlexDirection.COLUMN} fillWidth>
            <Divider />
            <Flex direction={FlexDirection.COLUMN} gap={8} padding={[8, 16]} fillWidth>
              <Flex alignItems={AlignItems.CENTER} gap={12} fillWidth>
                {change && <PipelineSchemaIcon kind={kind} label={columnLabels[kind]} />}
                <Flex
                  alignItems={AlignItems.CENTER}
                  wrap={FlexWrap.WRAP}
                  grow={1}
                  basis={0}
                  minWidth={0}
                  gap={[4, 12]}
                >
                  <Flex alignItems={AlignItems.CENTER} gap={8} basis={100} grow={1} minWidth={0}>
                    <Text family={FontFamily.MONO} weight={TextWeight.MEDIUM} lineClamp={1}>
                      {name}
                    </Text>
                    {out?.primaryKey && (
                      <Icon
                        component={KeyIcon}
                        size={12}
                        tooltip="Primary key"
                        variant={IconVariant.TERTIARY}
                      />
                    )}
                    {blocked && (
                      <Text size={TextSize.BODY_SM} variant={TextVariant.ERROR}>
                        {nullabilityBlocked ? "Nullability change blocked" : "Blocked"}
                      </Text>
                    )}
                    {full && out && !out.nullable && left?.nullable === out.nullable && (
                      <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY}>
                        Not null
                      </Text>
                    )}
                  </Flex>
                  <Flex gap={8} alignItems={AlignItems.CENTER} wrap={FlexWrap.WRAP}>
                    {showPair && (
                      <>
                        <Text
                          family={FontFamily.MONO}
                          size={TextSize.BODY_SM}
                          variant={TextVariant.TERTIARY}
                        >
                          {current}
                        </Text>
                        <Icon component={ArrowRightIcon} variant={IconVariant.TERTIARY} size={12} />
                      </>
                    )}
                    <Text
                      family={FontFamily.MONO}
                      size={TextSize.BODY_SM}
                      variant={TextVariant.SECONDARY}
                    >
                      {showPair || out
                        ? next
                        : removed && previous
                          ? `${format(previous)} → Removed`
                          : "Not added"}
                    </Text>
                  </Flex>
                </Flex>
                {change &&
                  decision(
                    name,
                    previous ? impact(previous, !!data.pipeline?.disableConformance) : undefined,
                  )}
              </Flex>
              {hint && (
                <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
                  {hint}
                </Text>
              )}
              {editor?.(name)}
            </Flex>
          </Flex>
        );
      })}
    </Flex>
  );
};
export default PipelineSchemaComparison;
