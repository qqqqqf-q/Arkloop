package agentcore

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
)

// 移植 packages/ai/src/utils/validation.ts 的 validateToolArguments 及其内部依赖。
// 源码的 JsonSchemaObject 视图在 Go 中直接读取 *jsonschema.Schema 的对应字段；
// typebox 的 Compile/Check/Errors 由 jsonschema-go 的 Resolve/Validate 承担。

// port: validation.ts getSchemaTypes
func getSchemaTypes(schema *jsonschema.Schema) []string {
	if schema.Type != "" {
		return []string{schema.Type}
	}
	if schema.Types != nil {
		return slices.Clone(schema.Types)
	}
	return []string{}
}

// port: validation.ts matchesJsonType
func matchesJsonType(value any, schemaType string) bool {
	switch schemaType {
	case "number":
		_, ok := jsNumber(value)
		return ok
	case "integer":
		number, ok := jsNumber(value)
		return ok && jsIsInteger(number)
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "null":
		return value == nil
	case "array":
		_, ok := value.([]any)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	default:
		return false
	}
}

// port: validation.ts getSubSchemaValidator
func getSubSchemaValidator(schema *jsonschema.Schema) *jsonschema.Resolved {
	validator, err := getValidator(schema)
	if err != nil {
		return nil
	}
	return validator
}

// port: validation.ts coercePrimitiveByType
func coercePrimitiveByType(value any, schemaType string) any {
	switch schemaType {
	case "number":
		if value == nil {
			return float64(0)
		}
		if text, ok := value.(string); ok && jsTrim(text) != "" {
			parsed := jsStringToNumber(text)
			if !math.IsInf(parsed, 0) && !math.IsNaN(parsed) {
				return parsed
			}
		}
		if flag, ok := value.(bool); ok {
			if flag {
				return float64(1)
			}
			return float64(0)
		}
		return value
	case "integer":
		if value == nil {
			return float64(0)
		}
		if text, ok := value.(string); ok && jsTrim(text) != "" {
			parsed := jsStringToNumber(text)
			if jsIsInteger(parsed) {
				return parsed
			}
		}
		if flag, ok := value.(bool); ok {
			if flag {
				return float64(1)
			}
			return float64(0)
		}
		return value
	case "boolean":
		if value == nil {
			return false
		}
		if text, ok := value.(string); ok {
			if text == "true" {
				return true
			}
			if text == "false" {
				return false
			}
		}
		if number, ok := jsNumber(value); ok {
			if number == 1 {
				return true
			}
			if number == 0 {
				return false
			}
		}
		return value
	case "string":
		if value == nil {
			return ""
		}
		if number, ok := jsNumber(value); ok {
			return jsNumberToString(number)
		}
		if flag, ok := value.(bool); ok {
			if flag {
				return "true"
			}
			return "false"
		}
		return value
	case "null":
		if text, ok := value.(string); ok && text == "" {
			return nil
		}
		if number, ok := jsNumber(value); ok && number == 0 {
			return nil
		}
		if flag, ok := value.(bool); ok && !flag {
			return nil
		}
		return value
	default:
		return value
	}
}

// port: validation.ts applySchemaObjectCoercion
func applySchemaObjectCoercion(value map[string]any, schema *jsonschema.Schema) {
	properties := schema.Properties
	definedKeys := map[string]struct{}{}
	for key := range properties {
		definedKeys[key] = struct{}{}
	}

	if properties != nil {
		for key, propertySchema := range properties {
			if _, ok := value[key]; !ok {
				continue
			}
			value[key] = coerceWithJsonSchema(value[key], propertySchema)
		}
	}

	if schema.AdditionalProperties != nil {
		for key, propertyValue := range value {
			if _, ok := definedKeys[key]; ok {
				continue
			}
			value[key] = coerceWithJsonSchema(propertyValue, schema.AdditionalProperties)
		}
	}
}

// port: validation.ts applySchemaArrayCoercion
func applySchemaArrayCoercion(value []any, schema *jsonschema.Schema) {
	if schema.ItemsArray != nil {
		for index := 0; index < len(value); index++ {
			if index >= len(schema.ItemsArray) || schema.ItemsArray[index] == nil {
				continue
			}
			itemSchema := schema.ItemsArray[index]
			value[index] = coerceWithJsonSchema(value[index], itemSchema)
		}
		return
	}

	if schema.Items != nil {
		for index := 0; index < len(value); index++ {
			value[index] = coerceWithJsonSchema(value[index], schema.Items)
		}
	}
}

// port: validation.ts coerceWithUnionSchema
func coerceWithUnionSchema(value any, schemas []*jsonschema.Schema) any {
	for _, schema := range schemas {
		validator := getSubSchemaValidator(schema)
		if validator != nil && validator.Validate(value) == nil {
			return value
		}
	}

	for _, schema := range schemas {
		candidate := structuredClone(value)
		coerced := coerceWithJsonSchema(candidate, schema)
		validator := getSubSchemaValidator(schema)
		if validator != nil && validator.Validate(coerced) == nil {
			return coerced
		}
	}
	return value
}

// port: validation.ts coerceWithJsonSchema
func coerceWithJsonSchema(value any, schema *jsonschema.Schema) any {
	if schema == nil {
		return value
	}
	nextValue := value

	if schema.AllOf != nil {
		for _, nested := range schema.AllOf {
			nextValue = coerceWithJsonSchema(nextValue, nested)
		}
	}

	if schema.AnyOf != nil {
		nextValue = coerceWithUnionSchema(nextValue, schema.AnyOf)
	}

	if schema.OneOf != nil {
		nextValue = coerceWithUnionSchema(nextValue, schema.OneOf)
	}

	schemaTypes := getSchemaTypes(schema)
	matchesUnionMember := len(schemaTypes) > 1 && slices.ContainsFunc(schemaTypes, func(schemaType string) bool {
		return matchesJsonType(nextValue, schemaType)
	})
	if len(schemaTypes) > 0 && !matchesUnionMember {
		for _, schemaType := range schemaTypes {
			candidate := coercePrimitiveByType(nextValue, schemaType)
			if !sameJSONValue(candidate, nextValue) {
				nextValue = candidate
				break
			}
		}
	}

	if slices.Contains(schemaTypes, "object") {
		if object, ok := nextValue.(map[string]any); ok && object != nil {
			applySchemaObjectCoercion(object, schema)
		}
	}

	if slices.Contains(schemaTypes, "array") {
		if array, ok := nextValue.([]any); ok {
			applySchemaArrayCoercion(array, schema)
		}
	}

	return nextValue
}

// port: validation.ts normalizeOptionalNulls
func normalizeOptionalNulls(value any, schema *jsonschema.Schema) {
	if schema == nil {
		return
	}
	if array, ok := value.([]any); ok {
		if schema.ItemsArray != nil {
			for index := 0; index < len(array); index++ {
				if index < len(schema.ItemsArray) && schema.ItemsArray[index] != nil {
					normalizeOptionalNulls(array[index], schema.ItemsArray[index])
				}
			}
		} else if schema.Items != nil {
			for _, item := range array {
				normalizeOptionalNulls(item, schema.Items)
			}
		}
		return
	}
	object, ok := value.(map[string]any)
	if !ok || object == nil || schema.Properties == nil {
		return
	}

	required := map[string]struct{}{}
	for _, key := range schema.Required {
		required[key] = struct{}{}
	}
	for key, propertySchema := range schema.Properties {
		propertyValue, present := object[key]
		if !present {
			continue
		}
		_, isRequired := required[key]
		// 源码是一条 && 短路链，getSubSchemaValidator 只在前面条件成立时才求值。
		deleteKey := false
		if propertyValue == nil && !isRequired && (propertySchema == nil || propertySchema.Ref == "") {
			validator := getSubSchemaValidator(propertySchema)
			deleteKey = validator != nil && validator.Validate(nil) != nil
		}
		if deleteKey {
			delete(object, key)
		} else {
			normalizeOptionalNulls(object[key], propertySchema)
		}
	}
}

// port: validation.ts getValidator
// 源码以 WeakMap 按 schema 对象缓存编译结果；Go 没有不阻止回收的等价结构，这里每次解析（见 PORTING.md）。
func getValidator(schema *jsonschema.Schema) (*jsonschema.Resolved, error) {
	if schema == nil {
		return nil, errors.New("tool parameters schema is nil")
	}
	return schema.Resolve(nil)
}

// port: validation.ts validateToolArguments
// Validates tool call arguments against the tool's JSON schema.
// Returns the validated (and potentially coerced) arguments, or an error with a formatted message if validation fails.
func ValidateToolArguments(tool *Tool, toolCall *ToolCall) (any, error) {
	args := structuredClone(any(toolCall.Arguments))
	normalizeOptionalNulls(args, tool.Parameters)
	// 源码此处的 Value.Convert 只作用于带 typebox `~kind` 的 schema，对 *jsonschema.Schema 恒为 no-op。

	validator, err := getValidator(tool.Parameters)
	if err != nil {
		return nil, err
	}
	// 源码以 TypeBox.Kind symbol 区分 typebox schema；Go 的 schema 都是纯 JSON Schema，恒走此分支。
	coerced := coerceWithJsonSchema(args, tool.Parameters)
	if !sameJSONValue(coerced, args) {
		argsObject, argsIsObject := args.(map[string]any)
		coercedObject, coercedIsObject := coerced.(map[string]any)
		if argsIsObject && argsObject != nil && coercedIsObject && coercedObject != nil {
			clear(argsObject)
			for key, value := range coercedObject {
				argsObject[key] = value
			}
		} else {
			if validator.Validate(coerced) == nil {
				return coerced, nil
			}
			return args, nil
		}
	}

	validationErr := validator.Validate(args)
	if validationErr == nil {
		return args, nil
	}

	errorsText := "  - " + validationErr.Error()

	errorMessage := fmt.Sprintf("Validation failed for tool \"%s\":\n%s\n\nReceived arguments:\n%s",
		toolCall.Name, errorsText, jsonStringifyIndent(toolCall.Arguments))

	return nil, errors.New(errorMessage)
}
