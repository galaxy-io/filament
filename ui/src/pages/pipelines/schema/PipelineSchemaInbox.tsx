import { type FC, useState } from "react";

import { equals } from "@bufbuild/protobuf";
import { FlowArrowIcon } from "@phosphor-icons/react";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import { InputVariant } from "@galaxy-io/dls/inputs/Input";
import SearchInput from "@galaxy-io/dls/inputs/SearchInput";
import Box, { BoxVariant } from "@galaxy-io/dls/layout/Box";
import Divider from "@galaxy-io/dls/layout/Divider";
import EmptyLayout from "@galaxy-io/dls/layout/EmptyLayout";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import ScrollArea from "@galaxy-io/dls/layout/ScrollArea";
import Modal from "@galaxy-io/dls/modal/Modal";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import { isSearchMatch } from "@galaxy-io/dls/utils/search";

import { SchemaRevisionSchema } from "@/gen/ingestion/v1/runs_pb";

import BaseHeader, { BaseHeaderSize } from "@/components/BaseHeader";

import {
  getCanvasEdgeResource,
  mapPipelineVersionToCanvasState,
} from "@/pages/pipelines/canvas/graph/serialize";
import { usePipelineCanvasConnections } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasConnections";
import {
  usePipelineCanvasActions,
  usePipelineCanvasState,
} from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import type { PipelineCanvasGraph } from "@/pages/pipelines/canvas/providers/canvas/types";
import { usePipelineHasUnsavedChanges } from "@/pages/pipelines/hooks/usePipelineHasUnsavedChanges";
import { usePipelineSave } from "@/pages/pipelines/hooks/usePipelineSave";
import PipelineSchemaReviewActions from "@/pages/pipelines/schema/PipelineSchemaReviewActions";
import PipelineSchemaRoute from "@/pages/pipelines/schema/PipelineSchemaRoute";
import PipelineSchemaTableRead from "@/pages/pipelines/schema/PipelineSchemaTableRead";
import { isResolved, type ReviewRow } from "@/pages/pipelines/schema/useSchemaReviews";

import { LIST_SEARCH_DEBOUNCE_MS } from "@/constants";

const keyOf = (row: ReviewRow) => JSON.stringify([row.edge.id, row.resource]);
interface Props {
  rows: ReviewRow[];
  active?: ReviewRow;
  parent: PipelineCanvasGraph;
  latest: ReviewRow[];
  failed: boolean;
  draft: boolean;
  onApply: (graph: PipelineCanvasGraph) => void;
  onClose: () => void;
}

const PipelineSchemaInbox: FC<Props> = ({
  rows,
  active,
  parent,
  latest,
  failed,
  draft,
  onApply,
  onClose,
}) => {
  const graph = usePipelineCanvasState();
  const { applyEdgeChanges } = usePipelineCanvasActions();
  const connections = usePipelineCanvasConnections();
  const { currentVersion, handleSave, isSaving, isValidating, saveIssues } = usePipelineSave();
  const [initial] = useState({ parent, draft, version: graph.baseVersion?.id });
  const [search, setSearch] = useState("");
  const [selected, select] = useState(active ? keyOf(active) : "");
  const pending = new Map(latest.map((row) => [keyOf(row), row]));
  const hasChanges = usePipelineHasUnsavedChanges();
  const changed = initial.draft ? initial.parent.edges !== graph.edges : hasChanges;
  const stale =
    failed ||
    initial.version !== currentVersion?.id ||
    initial.parent.edges !== parent.edges ||
    rows.some((row) => {
      const now = pending.get(keyOf(row));
      return (
        !now?.revision || !row.revision || !equals(SchemaRevisionSchema, row.revision, now.revision)
      );
    });
  const edges = new Map(graph.edges.map((edge) => [edge.id, edge]));
  const items = rows.map((original) => {
    const edge = edges.get(original.edge.id) ?? original.edge;
    const added = original.discovered
      ? graph.edges.find(
          (item) =>
            item.source === edge.source &&
            item.target === edge.target &&
            getCanvasEdgeResource(item) === original.resource,
        )
      : undefined;
    const ignored = !!edge.data?.ignoredTables?.includes(original.resource);
    const done = original.discovered
      ? !!added || ignored
      : !!original.revision && isResolved(edge, original.revision);
    const route = [connections.get(edge.source)?.name, connections.get(edge.target)?.name]
      .filter(Boolean)
      .join(" → ");
    return { row: { ...original, edge, ignored }, added, done, route, key: keyOf(original) };
  });
  const reviewed = items.filter((item) => item.done).length;
  const visible = items.filter(({ row, route }) =>
    [row.resource, route, row.revision?.destination ?? ""].some((value) =>
      isSearchMatch(search, value),
    ),
  );
  const current = items.find((item) => item.key === selected);
  const apply = (next: PipelineCanvasGraph) => {
    onApply(next);
    onClose();
  };
  const save = () => {
    if (initial.draft) apply({ ...parent, edges: graph.edges });
    else handleSave((version) => apply(mapPipelineVersionToCanvasState(version)));
  };
  const issue = stale
    ? "Reviews changed or could not be refreshed. Close and reopen to continue."
    : initial.draft
      ? undefined
      : saveIssues[0]?.message;
  return (
    <Modal
      isFullscreen
      isOpen
      isFlush
      hasDividers
      header="Review schema changes"
      isDismissable={!isSaving}
      onOpenChange={(open) => {
        if (!open && !isSaving) onClose();
      }}
      footer={
        <Flex alignItems={AlignItems.CENTER} gap={12} fillWidth>
          <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
            {reviewed} of {items.length} reviewed
          </Text>
          <FlexItem grow={1} />
          <Button
            label="Cancel"
            variant={ButtonVariant.SECONDARY}
            onClick={onClose}
            isDisabled={isSaving}
          />
          <Button
            label={initial.draft ? "Apply to draft" : "Save"}
            isLoading={isSaving}
            isDisabled={
              !changed || stale || (!initial.draft && (isValidating || saveIssues.length > 0))
            }
            onClick={save}
          />
        </Flex>
      }
      aside={
        current ? (
          <Box width="min(600px, calc(50vw - 32px))" minWidth="100%" height="100%">
            <Flex direction={FlexDirection.COLUMN} height="100%">
              <Flex alignItems={AlignItems.CENTER} padding={[12, 12, 12, 16]} shrink={0}>
                <BaseHeader
                  title={current.row.resource}
                  family={FontFamily.MONO}
                  icon={FlowArrowIcon}
                  size={BaseHeaderSize.MEDIUM}
                  onClose={() => select("")}
                />
              </Flex>
              <Divider />
              {current.added ? (
                <>
                  <PipelineSchemaTableRead edge={current.added} disabled={isSaving || stale} />
                  <Flex alignItems={AlignItems.CENTER} gap={12} padding={16}>
                    <Text>Table approved</Text>
                    <Button
                      label="Undo"
                      variant={ButtonVariant.SECONDARY}
                      isDisabled={isSaving}
                      onClick={() => {
                        if (current.added)
                          applyEdgeChanges([{ type: "remove", id: current.added.id }]);
                      }}
                    />
                  </Flex>
                </>
              ) : (
                <PipelineSchemaReviewActions
                  key={current.key}
                  row={current.row}
                  inbox
                  initialColumns={
                    initial.parent.edges
                      .find((edge) => edge.id === current.row.edge.id)
                      ?.data?.columns?.find((c) => c.resource === current.row.resource)?.columns
                  }
                  disabled={isSaving || stale}
                />
              )}
            </Flex>
          </Box>
        ) : null
      }
    >
      <Box variant={BoxVariant.BASE} height="100%">
        <Flex direction={FlexDirection.COLUMN} height="100%">
          <Flex padding={8}>
            <SearchInput
              ariaLabel="Search pending tables"
              placeholder="Search tables..."
              variant={InputVariant.SECONDARY}
              debounceMs={LIST_SEARCH_DEBOUNCE_MS}
              onSearch={setSearch}
              fillWidth
            />
          </Flex>
          <Divider />
          <FlexItem grow={1} minHeight={0}>
            <ScrollArea>
              <Flex direction={FlexDirection.COLUMN} padding={[8, 16]} fillWidth>
                {visible.map(({ row, key, done, added }) => (
                  <PipelineSchemaRoute
                    key={key}
                    row={row}
                    source={connections.get(row.edge.source)}
                    sink={connections.get(row.edge.target)}
                    done={done}
                    added={!!added}
                    selected={selected === key}
                    onSelect={() => select(selected === key ? "" : key)}
                  />
                ))}
                {!visible.length && <EmptyLayout header="No matching tables" />}
              </Flex>
            </ScrollArea>
          </FlexItem>
          {issue && (
            <Flex padding={16}>
              <Text variant={TextVariant.ERROR}>{issue}</Text>
            </Flex>
          )}
        </Flex>
      </Box>
    </Modal>
  );
};
export default PipelineSchemaInbox;
