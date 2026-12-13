import type { FC } from "react";

import CodeEditor, { CodeEditorLanguage } from "@galaxy-io/dls/editor/CodeEditor";
import Field from "@galaxy-io/dls/inputs/Field";
import MultiSelectInput from "@galaxy-io/dls/inputs/MultiSelectInput";
import PasswordInput from "@galaxy-io/dls/inputs/PasswordInput";
import SelectInput, { type SelectOption } from "@galaxy-io/dls/inputs/SelectInput";
import TextInput from "@galaxy-io/dls/inputs/TextInput";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text from "@galaxy-io/dls/text/Text";

import { NotificationType, NotifierEvent } from "@/gen/ingestion/v1/notifiers_pb";

import PipelineRunStatusSwatch from "@/components/runs/PipelineRunStatusSwatch";

import {
  PIPELINE_NOTIFIER_ALL_EVENTS_LABEL,
  PIPELINE_NOTIFIER_EVENT_OPTIONS,
  PIPELINE_NOTIFIER_EVENT_TO_RUN_STATUS_MAP,
  PIPELINE_NOTIFIER_HEADERS_KEEP_PLACEHOLDER_TEXT,
  PIPELINE_NOTIFIER_HEADERS_PLACEHOLDER_TEXT,
  PIPELINE_NOTIFIER_HEADERS_SECRET_REF_KEY,
  PIPELINE_NOTIFIER_TYPE_OPTIONS,
} from "@/pages/pipelines/components/notifier/constants";
import PipelineNotifierTypeTile from "@/pages/pipelines/components/notifier/PipelineNotifierTypeTile";
import type { PipelineNotifierState } from "@/pages/pipelines/components/notifier/types";
import {
  formatPipelineNotifierEventsSelection,
  hasPipelineNotifierStoredUrl,
  isPipelineNotifierSlackUrlValid,
  isPipelineNotifierUrlValid,
  parsePipelineNotifierHeaders,
} from "@/pages/pipelines/components/notifier/utils";

import { mapOptionIdToEnum } from "@/utils/select";

const EVENT_OPTIONS: SelectOption[] = PIPELINE_NOTIFIER_EVENT_OPTIONS.map((option) => ({
  ...option,
  leading: (
    <PipelineRunStatusSwatch
      status={
        PIPELINE_NOTIFIER_EVENT_TO_RUN_STATUS_MAP[mapOptionIdToEnum(NotifierEvent, option.id)]
      }
      isStatic
    />
  ),
}));

const TYPE_OPTIONS: SelectOption[] = PIPELINE_NOTIFIER_TYPE_OPTIONS.map((option) => ({
  ...option,
  leading: (
    <PipelineNotifierTypeTile notificationType={mapOptionIdToEnum(NotificationType, option.id)} />
  ),
}));

interface PipelineNotifierFieldsProps {
  state: PipelineNotifierState;
  onChange: (partial: Partial<PipelineNotifierState>) => void;
  isDisabled?: boolean;
}

const PipelineNotifierFields: FC<PipelineNotifierFieldsProps> = ({
  state,
  onChange,
  isDisabled = false,
}) => {
  const isSlack = state.notificationType === NotificationType.SLACK;
  const urlError =
    state.url !== "" && !isPipelineNotifierUrlValid(state.url)
      ? "Use an absolute http or https URL"
      : undefined;
  const slackUrlError =
    state.url !== "" && !isPipelineNotifierSlackUrlValid(state.url)
      ? "Use a Slack incoming webhook URL"
      : undefined;
  const slackUrlPlaceholder = hasPipelineNotifierStoredUrl(state)
    ? "Leave blank to keep current value"
    : "https://hooks.slack.com/services/...";
  const headersError =
    parsePipelineNotifierHeaders(state.headers) === null
      ? "Use a JSON object with string values"
      : undefined;
  const headersPlaceholder =
    PIPELINE_NOTIFIER_HEADERS_SECRET_REF_KEY in state.secretRefs
      ? PIPELINE_NOTIFIER_HEADERS_KEEP_PLACEHOLDER_TEXT
      : PIPELINE_NOTIFIER_HEADERS_PLACEHOLDER_TEXT;
  const selectedEventIds = state.events.map(String);

  const handleNameChange = (name: string) => {
    onChange({ name });
  };

  const handleTypeChange = (id: string | null) => {
    if (id === null) return;
    onChange({ notificationType: mapOptionIdToEnum(NotificationType, id), url: "", headers: "" });
  };

  const handleEventsChange = (ids: string[]) => {
    onChange({ events: ids.map((id) => mapOptionIdToEnum(NotifierEvent, id)) });
  };

  const handleUrlChange = (url: string) => {
    onChange({ url });
  };

  const handleHeadersChange = (headers: string) => {
    onChange({ headers });
  };

  return (
    <Flex alignItems={AlignItems.START} direction={FlexDirection.COLUMN} gap={12} fillWidth>
      <TextInput
        label="Name"
        value={state.name}
        onChange={handleNameChange}
        placeholder="Notifier name..."
        isDisabled={isDisabled}
        fillWidth
      />
      <Flex alignItems={AlignItems.START} gap={12} fillWidth>
        <FlexItem grow={1} basis={0} minWidth={0}>
          <SelectInput
            label="Type"
            options={TYPE_OPTIONS}
            value={String(state.notificationType)}
            onChange={handleTypeChange}
            placeholder="Select a type..."
            isDisabled={isDisabled}
            fillWidth
          />
        </FlexItem>
        <FlexItem grow={1} basis={0} minWidth={0}>
          <MultiSelectInput
            label="Events"
            options={EVENT_OPTIONS}
            selectAllLabel={PIPELINE_NOTIFIER_ALL_EVENTS_LABEL}
            value={selectedEventIds}
            onChange={handleEventsChange}
            renderValue={(options) => (
              <Flex alignItems={AlignItems.CENTER} gap={8} minWidth={0}>
                {options.length === 1 && options[0].leading}
                <Text lineClamp={1}>{formatPipelineNotifierEventsSelection(options)}</Text>
              </Flex>
            )}
            placeholder="Select events..."
            isDisabled={isDisabled}
            fillWidth
          />
        </FlexItem>
      </Flex>
      {isSlack ? (
        <PasswordInput
          label="Webhook URL"
          value={state.url}
          onChange={handleUrlChange}
          error={slackUrlError}
          placeholder={slackUrlPlaceholder}
          isDisabled={isDisabled}
          fillWidth
        />
      ) : (
        <>
          <TextInput
            label="URL"
            value={state.url}
            onChange={handleUrlChange}
            error={urlError}
            placeholder="https://example.com/hooks/filament"
            isDisabled={isDisabled}
            fillWidth
          />
          <Field label="Headers" error={headersError} fillWidth>
            <CodeEditor
              value={state.headers}
              onChange={handleHeadersChange}
              language={CodeEditorLanguage.JSON}
              placeholder={headersPlaceholder}
              isReadOnly={isDisabled}
              hasLineNumbers={false}
            />
          </Field>
        </>
      )}
    </Flex>
  );
};

export default PipelineNotifierFields;
