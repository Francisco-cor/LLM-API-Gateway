package translate

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/types"
)

func sanitizeForTest(t *testing.T, schema map[string]any) map[string]any {
	t.Helper()
	out, err := sanitizeGeminiSchema(schema)
	if err != nil {
		t.Fatalf("sanitizeGeminiSchema: %v", err)
	}
	obj, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("sanitized schema is %T, want map", out)
	}
	return obj
}

func schemaJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(data)
}

func TestSanitizeGeminiSchemaDropsOpenAIStrictKeywords(t *testing.T) {
	schema := map[string]any{
		"$schema":              "https://json-schema.org/draft/2020-12/schema",
		"type":                 "object",
		"additionalProperties": false,
		"$defs": map[string]any{
			"address": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"city": map[string]any{"type": "string"},
				},
				"required": []any{"city"},
			},
		},
		"properties": map[string]any{
			"name":    map[string]any{"type": "string", "description": "full name"},
			"address": map[string]any{"$ref": "#/$defs/address"},
			"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		},
		"required": []any{"name", "address"},
	}
	got := sanitizeForTest(t, schema)

	for _, forbidden := range []string{"$schema", "additionalProperties", "$defs"} {
		if strings.Contains(schemaJSON(t, got), forbidden) {
			t.Fatalf("sanitized schema still contains %q: %s", forbidden, schemaJSON(t, got))
		}
	}
	if got["type"] != "object" {
		t.Fatalf("type = %v, want object", got["type"])
	}
	properties := got["properties"].(map[string]any)
	address, ok := properties["address"].(map[string]any)
	if !ok {
		t.Fatalf("address property = %T, want resolved object", properties["address"])
	}
	if address["type"] != "object" {
		t.Fatalf("resolved address type = %v, want object", address["type"])
	}
	if _, ok := address["properties"].(map[string]any)["city"]; !ok {
		t.Fatalf("resolved address properties = %v, want city", address["properties"])
	}
	if got["required"] == nil {
		t.Fatal("required was dropped")
	}
}

func TestSanitizeGeminiSchemaRewrites(t *testing.T) {
	t.Run("oneOf becomes anyOf", func(t *testing.T) {
		got := sanitizeForTest(t, map[string]any{
			"type": "object",
			"properties": map[string]any{
				"value": map[string]any{"oneOf": []any{
					map[string]any{"type": "string"},
					map[string]any{"type": "integer"},
				}},
			},
		})
		value := got["properties"].(map[string]any)["value"].(map[string]any)
		if value["oneOf"] != nil {
			t.Fatalf("oneOf survived: %v", value)
		}
		if variants, ok := value["anyOf"].([]any); !ok || len(variants) != 2 {
			t.Fatalf("anyOf = %v, want two variants", value["anyOf"])
		}
	})

	t.Run("const becomes enum", func(t *testing.T) {
		got := sanitizeForTest(t, map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kind": map[string]any{"const": "fixed"},
			},
		})
		kind := got["properties"].(map[string]any)["kind"].(map[string]any)
		if kind["const"] != nil {
			t.Fatalf("const survived: %v", kind)
		}
		enum, ok := kind["enum"].([]any)
		if !ok || len(enum) != 1 || enum[0] != "fixed" {
			t.Fatalf("enum = %v, want [fixed]", kind["enum"])
		}
	})

	t.Run("array type with null becomes nullable", func(t *testing.T) {
		got := sanitizeForTest(t, map[string]any{
			"type": "object",
			"properties": map[string]any{
				"nickname": map[string]any{"type": []any{"string", "null"}},
			},
		})
		nickname := got["properties"].(map[string]any)["nickname"].(map[string]any)
		if nickname["type"] != "string" || nickname["nullable"] != true {
			t.Fatalf("nickname = %v, want type string nullable", nickname)
		}
	})

	t.Run("allOf merges object schemas", func(t *testing.T) {
		got := sanitizeForTest(t, map[string]any{
			"allOf": []any{
				map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}, "required": []any{"a"}},
				map[string]any{"type": "object", "properties": map[string]any{"b": map[string]any{"type": "integer"}}},
			},
		})
		properties := got["properties"].(map[string]any)
		if properties["a"] == nil || properties["b"] == nil {
			t.Fatalf("merged properties = %v, want a and b", properties)
		}
		required, _ := got["required"].([]any)
		if len(required) != 1 || required[0] != "a" {
			t.Fatalf("required = %v, want [a]", got["required"])
		}
	})

	t.Run("required pointing at a dropped property is removed", func(t *testing.T) {
		got := sanitizeForTest(t, map[string]any{
			"type":       "object",
			"properties": map[string]any{"a": map[string]any{"type": "string"}},
			"required":   []any{"a", "ghost"},
		})
		required, _ := got["required"].([]any)
		if len(required) != 1 || required[0] != "a" {
			t.Fatalf("required = %v, want [a]", got["required"])
		}
	})
}

func TestSanitizeGeminiSchemaRejections(t *testing.T) {
	cases := []struct {
		name   string
		schema map[string]any
		want   string
	}{
		{
			name:   "external ref",
			schema: map[string]any{"$ref": "https://example.com/schema.json"},
			want:   "external $ref",
		},
		{
			name: "recursive ref",
			schema: map[string]any{
				"$defs": map[string]any{
					"node": map[string]any{
						"type":       "object",
						"properties": map[string]any{"child": map[string]any{"$ref": "#/$defs/node"}},
					},
				},
				"$ref": "#/$defs/node",
			},
			want: "recursive $ref",
		},
		{
			name:   "non-object root",
			schema: map[string]any{"type": "string"},
			want:   "must describe an object",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sanitizeGeminiSchema(tc.schema)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestToGeminiStrictSanitizesToolSchemas(t *testing.T) {
	req := types.ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []types.ChatMessage{{Role: "user", Content: "weather?"}},
		Tools: []types.Tool{{Function: types.ToolFunc{
			Name:        "get_weather",
			Description: "Get the weather",
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"city": map[string]any{"type": "string"},
				},
				"required": []any{"city"},
			},
		}}},
	}
	native, err := ToGeminiStrict(req)
	if err != nil {
		t.Fatalf("ToGeminiStrict: %v", err)
	}
	if len(native.Tools) != 1 || len(native.Tools[0].FunctionDeclarations) != 1 {
		t.Fatalf("tools = %+v", native.Tools)
	}
	body := schemaJSON(t, native.Tools[0].FunctionDeclarations[0].Parameters)
	if strings.Contains(body, "additionalProperties") {
		t.Fatalf("sanitized parameters still contain additionalProperties: %s", body)
	}
	if !strings.Contains(body, `"city"`) {
		t.Fatalf("sanitized parameters lost city: %s", body)
	}
}

func TestToGeminiStrictRejectsInvalidToolName(t *testing.T) {
	req := types.ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []types.ChatMessage{{Role: "user", Content: "hi"}},
		Tools: []types.Tool{{Function: types.ToolFunc{
			Name:       "bad name!",
			Parameters: map[string]any{"type": "object"},
		}}},
	}
	if _, err := ToGeminiStrict(req); err == nil {
		t.Fatal("invalid Gemini function name was accepted")
	}
}

// strictToolSchema returns a caller-supplied schema that exercises every
// construct the Gemini sanitizer rewrites or drops.
func strictToolSchema() map[string]any {
	return map[string]any{
		"$schema":              "https://json-schema.org/draft/2020-12/schema",
		"title":                "LookupArguments",
		"type":                 "object",
		"additionalProperties": false,
		"$defs": map[string]any{
			"address": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"city": map[string]any{"type": "string"},
					"zip":  map[string]any{"type": "string", "pattern": "^[0-9]{5}$"},
				},
				"required": []any{"city"},
			},
		},
		"properties": map[string]any{
			"name": map[string]any{
				"type":     "string",
				"examples": []any{"Ada Lovelace", "Grace Hopper"},
			},
			"address": map[string]any{"$ref": "#/$defs/address"},
			"contact": map[string]any{
				"oneOf": []any{
					map[string]any{"type": "string"},
					map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties":           map[string]any{"email": map[string]any{"type": "string"}},
						"required":             []any{"email"},
					},
				},
			},
		},
		"required": []any{"name", "address", "contact"},
	}
}

func cloneSchemaForTest(t *testing.T, schema map[string]any) map[string]any {
	t.Helper()
	data, err := json.Marshal(schema)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	var clone map[string]any
	if err := json.Unmarshal(data, &clone); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}
	return clone
}

// schemaMapPointers collects the identity of every map reachable from a
// decoded schema so tests can assert the output shares no map with the input.
func schemaMapPointers(value any) map[uintptr]bool {
	pointers := make(map[uintptr]bool)
	var walk func(any)
	walk = func(value any) {
		switch node := value.(type) {
		case map[string]any:
			pointers[reflect.ValueOf(node).Pointer()] = true
			for _, child := range node {
				walk(child)
			}
		case []any:
			for _, child := range node {
				walk(child)
			}
		}
	}
	walk(value)
	return pointers
}

func geminiToolRequest(parameters map[string]any) types.ChatRequest {
	return types.ChatRequest{
		Model:    "gemini-2.5-pro",
		Messages: []types.ChatMessage{{Role: "user", Content: "look something up"}},
		Tools: []types.Tool{{Function: types.ToolFunc{
			Name:       "lookup",
			Parameters: parameters,
		}}},
	}
}

func TestGeminiSanitizeDoesNotMutateInput(t *testing.T) {
	params := strictToolSchema()
	original := cloneSchemaForTest(t, params)
	req := geminiToolRequest(params)

	native, err := ToGeminiStrict(req)
	if err != nil {
		t.Fatalf("ToGeminiStrict: %v", err)
	}
	if !reflect.DeepEqual(original, params) {
		t.Fatalf("caller schema was mutated:\nbefore: %s\nafter:  %s", schemaJSON(t, original), schemaJSON(t, params))
	}

	got, ok := native.Tools[0].FunctionDeclarations[0].Parameters.(map[string]any)
	if !ok {
		t.Fatalf("sanitized parameters = %T, want map", native.Tools[0].FunctionDeclarations[0].Parameters)
	}
	inputMaps := schemaMapPointers(params)
	for pointer := range schemaMapPointers(got) {
		if inputMaps[pointer] {
			t.Fatal("sanitized schema reuses a map owned by the caller's input")
		}
	}

	again, err := ToGeminiStrict(req)
	if err != nil {
		t.Fatalf("second ToGeminiStrict: %v", err)
	}
	if first, second := schemaJSON(t, native.Tools[0].FunctionDeclarations[0].Parameters), schemaJSON(t, again.Tools[0].FunctionDeclarations[0].Parameters); first != second {
		t.Fatalf("sanitizing the same request twice diverged:\nfirst:  %s\nsecond: %s", first, second)
	}
}

func TestGeminiSanitizeConcurrent(t *testing.T) {
	params := strictToolSchema()
	req := geminiToolRequest(params)
	want := schemaJSON(t, sanitizeForTest(t, cloneSchemaForTest(t, params)))

	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iteration := 0; iteration < 100; iteration++ {
				native, err := ToGeminiStrict(req)
				if err != nil {
					t.Errorf("ToGeminiStrict: %v", err)
					return
				}
				got, ok := native.Tools[0].FunctionDeclarations[0].Parameters.(map[string]any)
				if !ok {
					t.Errorf("sanitized parameters = %T, want map", native.Tools[0].FunctionDeclarations[0].Parameters)
					return
				}
				body, err := json.Marshal(got)
				if err != nil {
					t.Errorf("marshal sanitized parameters: %v", err)
					return
				}
				if string(body) != want {
					t.Errorf("concurrent sanitization diverged:\ngot:  %s\nwant: %s", body, want)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestGeminiSanitizeFunctionalEquivalence(t *testing.T) {
	got := sanitizeForTest(t, strictToolSchema())
	body := schemaJSON(t, got)
	for _, forbidden := range []string{"$schema", "additionalProperties", "$defs", "$ref", "oneOf", "examples"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("sanitized schema still contains %q: %s", forbidden, body)
		}
	}

	properties := got["properties"].(map[string]any)
	address, ok := properties["address"].(map[string]any)
	if !ok || address["type"] != "object" {
		t.Fatalf("$ref address was not inlined as an object: %v", properties["address"])
	}
	if _, ok := address["properties"].(map[string]any)["city"]; !ok {
		t.Fatalf("inlined address lost its properties: %v", address)
	}

	contact := properties["contact"].(map[string]any)
	if _, has := contact["oneOf"]; has {
		t.Errorf("oneOf survived: %v", contact)
	}
	if variants, ok := contact["anyOf"].([]any); !ok || len(variants) != 2 {
		t.Errorf("oneOf was not rewritten to a two-variant anyOf: %v", contact["anyOf"])
	}

	name := properties["name"].(map[string]any)
	if name["example"] != "Ada Lovelace" {
		t.Errorf("examples were not collapsed into example: %v", name)
	}

	var walk func(map[string]any)
	walk = func(schema map[string]any) {
		for key, value := range schema {
			if !geminiSchemaKeywords[key] {
				t.Errorf("sanitized schema contains unsupported keyword %q", key)
			}
			switch key {
			case "properties":
				for _, child := range value.(map[string]any) {
					walk(child.(map[string]any))
				}
			case "items":
				walk(value.(map[string]any))
			case "anyOf":
				for _, variant := range value.([]any) {
					walk(variant.(map[string]any))
				}
			}
		}
	}
	walk(got)
}
