package skills

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
)

// schemaKeywords is the supported JSON Schema subset. Other keywords are
// refused, because ignoring one would accept arguments its author excluded.
var (
	rootKeywords     = []string{"type", "properties", "required", "additionalProperties", "description"}
	propertyKeywords = []string{"type", "enum", "description"}
	propertyTypes    = []string{"string", "integer", "number", "boolean", "array", "object"}
)

func checkSchema(schema map[string]any) error {
	if schema == nil {
		return nil
	}
	if err := checkKeywords(schema, rootKeywords); err != nil {
		return err
	}
	if schema["type"] != "object" {
		return fmt.Errorf(`type must be "object"`)
	}
	if extra, ok := schema["additionalProperties"]; ok {
		if _, isBool := extra.(bool); !isBool {
			return fmt.Errorf("additionalProperties must be true or false")
		}
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok && schema["properties"] != nil {
		return fmt.Errorf("properties must be a mapping")
	}
	for name, value := range properties {
		property, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("property %q must be a mapping", name)
		}
		if err := checkKeywords(property, propertyKeywords); err != nil {
			return fmt.Errorf("property %q: %w", name, err)
		}
		if t, _ := property["type"].(string); !slices.Contains(propertyTypes, t) {
			return fmt.Errorf("property %q has unsupported type %v", name, property["type"])
		}
		if enum, ok := property["enum"]; ok {
			if values, isList := enum.([]any); !isList || len(values) == 0 {
				return fmt.Errorf("property %q: enum must be a non-empty list", name)
			}
		}
	}
	if schema["required"] == nil {
		return nil
	}
	required, ok := schema["required"].([]any)
	if !ok {
		return fmt.Errorf("required must be a list")
	}
	for _, name := range required {
		if _, ok := name.(string); !ok {
			return fmt.Errorf("required must list property names")
		}
	}
	return nil
}

func checkKeywords(schema map[string]any, allowed []string) error {
	for key := range schema {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("unsupported keyword %q", key)
		}
	}
	return nil
}

// encodeArgs validates args against the schema and returns the JSON document
// passed to the entrypoint. The schema must have passed checkSchema.
func encodeArgs(schema, args map[string]any) ([]byte, error) {
	if args == nil {
		args = map[string]any{}
	}
	if schema == nil && len(args) > 0 {
		return nil, fmt.Errorf("skill declares no args_schema and accepts no arguments")
	}
	data, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	// Validate what the skill will actually receive, so Go callers and decoded
	// JSON follow the same type rules.
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil, err
	}

	properties, _ := schema["properties"].(map[string]any)
	required, _ := schema["required"].([]any)
	for _, name := range required {
		if _, ok := decoded[name.(string)]; !ok {
			return nil, fmt.Errorf("missing required argument %q", name)
		}
	}
	names := make([]string, 0, len(decoded))
	for name := range decoded {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		property, ok := properties[name].(map[string]any)
		if !ok {
			if extra, _ := schema["additionalProperties"].(bool); !extra {
				return nil, fmt.Errorf("unknown argument %q", name)
			}
			continue
		}
		if err := checkValue(property, decoded[name]); err != nil {
			return nil, fmt.Errorf("argument %q %w", name, err)
		}
	}
	return data, nil
}

func checkValue(property map[string]any, value any) error {
	ok := false
	switch property["type"] {
	case "string":
		_, ok = value.(string)
	case "boolean":
		_, ok = value.(bool)
	case "number":
		_, ok = value.(float64)
	case "integer":
		var n float64
		n, ok = value.(float64)
		ok = ok && n == math.Trunc(n)
	case "array":
		_, ok = value.([]any)
	case "object":
		_, ok = value.(map[string]any)
	}
	if !ok {
		return fmt.Errorf("must be of type %v", property["type"])
	}
	enum, _ := property["enum"].([]any)
	if enum == nil {
		return nil
	}
	for _, allowed := range enum {
		if reflect.DeepEqual(normalizeNumber(allowed), value) {
			return nil
		}
	}
	return fmt.Errorf("must be one of %v", enum)
}

// normalizeNumber converts YAML integers to the float64 that JSON decoding
// produces, so enum values compare equal.
func normalizeNumber(value any) any {
	switch n := value.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case uint64:
		return float64(n)
	default:
		return value
	}
}
