import { type FC, useMemo } from "react";

import type { JsonValue } from "@bufbuild/protobuf";

import { InputVariant } from "@galaxy-io/dls/inputs/Input";
import Box from "@galaxy-io/dls/layout/Box";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import Widget, { WidgetVariant } from "@galaxy-io/dls/widget/Widget";

import { type ConfigField, FieldType } from "@/gen/ingestion/v1/common_pb";

import FieldBoolean from "@/components/fields/FieldBoolean";
import FieldEnum from "@/components/fields/FieldEnum";
import FieldInt from "@/components/fields/FieldInt";
import FieldList from "@/components/fields/FieldList";
import FieldObject from "@/components/fields/FieldObject";
import FieldReadOnly from "@/components/fields/FieldReadOnly";
import FieldSecret from "@/components/fields/FieldSecret";
import FieldString from "@/components/fields/FieldString";
import type { FieldComponent } from "@/components/fields/types";
import {
  formatFieldName,
  getFieldDefaults,
  isFieldVisible,
  isJsonObject,
} from "@/components/fields/utils";

const FIELD_TYPE_TO_FIELD_COMPONENT_MAP: Record<FieldType, FieldComponent> = {
  [FieldType.UNSPECIFIED]: FieldString,
  [FieldType.STRING]: FieldString,
  [FieldType.DURATION]: FieldString,
  [FieldType.INT]: FieldInt,
  [FieldType.BOOL]: FieldBoolean,
  [FieldType.SECRET]: FieldSecret,
  [FieldType.ENUM]: FieldEnum,
  [FieldType.OBJECT]: FieldObject,
  [FieldType.LIST]: FieldList,
};

interface FieldProps {
  field: ConfigField;
  value: JsonValue;
  onChange: (value: JsonValue) => void;
  variant?: InputVariant;
  isDisabled?: boolean;
  path?: string;
  getError?: (path: string) => string | undefined;
  storedSecretRefs?: Record<string, string>;
  component?: FieldComponent;
  isFlat?: boolean;
}

const Field: FC<FieldProps> = ({
  field,
  value,
  onChange,
  variant = InputVariant.PRIMARY,
  isDisabled = false,
  path = field.name,
  getError,
  storedSecretRefs,
  component,
  isFlat = false,
}) => {
  const label = useMemo(() => formatFieldName(field.name), [field.name]);

  if (field.type === FieldType.OBJECT && field.fields.length > 0) {
    const objectValue = isJsonObject(value) ? value : {};
    const displayValue = { ...getFieldDefaults(field.fields, objectValue), ...objectValue };
    const error = getError?.(path);
    const children = (
      <Flex
        alignItems={AlignItems.START}
        direction={FlexDirection.COLUMN}
        gap={isFlat ? 12 : 16}
        fillWidth
      >
        {field.fields
          .filter((child) => isFieldVisible(child, displayValue))
          .map((child) => (
            <Field
              key={child.name}
              field={child}
              value={displayValue[child.name] ?? null}
              onChange={(childValue) =>
                onChange({
                  ...objectValue,
                  [child.name]: childValue,
                })
              }
              variant={variant}
              isDisabled={isDisabled}
              path={`${path}.${child.name}`}
              getError={getError}
              storedSecretRefs={storedSecretRefs}
              isFlat={isFlat}
            />
          ))}
        {error && (
          <Text size={TextSize.BODY_SM} variant={TextVariant.ERROR}>
            {error}
          </Text>
        )}
      </Flex>
    );
    if (isFlat) {
      return children;
    }
    return (
      <Box fillWidth>
        <Widget isCollapsible variant={WidgetVariant.PRIMARY} header={label} defaultIsOpen>
          {children}
        </Widget>
      </Box>
    );
  }

  const Component = field.readOnly
    ? FieldReadOnly
    : (component ?? FIELD_TYPE_TO_FIELD_COMPONENT_MAP[field.type]);
  if (!Component || (field.readOnly && (value === null || value === ""))) return null;

  return (
    <Component
      field={field}
      value={value}
      onChange={onChange}
      error={getError?.(path)}
      isDisabled={isDisabled}
      variant={variant}
      label={label}
      hasStoredSecret={Boolean(storedSecretRefs?.[path])}
    />
  );
};

export default Field;
