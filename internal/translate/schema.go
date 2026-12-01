package translate

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Gemini function declarations accept a small OpenAPI-3.0 Schema subset. OpenAI
// clients routinely send JSON Schema keywords Gemini does not know
// ($schema, additionalProperties:false in strict mode, $defs/$ref, oneOf,
// patternProperties, ...), which makes the upstream reject a request that the
// same client sends successfully to OpenAI. sanitizeGeminiSchema projects the
// schema onto what Gemini documents before the request leaves the gateway.

const geminiSchemaMaxDepth = 32

// geminiSchemaKeywords is the supported set. Everything else is dropped, with
// the semantic rewrites in sanitizeSchemaNode applied first.
var geminiSchemaKeywords = map[string]bool{
	"type":             true,
	"format":           true,
	"title":            true,
	"description":      true,
	"nullable":         true,
	"default":          true,
	"enum":             true,
	"items":            true,
	"properties":       true,
	"required":         true,
	"minItems":         true,
	"maxItems":         true,
	"minProperties":    true,
	"maxProperties":    true,
	"minLength":        true,
	"maxLength":        true,
	"pattern":          true,
	"example":          true,
	"anyOf":            true,
	"propertyOrdering": true,
	"minimum":          true,
	"maximum":          true,
}

type schemaSanitizer struct {
	root map[string]any
	refs map[string]bool
}

// sanitizeGeminiSchema returns a schema Gemini accepts, or an actionable error
// for constructs that cannot be projected safely (external or recursive refs,
// non-object parameters).
func sanitizeGeminiSchema(parameters any) (any, error) {
	if parameters == nil {
		return nil, nil
	}
	root, ok := asSchemaObject(parameters)
	if !ok {
		return nil, fmt.Errorf("parameters must be a JSON object, got %T", parameters)
	}
	if len(root) == 0 {
		return nil, nil
	}
	// The sanitizer rewrites nodes in place and the caller's ChatRequest is
	// shared by retries, fallbacks and hedge branches, so deep-copy it first:
	// a JSON round-trip beats a hand-maintained recursive cloner here.
	root, err := cloneSchemaJSON(root)
	if err != nil {
		return nil, fmt.Errorf("parameters must be JSON-serializable: %w", err)
	}
	s := &schemaSanitizer{root: root, refs: make(map[string]bool)}
	out, err := s.node(root, 0, true)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *schemaSanitizer) node(value any, depth int, topLevel bool) (any, error) {
	if depth > geminiSchemaMaxDepth {
		return nil, fmt.Errorf("schema nesting exceeds %d levels", geminiSchemaMaxDepth)
	}
	obj, ok := asSchemaObject(value)
	if !ok {
		return nil, fmt.Errorf("schema node must be an object, got %T", value)
	}

	if ref, ok := obj["$ref"].(string); ok && ref != "" {
		if s.refs[ref] {
			return nil, fmt.Errorf("recursive $ref %q is not supported by gemini", ref)
		}
		s.refs[ref] = true
		defer delete(s.refs, ref)
		resolved, err := s.resolveRef(ref, depth)
		if err != nil {
			return nil, err
		}
		target, ok := resolved.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("$ref %q does not resolve to a schema object", ref)
		}
		// Sibling keywords next to $ref are legal in JSON Schema 2020-12 and
		// must win over the referenced schema.
		merged := cloneSchemaMap(target)
		for key, value := range obj {
			if key != "$ref" {
				merged[key] = value
			}
		}
		return s.node(merged, depth+1, topLevel)
	}

	if all, ok := obj["allOf"].([]any); ok {
		merged, err := s.mergeAllOf(obj, all, depth)
		if err != nil {
			return nil, err
		}
		obj = merged
	}

	if one, ok := obj["oneOf"].([]any); ok && obj["anyOf"] == nil {
		obj["anyOf"] = one
		delete(obj, "oneOf")
	}

	if constant, ok := obj["const"]; ok {
		if enum, ok := obj["enum"].([]any); ok {
			filtered := make([]any, 0, len(enum))
			for _, item := range enum {
				if schemaValuesEqual(item, constant) {
					filtered = append(filtered, item)
				}
			}
			obj["enum"] = filtered
		} else {
			obj["enum"] = []any{constant}
		}
		delete(obj, "const")
	}

	if examples, ok := obj["examples"].([]any); ok {
		if _, has := obj["example"]; !has && len(examples) > 0 {
			obj["example"] = examples[0]
		}
		delete(obj, "examples")
	}

	if err := normalizeSchemaType(obj); err != nil {
		return nil, err
	}

	if inside, ok := obj["properties"].(map[string]any); ok {
		properties := make(map[string]any, len(inside))
		for name, child := range inside {
			sanitized, err := s.node(child, depth+1, false)
			if err != nil {
				return nil, fmt.Errorf("property %q: %w", name, err)
			}
			properties[name] = sanitized
		}
		obj["properties"] = properties
	}

	if items, ok := obj["items"]; ok {
		sanitized, err := s.node(items, depth+1, false)
		if err != nil {
			return nil, fmt.Errorf("items: %w", err)
		}
		obj["items"] = sanitized
	}

	if variants, ok := obj["anyOf"].([]any); ok {
		sanitized := make([]any, 0, len(variants))
		for i, variant := range variants {
			child, err := s.node(variant, depth+1, false)
			if err != nil {
				return nil, fmt.Errorf("anyOf[%d]: %w", i, err)
			}
			sanitized = append(sanitized, child)
		}
		obj["anyOf"] = sanitized
	}

	filterRequired(obj)

	if topLevel {
		if _, hasType := obj["type"]; !hasType && obj["anyOf"] == nil {
			obj["type"] = "object"
		}
		if kind, ok := obj["type"].(string); ok && kind != "" && kind != "object" {
			return nil, fmt.Errorf("top-level parameters must describe an object, got type %q", kind)
		}
	}

	for key := range obj {
		if !geminiSchemaKeywords[key] {
			delete(obj, key)
		}
	}
	return obj, nil
}

func (s *schemaSanitizer) resolveRef(ref string, depth int) (any, error) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, fmt.Errorf("external $ref %q is not supported by gemini; inline the schema", ref)
	}
	pointer := strings.TrimPrefix(ref, "#/")
	segments := strings.Split(pointer, "/")
	var current any = s.root
	for _, raw := range segments {
		segment := strings.ReplaceAll(strings.ReplaceAll(raw, "~1", "/"), "~0", "~")
		switch node := current.(type) {
		case map[string]any:
			next, ok := node[segment]
			if !ok {
				return nil, fmt.Errorf("$ref %q does not exist", ref)
			}
			current = next
		case []any:
			index, err := strconv.Atoi(segment)
			if err != nil || index < 0 || index >= len(node) {
				return nil, fmt.Errorf("$ref %q has an invalid array index", ref)
			}
			current = node[index]
		default:
			return nil, fmt.Errorf("$ref %q traverses a non-container node", ref)
		}
	}
	if depth >= geminiSchemaMaxDepth-1 {
		return nil, fmt.Errorf("$ref %q nests too deeply", ref)
	}
	return current, nil
}

func (s *schemaSanitizer) mergeAllOf(base map[string]any, parts []any, depth int) (map[string]any, error) {
	merged := make(map[string]any, len(base))
	for key, value := range base {
		if key != "allOf" {
			merged[key] = value
		}
	}
	for i, part := range parts {
		sanitized, err := s.node(part, depth+1, false)
		if err != nil {
			return nil, fmt.Errorf("allOf[%d]: %w", i, err)
		}
		obj, ok := sanitized.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("allOf[%d] must be an object schema", i)
		}
		for key, value := range obj {
			switch key {
			case "properties":
				existing, _ := merged["properties"].(map[string]any)
				if existing == nil {
					existing = make(map[string]any)
				}
				if incoming, ok := value.(map[string]any); ok {
					for name, schema := range incoming {
						if previous, has := existing[name]; has && !schemaValuesEqual(previous, schema) {
							return nil, fmt.Errorf("allOf has conflicting property %q", name)
						}
						existing[name] = schema
					}
				}
				merged["properties"] = existing
			case "required":
				merged["required"] = appendUniqueStrings(merged["required"], value)
			default:
				if previous, has := merged[key]; has && key == "type" && !schemaValuesEqual(previous, value) {
					return nil, fmt.Errorf("allOf has conflicting type %v and %v", previous, value)
				}
				merged[key] = value
			}
		}
	}
	return merged, nil
}

// normalizeSchemaType lowers array types (JSON Schema 2020-12) to the Gemini
// form: one scalar type plus nullable, or anyOf when there are several.
func normalizeSchemaType(obj map[string]any) error {
	raw, ok := obj["type"]
	if !ok {
		return nil
	}
	array, ok := raw.([]any)
	if !ok {
		return nil
	}
	var types []string
	nullable := obj["nullable"] == true
	for _, item := range array {
		name, ok := item.(string)
		if !ok {
			return fmt.Errorf("type entries must be strings, got %T", item)
		}
		if name == "null" {
			nullable = true
			continue
		}
		types = append(types, name)
	}
	if nullable {
		obj["nullable"] = true
	}
	switch len(types) {
	case 0:
		delete(obj, "type")
	case 1:
		obj["type"] = types[0]
	default:
		variants := make([]any, 0, len(types))
		for _, name := range types {
			variants = append(variants, map[string]any{"type": name})
		}
		if existing, ok := obj["anyOf"].([]any); ok {
			variants = append(variants, existing...)
		}
		obj["anyOf"] = variants
		delete(obj, "type")
	}
	return nil
}

// filterRequired drops required names that no longer exist in properties, which
// Gemini rejects as an invalid declaration.
func filterRequired(obj map[string]any) {
	raw, ok := obj["required"].([]any)
	if !ok {
		return
	}
	properties, _ := obj["properties"].(map[string]any)
	kept := make([]any, 0, len(raw))
	for _, item := range raw {
		name, ok := item.(string)
		if !ok {
			continue
		}
		if properties != nil {
			if _, exists := properties[name]; !exists {
				continue
			}
		}
		kept = append(kept, name)
	}
	if len(kept) == 0 {
		delete(obj, "required")
		return
	}
	obj["required"] = kept
}

func appendUniqueStrings(existing any, incoming any) []any {
	out := make([]any, 0)
	seen := make(map[string]bool)
	add := func(value any) {
		items, ok := value.([]any)
		if !ok {
			if single, ok := value.(string); ok {
				items = []any{single}
			}
		}
		for _, item := range items {
			name, ok := item.(string)
			if !ok || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	add(existing)
	add(incoming)
	return out
}

// cloneSchemaJSON deep-copies a decoded schema through JSON so nested maps and
// slices are independent of the caller's request.
func cloneSchemaJSON(source map[string]any) (map[string]any, error) {
	data, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}
	var clone map[string]any
	if err := json.Unmarshal(data, &clone); err != nil {
		return nil, err
	}
	return clone, nil
}

func cloneSchemaMap(source map[string]any) map[string]any {
	out := make(map[string]any, len(source))
	for key, value := range source {
		out[key] = value
	}
	return out
}

// asSchemaObject accepts map[string]any (the decoded form) and any other map or
// struct shape by round-tripping through JSON. Programmatic callers often build
// nested schemas with map[string]string.
func asSchemaObject(value any) (map[string]any, bool) {
	if obj, ok := value.(map[string]any); ok {
		return obj, true
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, false
	}
	return obj, true
}

// schemaValuesEqual compares two decoded JSON values, which keeps allOf/const
// merging deterministic without a reflect dependency.
func schemaValuesEqual(a, b any) bool {
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return string(left) == string(right)
}
