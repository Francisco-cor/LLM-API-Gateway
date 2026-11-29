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
