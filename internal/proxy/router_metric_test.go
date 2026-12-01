package proxy

import (
	"fmt"
	"testing"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
)

// A glob-routed model lets the client choose any matching name. The cost
// metric must collapse those names to the configured pattern instead of
// creating one Prometheus series per request, while exact models stay exact.
func TestRegistryMetricModelBoundsGlobRoutes(t *testing.T) {
	registry := NewRegistry([]provider.Provider{
		&staticStreamProvider{name: "openai", models: []string{"gpt-4*", "gpt-4o-mini"}},
	})

	seen := make(map[string]struct{})
	for i := 0; i < 100; i++ {
		label := registry.MetricModel("openai", fmt.Sprintf("gpt-4-random-%d", i))
		if label != "gpt-4*" {
			t.Fatalf("glob model %d label = %q, want gpt-4*", i, label)
		}
		seen[label] = struct{}{}
	}
	if len(seen) != 1 {
		t.Fatalf("100 glob-routed models produced %d labels, want 1", len(seen))
	}

	if got := registry.MetricModel("openai", "gpt-4o-mini"); got != "gpt-4o-mini" {
		t.Errorf("exact model label = %q, want gpt-4o-mini", got)
	}
	if got := registry.MetricModel("openai", "unknown-x"); got != "other" {
		t.Errorf("unmatched model label = %q, want other", got)
	}
	if got := registry.MetricModel("other-provider", "gpt-4o-mini"); got != "other" {
		t.Errorf("model of another provider = %q, want other", got)
	}
}

func TestRegistryMetricModelTracksReload(t *testing.T) {
	registry := NewRegistry([]provider.Provider{
		&staticStreamProvider{name: "openai", models: []string{"gpt-4*"}},
	})
	if got := registry.MetricModel("openai", "gpt-4-random"); got != "gpt-4*" {
		t.Fatalf("label before reload = %q, want gpt-4*", got)
	}

	registry.Reload([]provider.Provider{
		&staticStreamProvider{name: "openai", models: []string{"o*"}},
	}, nil, nil)
	if got := registry.MetricModel("openai", "o-mini"); got != "o*" {
		t.Errorf("label after reload = %q, want o*", got)
	}
	if got := registry.MetricModel("openai", "gpt-4-random"); got != "other" {
		t.Errorf("stale pattern after reload = %q, want other", got)
	}
}
