import { type FC, useState } from "react";

import { create } from "@bufbuild/protobuf";
import { CheckIcon, DotsThreeIcon, MinusCircleIcon, PencilSimpleIcon } from "@phosphor-icons/react";
import { addEdge } from "@xyflow/react";

import Button, { ButtonSize, ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import CheckboxInput from "@galaxy-io/dls/inputs/CheckboxInput";
import SelectInput, {
  SelectInputSize,
  SelectInputVariant,
} from "@galaxy-io/dls/inputs/SelectInput";
import Divider from "@galaxy-io/dls/layout/Divider";
import Flex, { AlignItems, FlexDirection, FlexWrap } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import ScrollArea from "@galaxy-io/dls/layout/ScrollArea";
import Menu, { MenuItem, MenuSize } from "@galaxy-io/dls/menu/Menu";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";

import { ReadMode, WriteMode } from "@/gen/ingestion/v1/common_pb";
import { ResourceColumnSelectionSchema } from "@/gen/ingestion/v1/pipelines_pb";
import type { SchemaColumn } from "@/gen/ingestion/v1/runs_pb";

import {
  PIPELINE_CANVAS_EDGE_TYPE,
  PIPELINE_CANVAS_NODE_SINK_HANDLE_ID,
} from "@/pages/pipelines/canvas/constants";
import { canConnectEdge } from "@/pages/pipelines/canvas/graph/rules";
import {
  usePipelineCanvasActions,
  usePipelineCanvasReadOnly,
  usePipelineCanvasState,
} from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import type { PipelineCanvasEdgeData } from "@/pages/pipelines/canvas/types";
import PipelineColumnSize from "@/pages/pipelines/schema/PipelineColumnSize";
import PipelineSchemaComparison from "@/pages/pipelines/schema/PipelineSchemaComparison";
import PipelineSchemaDetails from "@/pages/pipelines/schema/PipelineSchemaDetails";
import PipelineSchemaNewTable from "@/pages/pipelines/schema/PipelineSchemaNewTable";
import { isProposalResolved, type ReviewRow } from "@/pages/pipelines/schema/useSchemaReviews";

import { useFilamentNavigate, usePipelineParams } from "@/module/hooks";
import { FilamentPath } from "@/module/paths";

interface PipelineSchemaReviewActionsProps {
  row: ReviewRow;
  inbox?: boolean;
  initialColumns?: string[];
  disabled?: boolean;
}

const PipelineSchemaReviewActions: FC<PipelineSchemaReviewActionsProps> = ({
  row,
  inbox,
  initialColumns: originalColumns,
  disabled,
}) => {
  const { edge, resource, revision, discovered, ignored, pending } = row;
  const { edges, nodes } = usePipelineCanvasState();
  const { connect, setEdgeConfig } = usePipelineCanvasActions();
  const readOnly = usePipelineCanvasReadOnly() || !!disabled;
  const { id } = usePipelineParams();
  const navigate = useFilamentNavigate();
  const data = edge.data;
  const modes = {
    readMode: data?.readMode ?? ReadMode.UNSPECIFIED,
    writeMode: data?.writeMode ?? WriteMode.UNSPECIFIED,
    cursors: data?.cursors ?? [],
  };
  const update = (patch: Partial<PipelineCanvasEdgeData>) => {
    if (!readOnly) setEdgeConfig(edge.id, { ...modes, ...patch });
  };
  const route = {
    source: edge.source,
    target: edge.target,
    sourceHandle: resource,
    targetHandle: PIPELINE_CANVAS_NODE_SINK_HANDLE_ID,
  };
  const addTable = () => {
    if (readOnly || !canConnectEdge(route, edges)) return;
    const [added] = addEdge({ ...route, type: PIPELINE_CANVAS_EDGE_TYPE }, []);
    connect([route]);
    setEdgeConfig(added.id, { ...modes, cursors: [] });
  };
  const ignoredTables = data?.ignoredTables ?? [];
  const proposals = revision?.proposals ?? [];
  const rejected = data?.rejectedChanges ?? {};
  const approvals = data?.approvedChanges ?? {};
  const [editing, setEditing] = useState<SchemaColumn>();
  const sizes = data?.columnTypes ?? {};
  const without = (map: Record<string, string>, name: string) =>
    Object.fromEntries(Object.entries(map).filter(([field]) => field !== name));
  const keep = data?.keepLimits ?? [];
  const retain = data?.retainColumns ?? [];
  const selected = data?.columns?.find((c) => c.resource === resource)?.columns;
  const [initialColumns] = useState(inbox ? originalColumns : selected);
  const selectColumns = (names: string[]) => {
    const others = data?.columns?.filter((c) => c.resource !== resource) ?? [];
    const full = revision?.source.map((c) => c.name) ?? [];
    if (full.length === names.length && full.every((name) => names.includes(name))) {
      if (!initialColumns) return others;
      if (
        initialColumns.length === names.length &&
        initialColumns.every((name) => names.includes(name))
      )
        return [
          ...others,
          create(ResourceColumnSelectionSchema, { resource, columns: initialColumns }),
        ];
    }
    return [...others, create(ResourceColumnSelectionSchema, { resource, columns: names })];
  };
  const restore = (names: string[]) => {
    if (!selected) return {};
    const missing = names.filter((name) => !selected.includes(name));
    if (!missing.length) return {};
    return { columns: selectColumns([...selected, ...missing]) };
  };
  const approve = (changes: typeof proposals) =>
    update({
      reviewSchema: true,
      ...restore(changes.filter((c) => c.kind === "add_field").map((c) => c.column)),
      rejectedChanges: Object.fromEntries(
        Object.entries(rejected).filter(([name]) => !changes.some((p) => p.column === name)),
      ),
      approvedChanges: {
        ...approvals,
        ...Object.fromEntries(changes.map((p) => [p.column, p.token])),
      },
      keepLimits: keep.filter((name) => !changes.some((p) => p.column === name)),
    });
  const exclude = (name: string) => {
    const current =
      data?.columns?.find((c) => c.resource === resource)?.columns ??
      revision?.source.map((c) => c.name) ??
      [];
    const columns = current.filter((c) => c !== name);
    if (columns.length)
      update({
        columns: selectColumns(columns),
        approvedChanges: without(approvals, name),
        rejectedChanges: without(rejected, name),
      });
  };
  const target = nodes.find((node) => node.id === edge.target);
  const checked =
    !!revision?.policy ||
    !!(target && "config" in target.data && target.data.config?.schema_evolution);
  const edit = () =>
    void navigate({
      to: FilamentPath.PIPELINE_CANVAS,
      params: { id },
      search: { resource: edge.id, showPanel: true },
    });
  const sizeChanged = (name: string) => {
    const planned = revision?.landed.find((f) => f.name === name);
    if (!planned || !sizes[name]) return false;
    return (
      sizes[name] !==
      (planned.type === "decimal"
        ? `decimal(${planned.precision},${planned.scale})`
        : `varchar(${planned.length})`)
    );
  };
  const recheck = Object.keys(sizes).some(sizeChanged);
  const remaining = revision ? proposals.filter((p) => !isProposalResolved(edge, revision, p)) : [];
  const blocked = remaining.some((p) => !p.allowed);
  const canApprove = !recheck && pending && remaining.length > 0 && !blocked;
  const decision = (name: string, impact?: string) => {
    if (!revision) return null;
    const proposal =
      proposals.find((item) => item.column === name && item.kind === "type") ??
      proposals.find((item) => item.column === name);
    const previous = revision.destinationBefore.find((item) => item.name === name);
    const column = revision.source.find((item) => item.name === name);
    const keeping = keep.includes(name);
    const retained = retain.includes(name);
    const excluded = data?.columns?.some(
      (item) => item.resource === resource && !item.columns.includes(name),
    );
    const options = [];
    const denied = proposal && rejected[name] === proposal.token;
    if (
      (pending || denied || row.state === "approved") &&
      proposal?.allowed &&
      !sizeChanged(name)
    ) {
      options.push({ id: "approve", label: proposal.kind === "type" ? "Widen" : "Add column" });
      options.push({ id: "reject", label: "Reject" });
    }
    if (
      pending &&
      proposal?.kind === "add_field" &&
      column &&
      !column.primaryKey &&
      !data?.transform &&
      (excluded || (selected?.length ?? revision.source.length) > 1)
    )
      options.push({ id: "exclude", label: "Exclude" });
    if (
      checked &&
      previous &&
      !previous.primaryKey &&
      ["string", "decimal"].includes(previous.type) &&
      (keeping ||
        (proposal?.kind === "type" && proposal.allowed && pending) ||
        (!pending && revision.policy === "safe_widen" && column))
    ) {
      options.push({ id: "keep", label: "Keep and conform" });
      if (!pending) options.push({ id: "default", label: "Sink policy" });
    }
    if ((proposal?.kind === "drop_field" || retained) && previous?.nullable && !previous.primaryKey)
      options.push({ id: "retain", label: "Retain column" });
    if (retained) options.push({ id: "unretain", label: "Undo retain" });
    if (
      previous &&
      column &&
      !column.primaryKey &&
      !previous.primaryKey &&
      previous.type === column.type &&
      revision.policy === "safe_widen" &&
      ((previous.type === "string" && Number(previous.length) > 0) ||
        (previous.type === "decimal" &&
          previous.precision > 0 &&
          previous.scale >= 0 &&
          previous.precision >= previous.scale))
    ) {
      if (sizes[name]) options.push({ id: "size", label: sizes[name] });
      options.push({ id: "custom", label: sizes[name] ? "Edit size…" : "Custom size…" });
      if (sizes[name] && pending) options.push({ id: "default", label: "Sink policy" });
    }
    if (!options.length) return null;
    const approved = proposal && approvals[name] === proposal.token;
    const value = denied
      ? "reject"
      : approved && options.some((o) => o.id === "approve")
        ? "approve"
        : sizes[name]
          ? "size"
          : keeping
            ? "keep"
            : retained
              ? "retain"
              : excluded
                ? "exclude"
                : pending
                  ? approved
                    ? "approve"
                    : null
                  : "default";
    const choose = (next: string | null) => {
      if (next === "reject" && proposal)
        update({
          reviewSchema: true,
          approvedChanges: without(approvals, name),
          ...(proposal.kind === "add_field" ? restore([name]) : {}),
          rejectedChanges: { ...rejected, [name]: proposal.token },
          keepLimits: keep.filter((item) => item !== name),
        });
      if (next === "custom") setEditing(previous);
      if (next === "exclude") exclude(name);
      if (next === "unretain")
        update({ retainColumns: retain.filter((column) => column !== name) });
      if (next === "retain" && !retained) update({ retainColumns: [...retain, name] });
      if (next === "approve" && proposal) approve([proposal]);
      if (next === "default" || next === "keep")
        update({
          columnTypes: without(sizes, name),
          rejectedChanges: without(rejected, name),
          keepLimits:
            next === "keep" ? [...new Set([...keep, name])] : keep.filter((item) => item !== name),
          approvedChanges: Object.fromEntries(
            Object.entries(approvals).filter(([field]) => field !== name),
          ),
        });
    };
    if (inbox) {
      const selectedOption = options.find((option) => option.id === value);
      const direct =
        selectedOption ??
        options.find((option) => ["approve", "retain", "exclude", "keep"].includes(option.id));
      const more = options.filter((option) => option !== direct && option.id !== "size");
      return (
        <Flex gap={4} shrink={0} alignItems={AlignItems.CENTER}>
          {direct && (
            <Button
              size={ButtonSize.SMALL}
              variant={ButtonVariant.SECONDARY}
              label={direct.label}
              ariaLabel={`${direct.label} ${name}`}
              icon={selectedOption ? CheckIcon : undefined}
              isActive={!!selectedOption}
              isDisabled={readOnly || !!selectedOption}
              onClick={() => choose(direct.id)}
            />
          )}
          {more.length > 0 && (
            <Menu
              size={MenuSize.SMALL}
              trigger={
                <Button
                  icon={DotsThreeIcon}
                  ariaLabel={`More options for ${name}`}
                  size={ButtonSize.SMALL}
                  variant={ButtonVariant.TERTIARY}
                  isDisabled={readOnly}
                />
              }
            >
              {more.map((o) => (
                <MenuItem
                  key={o.id}
                  label={o.label}
                  description={
                    o.id === "keep"
                      ? impact
                      : o.id === "reject"
                        ? "Pause this table until the change is resolved."
                        : undefined
                  }
                  onSelect={() => choose(o.id)}
                />
              ))}
            </Menu>
          )}
        </Flex>
      );
    }
    return (
      <SelectInput
        ariaLabel={`Decision for ${name}`}
        size={SelectInputSize.SMALL}
        variant={SelectInputVariant.SECONDARY}
        placeholder="Choose..."
        options={options}
        value={value}
        isDisabled={readOnly}
        fillWidth
        onChange={choose}
      />
    );
  };
  const editor =
    editing && !readOnly ? (
      <PipelineColumnSize
        key={editing.name}
        column={editing}
        current={sizes[editing.name]}
        onCancel={() => setEditing(undefined)}
        onApply={(size) => {
          update({
            columnTypes: { ...sizes, [editing.name]: size },
            approvedChanges: without(approvals, editing.name),
            rejectedChanges: without(rejected, editing.name),
            keepLimits: keep.filter((name) => name !== editing.name),
          });
          setEditing(undefined);
        }}
      />
    ) : null;
  const button = { size: ButtonSize.SMALL, variant: ButtonVariant.SECONDARY, isDisabled: readOnly };
  const discoveryActions = (
    <>
      {!ignored && (
        <Button
          {...button}
          variant={ButtonVariant.PRIMARY}
          icon={CheckIcon}
          label={pending ? "Approve table" : "Configure table"}
          onClick={addTable}
          isDisabled={readOnly || !canConnectEdge(route, edges)}
        />
      )}
      <Button
        {...button}
        icon={MinusCircleIcon}
        label={ignored ? "Restore" : "Ignore"}
        onClick={() =>
          update({
            ignoredTables: ignored
              ? ignoredTables.filter((name) => name !== resource)
              : [...ignoredTables, resource],
          })
        }
      />
    </>
  );
  const approval = canApprove && (
    <Button
      {...button}
      label={remaining.length === proposals.length ? "Approve all" : "Approve remaining"}
      icon={CheckIcon}
      variant={ButtonVariant.PRIMARY}
      onClick={() => approve(remaining)}
    />
  );
  const notices = (
    <>
      {proposals.some((p) => rejected[p.column] === p.token) && (
        <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
          Rejected changes keep this table paused until you approve them or change the mapping.
        </Text>
      )}
      {recheck && (
        <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
          Save your changes and check again to review the new column sizes.
        </Text>
      )}
      {pending && blocked && !recheck && (
        <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
          Resolve blocked columns in the table configuration or destination before retrying. Key
          changes require a manual migration.
        </Text>
      )}
    </>
  );
  if (inbox) {
    const footer = discovered ? discoveryActions : approval;
    return (
      <>
        <FlexItem grow={1} basis={0} minHeight={0}>
          <ScrollArea>
            {discovered ? (
              <PipelineSchemaNewTable row={row} />
            ) : (
              <PipelineSchemaComparison
                row={row}
                decision={decision}
                editor={(name) => (editing?.name === name ? editor : null)}
              />
            )}
          </ScrollArea>
        </FlexItem>
        {!discovered &&
          (recheck || proposals.some((p) => !p.allowed || rejected[p.column] === p.token)) && (
            <Flex direction={FlexDirection.COLUMN} padding={16} gap={8}>
              {notices}
            </Flex>
          )}
        {footer && (
          <>
            <Divider />
            <Flex padding={16} gap={8} alignItems={AlignItems.CENTER} shrink={0} fillWidth>
              <FlexItem grow={1} />
              {footer}
            </Flex>
          </>
        )}
      </>
    );
  }
  if (discovered)
    return (
      <Flex
        wrap={FlexWrap.WRAP}
        gap={8}
        padding={[12, 16]}
        alignItems={AlignItems.CENTER}
        fillWidth
      >
        {discoveryActions}
        <Text variant={TextVariant.TERTIARY} size={TextSize.BODY_SM}>
          Save the draft to apply changes on the next run.
        </Text>
      </Flex>
    );
  return (
    <>
      <Flex
        direction={FlexDirection.COLUMN}
        alignItems={AlignItems.START}
        gap={12}
        padding={[12, 16]}
        fillWidth
      >
        <Flex alignItems={AlignItems.CENTER} gap={12} wrap={FlexWrap.WRAP} fillWidth>
          {approval}
          <Button {...button} label="Edit table" icon={PencilSimpleIcon} onClick={edit} />
          {(checked || data?.reviewSchema) && (
            <CheckboxInput
              label="Review schema changes"
              isChecked={!!data?.reviewSchema}
              isDisabled={readOnly}
              onChange={(value) =>
                update({ reviewSchema: value, approvedChanges: {}, rejectedChanges: {} })
              }
            />
          )}
        </Flex>
        {editor}
        {notices}
      </Flex>
      {revision && (
        <>
          <Divider />
          <PipelineSchemaDetails
            revision={revision}
            renderDecision={checked ? decision : undefined}
          />
        </>
      )}
    </>
  );
};
export default PipelineSchemaReviewActions;
