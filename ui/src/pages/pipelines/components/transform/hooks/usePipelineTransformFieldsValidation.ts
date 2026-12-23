import { useMemo } from "react";

import { create } from "@bufbuild/protobuf";
import { keepPreviousData } from "@tanstack/react-query";

import { useDebouncedValue } from "@galaxy-io/dls/hooks/useDebouncedValue";

import type { ResourceColumn } from "@/gen/ingestion/v1/connectors_pb";
import { ValidateTransformRequestSchema } from "@/gen/ingestion/v1/transformations_pb";

import {
  getTransformStepIssues,
  getTransformStepPath,
  groupTransformIssuesByStep,
  mapTransformExpressionTypes,
} from "@/pages/pipelines/components/transform/grammar/paths";
import { serializeTransformDefinition } from "@/pages/pipelines/components/transform/grammar/serialize";
import { usePipelineTransformFieldsAlchemyBuild } from "@/pages/pipelines/components/transform/hooks/usePipelineTransformFieldsAlchemyBuild";
import { usePipelineTransformFieldsIssues } from "@/pages/pipelines/components/transform/hooks/usePipelineTransformFieldsIssues";
import {
  usePipelineTransformFieldsEnvironment,
  usePipelineTransformFieldsState,
} from "@/pages/pipelines/components/transform/PipelineTransformFieldsProvider";
import {
  type PipelineTransformFieldsDraft,
  type PipelineTransformFieldsEditor,
  TransformStepKind,
} from "@/pages/pipelines/components/transform/types";
import {
  getTransformTypeSummary,
  placeTransformDraft,
} from "@/pages/pipelines/components/transform/utils";
import {
  getTransformDraftError,
  isTransformDraftComplete,
  isTransformDraftValidatable,
} from "@/pages/pipelines/components/transform/validation";

import { useValidateTransformQuery } from "@/api/queries/transforms";

import { VALIDATION_DEBOUNCE_MS } from "@/constants";

const NO_COLUMNS: ResourceColumn[] = [];
const NO_ERRORS = new Map<string, string[]>();
const NO_TYPES = new Map<string, string>();

export const usePipelineTransformFieldsValidation = (
  draft: PipelineTransformFieldsDraft,
  isEnabled: boolean,
) => {
  const { steps } = usePipelineTransformFieldsState();
  const {
    resource,
    columns: resourceColumns,
    columnSelection,
    sourceConnectionId,
    functionsByName,
    grammarVersion,
    isReadOnly,
  } = usePipelineTransformFieldsEnvironment();
  const savedIssues = usePipelineTransformFieldsIssues();
  const pending = usePipelineTransformFieldsAlchemyBuild(draft.step, isEnabled);
  const requiresValidation = sourceConnectionId !== "";

  const prefixDefinition = useMemo(() => {
    const placed = placeTransformDraft(steps, draft);
    return serializeTransformDefinition(
      resource,
      placed.steps.slice(0, placed.index),
      grammarVersion,
    );
  }, [draft, grammarVersion, resource, steps]);
  const isAlchemyDraft = draft.step.kind === TransformStepKind.ALCHEMY;
  const hasPrefix = requiresValidation && (prefixDefinition !== undefined || isAlchemyDraft);
  const prefix = useValidateTransformQuery({
    input: create(ValidateTransformRequestSchema, {
      sourceConnectionId,
      resource,
      transform: prefixDefinition,
      columns: columnSelection,
    }),
    options: { enabled: isEnabled && hasPrefix },
  });
  const columns = hasPrefix ? (prefix.data?.outputColumns ?? NO_COLUMNS) : resourceColumns;
  const arrowSchema = prefix.data?.outputArrowSchema.length
    ? prefix.data.outputArrowSchema
    : undefined;
  const prefixError =
    prefix.error !== null ? "Unable to load the columns available before this step." : null;
  const isPrefixPending = hasPrefix && prefix.data === undefined && prefixError === null;

  const isComplete = isTransformDraftComplete(draft, columns, functionsByName);
  const isValidatable = isTransformDraftValidatable(draft);
  const clientError = getTransformDraftError(draft, functionsByName);

  const debounced = useDebouncedValue(draft, VALIDATION_DEBOUNCE_MS);
  const isSettled = debounced === draft;
  const placed = useMemo(() => placeTransformDraft(steps, debounced), [debounced, steps]);
  const definition = useMemo(
    () => serializeTransformDefinition(resource, placed.steps, grammarVersion),
    [resource, placed, grammarVersion],
  );
  const validation = useValidateTransformQuery({
    input: create(ValidateTransformRequestSchema, {
      sourceConnectionId,
      resource,
      transform: definition,
      columns: columnSelection,
    }),
    options: {
      enabled:
        isEnabled &&
        requiresValidation &&
        isValidatable &&
        isSettled &&
        !isPrefixPending &&
        prefixError === null,
      placeholderData: keepPreviousData,
    },
  });
  const stepPath = getTransformStepPath(resource, placed.index);
  const isFresh = isSettled && validation.data !== undefined && !validation.isPlaceholderData;
  const showsIssues = isFresh && isComplete && clientError === null;
  const validationError =
    isSettled && validation.error !== null ? "Unable to validate this transformation." : null;

  const { errors, downstream } = useMemo(() => {
    if (!showsIssues || !validation.data) return { errors: NO_ERRORS, downstream: [] };
    const downstream = [...groupTransformIssuesByStep(validation.data.issues)].flatMap(
      ([index, messages]) => {
        const step = placed.steps[index];
        if (!step || index <= placed.index) return [];
        const saved = savedIssues.get(step.id) ?? [];
        return messages
          .filter((message) => !saved.includes(message))
          .map((message) => `Step ${index + 1}: ${message}`);
      },
    );
    return { errors: getTransformStepIssues(validation.data.issues, stepPath), downstream };
  }, [placed, savedIssues, showsIssues, stepPath, validation.data]);
  const types = useMemo(
    () =>
      validation.data
        ? mapTransformExpressionTypes(validation.data.expressionTypes, stepPath)
        : NO_TYPES,
    [stepPath, validation.data],
  );

  const isDisabled = isReadOnly || isPrefixPending || prefixError !== null;
  const editor = useMemo<PipelineTransformFieldsEditor>(
    () => ({ columns, arrowSchema, types, errors, isDisabled }),
    [columns, arrowSchema, types, errors, isDisabled],
  );
  const { typeSummary, warning } = getTransformTypeSummary(draft, editor, functionsByName);

  const ownMessages = [...errors.values()].flat();
  const issues = [
    prefixError,
    clientError,
    ...(pending === null ? [validationError, ...ownMessages] : []),
  ].filter((message) => message !== null);
  const warnings = [warning, ...downstream].filter((message) => message !== null);
  const isSaveDisabled =
    isReadOnly ||
    !isComplete ||
    issues.length > 0 ||
    isPrefixPending ||
    pending !== null ||
    (requiresValidation && !isFresh);

  const yaml = isValidatable ? (validation.data?.yaml ?? "") : "";

  return {
    editor,
    issues,
    warnings,
    pending,
    typeSummary,
    yaml,
    isComplete,
    isLoading: isPrefixPending,
    isSaveDisabled,
  };
};
