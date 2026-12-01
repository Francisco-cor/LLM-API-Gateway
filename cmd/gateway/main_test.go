package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/cache"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/config"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/proxy"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestBuildPricingCatalogFallbackPerToken guards the P0 pricing bug: the
// gateway's cost_per_token_usd setting is USD per token, so 1M tokens at
// 0.00001 must cost 10 USD, not 0.00001 USD.
func TestBuildPricingCatalogFallbackPerToken(t *testing.T) {
	cfg := &config.Config{}
	cfg.RateLimit.Budget = &config.BudgetConfig{CostPerTokenUSD: 0.00001}

	catalog, err := buildPricingCatalog(cfg)
	if err != nil {
		t.Fatalf("buildPricingCatalog: %v", err)
	}
	est, err := catalog.Chat("openai", "unknown-model", 1_000_000, 0)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if est.USD != 10 {
		t.Fatalf("1M tokens at 0.00001/token = %v USD, want 10", est.USD)
	}
	if est.Known {
		t.Fatal("unknown model should be reported as fallback-priced")
	}
	if got := catalog.FallbackPerTokenUSD(); got != 0.00001 {
		t.Fatalf("fallback per token = %v, want 0.00001", got)
	}
}

func TestBuildPricingCatalogNoBudgetUsesDocumentedDefault(t *testing.T) {
	catalog, err := buildPricingCatalog(&config.Config{})
	if err != nil {
		t.Fatalf("buildPricingCatalog: %v", err)
	}
	est, err := catalog.Chat("any", "unlisted", 1_000_000, 0)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	// The historical default fallback is 0.00001 USD per token.
	if est.USD != 10 {
		t.Fatalf("default fallback 1M tokens = %v USD, want 10", est.USD)
	}
}

// TestBuildPricingCatalogWiresCacheRates makes sure the reload/build path does
// not silently drop the cache read/write columns.
func TestBuildPricingCatalogWiresCacheRates(t *testing.T) {
	cfg := &config.Config{}
	cfg.RateLimit.Budget = &config.BudgetConfig{
		Pricing: config.PricingConfig{
			Currency: "USD",
			Catalog: []config.PricingRule{{
				Provider:                      "openai",
				Model:                         "gpt-4o",
				InputPerMillionTokensUSD:      5,
				OutputPerMillionTokensUSD:     15,
				CacheReadPerMillionTokensUSD:  2.5,
				CacheWritePerMillionTokensUSD: 3.75,
			}},
		},
	}
	catalog, err := buildPricingCatalog(cfg)
	if err != nil {
		t.Fatalf("buildPricingCatalog: %v", err)
	}
	est, err := catalog.ChatWithCacheTokens("openai", "gpt-4o", 1_000_000, 0, 1_000_000, 0)
	if err != nil {
		t.Fatalf("ChatWithCacheTokens: %v", err)
	}
	if est.USD != 2.5 {
		t.Fatalf("1M cache-read tokens priced at %v USD, want 2.5", est.USD)
	}
	if !est.Known {
		t.Fatal("gpt-4o should have a configured rule")
	}
}

func TestCacheConfigOfProjectsEveryRebuildField(t *testing.T) {
	cfg := &config.Config{}
	cfg.Cache = config.CacheConfig{
		Enabled:                true,
		TTL:                    5 * time.Minute,
		MaxSize:                100,
		MaxBytes:               1 << 20,
		MaxTTL:                 time.Hour,
		SemanticEnabled:        true,
		SemanticThreshold:      0.9,
		SemanticEmbeddingModel: "text-embedding-3-small",
		SemanticTopK:           3,
		SemanticMaxEntries:     10,
	}
	got := cacheConfigOf(cfg, true)
	want := cache.Config{
		Enabled:                true,
		TTL:                    5 * time.Minute,
		MaxSize:                100,
		MaxBytes:               1 << 20,
		SemanticEnabled:        true,
		SemanticThreshold:      0.9,
		SemanticEmbeddingModel: "text-embedding-3-small",
		SemanticTopK:           3,
		SemanticMaxEntries:     10,
		Redis:                  true,
	}
	if got != want {
		t.Fatalf("cacheConfigOf = %+v, want %+v", got, want)
	}

	// max_ttl is enforced by the proxy handlers, so changing it alone must not
	// invalidate a warm cache.
	cfg.Cache.MaxTTL = 2 * time.Hour
	if !cache.ConfigEquals(got, cacheConfigOf(cfg, true)) {
		t.Fatal("changing cache.max_ttl alone triggered a cache rebuild")
	}
}

func TestBuildCacheForConfigHonorsEnabled(t *testing.T) {
	disabled := buildCacheForConfig(cache.Config{MaxSize: 10}, nil, proxy.NewRegistry(nil), discardLogger())
	if disabled != nil {
		t.Fatalf("disabled cache = %T, want nil", disabled)
	}
	enabled := buildCacheForConfig(cache.Config{Enabled: true, MaxSize: 10, MaxBytes: 4096}, nil, proxy.NewRegistry(nil), discardLogger())
	if enabled == nil {
		t.Fatal("enabled cache is nil")
	}
}

func TestDynamicCORSReload(t *testing.T) {
	cors := newDynamicCORS([]string{"https://a.example"})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := cors.Wrap(next)

	request := func(origin, method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/models", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	if got := request("https://a.example", http.MethodGet).Header().Get("Access-Control-Allow-Origin"); got != "https://a.example" {
		t.Fatalf("initial allowed origin header = %q", got)
	}

	// Reload the policy: the previous origin must stop being allowed and the
	// new one must work without rebuilding the handler.
	cors.Set([]string{"https://b.example"})
	if got := request("https://a.example", http.MethodGet).Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("origin removed from policy still echoed: %q", got)
	}
	if got := request("https://b.example", http.MethodGet).Header().Get("Access-Control-Allow-Origin"); got != "https://b.example" {
		t.Fatalf("new origin not allowed: %q", got)
	}
	if got := request("https://a.example", http.MethodOptions).Code; got != http.StatusForbidden {
		t.Fatalf("preflight from disallowed origin = %d, want 403", got)
	}
	if got := request("https://b.example", http.MethodOptions).Code; got != http.StatusNoContent {
		t.Fatalf("preflight from allowed origin = %d, want 204", got)
	}

	// Disabling CORS (empty policy) must pass requests through untouched.
	cors.Set(nil)
	if got := request("https://b.example", http.MethodGet).Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("CORS disabled but header still set: %q", got)
	}
}

// The deployed CORS middleware is the only live one. A browser preflight must
// pass for the headers the data plane actually reads, and a disallowed origin
// must be rejected before the router runs.
func TestDynamicCORSAdvertisesDataPlaneHeaders(t *testing.T) {
	cors := newDynamicCORS([]string{"https://app.example"})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("preflight reached the router")
		w.WriteHeader(http.StatusInternalServerError)
	})
	h := cors.Wrap(next)

	req := httptest.NewRequest(http.MethodOptions, "/v1/chat/completions", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "authorization,idempotency-key,x-cache-skip,x-cache-ttl,if-match")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Fatalf("allow-origin = %q", got)
	}
	if got := w.Header().Get("Access-Control-Allow-Headers"); got != corsAllowedHeaders {
		t.Fatalf("allow-headers = %q, want the single deployed list %q", got, corsAllowedHeaders)
	}
	for _, header := range []string{"Idempotency-Key", "X-Cache-Skip", "X-Cache-TTL", "If-Match"} {
		if !strings.Contains(corsAllowedHeaders, header) {
			t.Fatalf("corsAllowedHeaders missing %s", header)
		}
	}
	if got := w.Header().Values("Vary"); len(got) != 1 || got[0] != "Origin" {
		t.Fatalf("Vary = %v, want [Origin]", got)
	}

	denied := httptest.NewRequest(http.MethodOptions, "/v1/chat/completions", nil)
	denied.Header.Set("Origin", "https://evil.example")
	dw := httptest.NewRecorder()
	h.ServeHTTP(dw, denied)
	if dw.Code != http.StatusForbidden {
		t.Fatalf("disallowed preflight status = %d, want 403", dw.Code)
	}
	if got := dw.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disallowed origin echoed in allow-origin: %q", got)
	}
}

func TestTenantsOfDeduplicatesAndSkipsEmpty(t *testing.T) {
	cfg := &config.Config{Auth: config.AuthConfig{Keys: []config.APIKeyConfig{
		{Key: "a", Tenant: "alpha"},
		{Key: "b", Tenant: "alpha"},
		{Key: "c", Tenant: "beta"},
		{Key: "d"},
	}}}
	got := tenantsOf(cfg)
	if len(got) != 2 {
		t.Fatalf("tenantsOf = %v, want 2 entries", got)
	}
	seen := map[string]bool{}
	for _, tenant := range got {
		if seen[tenant] {
			t.Fatalf("duplicate tenant %q in %v", tenant, got)
		}
		seen[tenant] = true
	}
	if !seen["alpha"] || !seen["beta"] {
		t.Fatalf("tenantsOf = %v, want alpha and beta", got)
	}
}

// TestPricingCatalogPerMillionRuleNotScaledTwice guards the rule path: rates
// are already per million and must not be multiplied by the fallback unit.
func TestPricingCatalogPerMillionRuleNotScaledTwice(t *testing.T) {
	cfg := &config.Config{}
	cfg.RateLimit.Budget = &config.BudgetConfig{Pricing: config.PricingConfig{
		Catalog: []config.PricingRule{{Provider: "p", Model: "m", InputPerMillionTokensUSD: 3}},
	}}
	catalog, err := buildPricingCatalog(cfg)
	if err != nil {
		t.Fatalf("buildPricingCatalog: %v", err)
	}
	est, err := catalog.Chat("p", "m", 1_000_000, 0)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if est.USD != 3 {
		t.Fatalf("1M input tokens at 3 USD/M = %v, want 3", est.USD)
	}
}

func loadConfigYAML(t *testing.T, content string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}

const testAdminKey = "0123456789abcdef0123456789abcdef"

func TestBuildProvidersDeterministicOrderAndKeylessPreset(t *testing.T) {
	cfg := loadConfigYAML(t, `
providers:
  zeta:
    type: openai-compatible
    base_url: https://zeta.example/v1
    api_key: zeta-secret
    models: [zeta-model]
  alpha:
    preset: ollama
    models: [qwen2.5]
admin:
  api_key: `+testAdminKey+`
`)
	providers, err := buildProviders(cfg, discardLogger())
	if err != nil {
		t.Fatalf("buildProviders: %v", err)
	}
	if len(providers) != 2 {
		t.Fatalf("got %d providers, want 2", len(providers))
	}
	if providers[0].Name() != "alpha" || providers[1].Name() != "zeta" {
		t.Fatalf("provider order = [%s %s], want [alpha zeta]", providers[0].Name(), providers[1].Name())
	}
	for _, p := range providers {
		if _, ok := p.(*provider.OpenAICompatible); !ok {
			t.Fatalf("provider %s is %T, want *provider.OpenAICompatible", p.Name(), p)
		}
	}
	if got := cfg.Providers["alpha"].APIKey; got != "" {
		t.Fatalf("keyless ollama preset unexpectedly has api_key %q", got)
	}
	if got := cfg.Providers["alpha"].ResolvedType(); got != "openai-compatible" {
		t.Fatalf("ollama resolved type = %q", got)
	}
	if got := cfg.Providers["zeta"].ResolvedType(); got != "openai-compatible" {
		t.Fatalf("zeta resolved type = %q", got)
	}
}

func TestBuildProvidersSkipsProviderWithoutKey(t *testing.T) {
	cfg := loadConfigYAML(t, `
providers:
  live:
    type: openai-compatible
    base_url: https://live.example/v1
    api_key: live-secret
    models: [live-model]
  keyless-bearer:
    type: openai-compatible
    base_url: http://127.0.0.1:11434/v1
    models: [local-model]
admin:
  api_key: `+testAdminKey+`
`)
	providers, err := buildProviders(cfg, discardLogger())
	if err != nil {
		t.Fatalf("buildProviders: %v", err)
	}
	if len(providers) != 1 || providers[0].Name() != "live" {
		names := make([]string, len(providers))
		for i, p := range providers {
			names[i] = p.Name()
		}
		t.Fatalf("built providers = %v, want [live]", names)
	}
}

func TestBuildProvidersCustomEndpointWiring(t *testing.T) {
	type captured struct {
		path, auth, org, apiVersion string
	}
	var got captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = captured{
			path:       r.URL.Path,
			auth:       r.Header.Get("Authorization"),
			org:        r.Header.Get("X-Org"),
			apiVersion: r.URL.Query().Get("api-version"),
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer srv.Close()

	cfg := loadConfigYAML(t, fmt.Sprintf(`
providers:
  my-gateway:
    type: openai-compatible
    base_url: %s
    api_key: custom-secret
    models: [custom-model]
    headers:
      X-Org: platform
    query:
      api-version: "2024-10-21"
    paths:
      chat: /custom/chat
      health: /custom/health
admin:
  api_key: %s
`, srv.URL, testAdminKey))

	providers, err := buildProviders(cfg, discardLogger())
	if err != nil {
		t.Fatalf("buildProviders: %v", err)
	}
	if len(providers) != 1 || providers[0].Name() != "my-gateway" {
		t.Fatalf("built providers = %v, want [my-gateway]", providerNames(providers))
	}
	if err := providers[0].HealthCheck(context.Background()); err != nil {
		t.Fatalf("health check: %v", err)
	}
	want := captured{path: "/custom/health", auth: "Bearer custom-secret", org: "platform", apiVersion: "2024-10-21"}
	if got != want {
		t.Fatalf("custom wiring = %+v, want %+v", got, want)
	}
}

func TestBuildProvidersOpenAIKindKeepsDefaultPaths(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer srv.Close()

	cfg := loadConfigYAML(t, fmt.Sprintf(`
providers:
  openai:
    api_key: openai-secret
    base_url: %s
    models: [gpt-4o]
admin:
  api_key: %s
`, srv.URL, testAdminKey))

	providers, err := buildProviders(cfg, discardLogger())
	if err != nil {
		t.Fatalf("buildProviders: %v", err)
	}
	if len(providers) != 1 || providers[0].Name() != "openai" {
		t.Fatalf("built providers = %v, want [openai]", providerNames(providers))
	}
	if err := providers[0].HealthCheck(context.Background()); err != nil {
		t.Fatalf("health check: %v", err)
	}
	if gotPath != "/models" {
		t.Fatalf("openai default health path = %q, want /models", gotPath)
	}
}

func TestBuildProvidersErrors(t *testing.T) {
	t.Run("empty config", func(t *testing.T) {
		_, err := buildProviders(&config.Config{}, discardLogger())
		if err == nil {
			t.Fatal("empty config built providers")
		}
		for _, want := range []string{"no providers enabled", "none", "accepted type values", "openai-compatible"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not contain %q", err, want)
			}
		}
	})

	t.Run("all disabled lists configured names and types", func(t *testing.T) {
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{
			"local": {
				Type:    "openai-compatible",
				BaseURL: "http://127.0.0.1:11434/v1",
				Auth:    config.ProviderAuthConfig{Type: "bearer"},
			},
		}}
		_, err := buildProviders(cfg, discardLogger())
		if err == nil {
			t.Fatal("disabled provider was built")
		}
		for _, want := range []string{"local", "openai-compatible", "api_key is empty", "accepted type values"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not contain %q", err, want)
			}
		}
	})

	t.Run("unknown type", func(t *testing.T) {
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{
			"weird": {Type: "weird", APIKey: "key", BaseURL: "https://weird.example/v1"},
		}}
		_, err := buildProviders(cfg, discardLogger())
		if err == nil {
			t.Fatal("unknown provider type was built")
		}
		for _, want := range []string{`"weird"`, "accepted type values", "openai-compatible"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not contain %q", err, want)
			}
		}
	})
}

func TestBuildCapabilityTablesUsesResolvedTypeAndPreset(t *testing.T) {
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"my-groq": {Type: "openai-compatible", Preset: "groq"},
		"claude":  {Type: "anthropic", Preset: "anthropic"},
	}}
	tables := buildCapabilityTables(cfg)
	groq, ok := tables["my-groq"]
	if !ok {
		t.Fatal("my-groq table missing")
	}
	if groq.Kind != "openai-compatible" || groq.Preset != "groq" {
		t.Fatalf("groq table kind/preset = %q/%q", groq.Kind, groq.Preset)
	}
	if set := groq.For("llama-3.3-70b-versatile"); !set.Tools || !set.JSONObject || !set.JSONSchema {
		t.Fatalf("groq preset capabilities not applied: %+v", set)
	}
	if claude := tables["claude"]; claude.Kind != "anthropic" || claude.Preset != "anthropic" {
		t.Fatalf("claude table kind/preset = %q/%q", claude.Kind, claude.Preset)
	}
}

func providerNames(providers []provider.Provider) []string {
	names := make([]string, len(providers))
	for i, p := range providers {
		names[i] = p.Name()
	}
	return names
}
