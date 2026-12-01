package contract

import (
	"os"
	"sort"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestOpenAPIPathsMatchGatewayRoutes is a cheap drift guard: the published
// contract must not advertise a route the binary does not serve, and the mux
// should not grow a public route that is absent from the spec. The expected set
// is deliberately explicit so a change requires a deliberate update here.
func TestOpenAPIPathsMatchGatewayRoutes(t *testing.T) {
	raw, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var spec struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse spec: %v", err)
	}

	expected := []string{
		"/admin/config",
		"/admin/providers",
		"/admin/reload",
		"/admin/tenants",
		"/admin/tenants/{slug}",
		"/admin/tenants/{slug}/keys",
		"/admin/tenants/{slug}/keys/{id}",
		"/admin/tenants/{slug}/keys/{id}/rotate",
		"/health",
		"/health/providers",
		"/livez",
		"/metrics",
		"/readyz",
		"/v1/chat/completions",
		"/v1/embeddings",
		"/v1/models",
	}
	var got []string
	for path, ops := range spec.Paths {
		if len(ops) == 0 {
			t.Errorf("path %q has no operations", path)
		}
		got = append(got, path)
	}
	sort.Strings(expected)
	sort.Strings(got)
	if len(got) != len(expected) {
		t.Fatalf("spec paths = %v, want %v", got, expected)
	}
	for i := range expected {
		if got[i] != expected[i] {
			t.Fatalf("spec paths = %v, want %v", got, expected)
		}
	}

	for _, path := range []string{"/v1/chat/completions", "/v1/embeddings"} {
		post, ok := spec.Paths[path]["post"]
		if !ok {
			t.Errorf("%s is not documented as POST", path)
			continue
		}
		_ = post
	}
}

// The mux's plain-text 405 and the data plane's 500 are real responses; they
// must stay in the contract, and the documented error types must match what
// mapDispatchError actually emits.
func TestOpenAPIDocumentsDataPlaneErrors(t *testing.T) {
	raw, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var spec map[string]any
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse spec: %v", err)
	}
	paths, _ := spec["paths"].(map[string]any)
	for _, route := range []string{"/v1/chat/completions", "/v1/embeddings"} {
		post, _ := paths[route].(map[string]any)["post"].(map[string]any)
		responses, _ := post["responses"].(map[string]any)
		for _, status := range []string{"405", "500"} {
			if _, ok := responses[status]; !ok {
				t.Errorf("%s does not document %s", route, status)
			}
		}
		notAllowed, _ := responses["405"].(map[string]any)["content"].(map[string]any)
		if _, ok := notAllowed["text/plain"]; !ok {
			t.Errorf("%s 405 must document the mux's plain-text body", route)
		}
	}

	components, _ := spec["components"].(map[string]any)
	responses, _ := components["responses"].(map[string]any)

	notFound, _ := responses["ModelNotFound"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)
	notFoundBody, _ := notFound["example"].(map[string]any)["error"].(map[string]any)
	if got := notFoundBody["type"]; got != "invalid_request_error" {
		t.Errorf("ModelNotFound example type = %v, want invalid_request_error", got)
	}
	if got := notFoundBody["code"]; got != "model_not_found" {
		t.Errorf("ModelNotFound example code = %v, want model_not_found", got)
	}

	providerErr, _ := responses["ProviderError"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)
	auth, _ := providerErr["examples"].(map[string]any)["auth"].(map[string]any)["value"].(map[string]any)["error"].(map[string]any)
	if got := auth["type"]; got != "provider_error" {
		t.Errorf("provider auth example type = %v, want provider_error", got)
	}
	if got := auth["code"]; got != "provider_auth_error" {
		t.Errorf("provider auth example code = %v, want provider_auth_error", got)
	}
}
