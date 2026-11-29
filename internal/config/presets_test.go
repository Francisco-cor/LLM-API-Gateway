package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// loadConfigYAML writes a valid base config with the given providers block and
// loads it. Providers must be indented two spaces.
func loadConfigYAML(t *testing.T, providers string) (*Config, error) {
	t.Helper()
	content := `
server:
  port: 8080
  read_timeout: 5s
  write_timeout: 5s
providers:
` + providers + `
admin:
  port: 8081
  api_key: admin-test-key-0123456789abcdef0123
  allow_insecure: false
logging:
  level: info
  format: json
`
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return Load(path)
}

func TestProviderPresetsResolve(t *testing.T) {
	cases := []struct {
		preset           string
		wantType         string
		wantBaseURL      string
		wantAuthType     string
		wantAuthHeader   string
		wantAuthScheme   string
		wantAllowPrivate bool
	}{
		{"openai", "openai", "https://api.openai.com/v1", "bearer", "Authorization", "Bearer", false},
		{"anthropic", "anthropic", "https://api.anthropic.com", "header", "x-api-key", "", false},
		{"gemini", "gemini", "https://generativelanguage.googleapis.com/v1beta", "header", "x-goog-api-key", "", false},
		{"groq", "openai-compatible", "https://api.groq.com/openai/v1", "bearer", "Authorization", "Bearer", false},
		{"deepseek", "openai-compatible", "https://api.deepseek.com/v1", "bearer", "Authorization", "Bearer", false},
		{"openrouter", "openai-compatible", "https://openrouter.ai/api/v1", "bearer", "Authorization", "Bearer", false},
		{"together", "openai-compatible", "https://api.together.xyz/v1", "bearer", "Authorization", "Bearer", false},
		{"fireworks", "openai-compatible", "https://api.fireworks.ai/inference/v1", "bearer", "Authorization", "Bearer", false},
		{"mistral", "openai-compatible", "https://api.mistral.ai/v1", "bearer", "Authorization", "Bearer", false},
		{"xai", "openai-compatible", "https://api.x.ai/v1", "bearer", "Authorization", "Bearer", false},
		{"ollama", "openai-compatible", "http://127.0.0.1:11434/v1", "none", "", "", true},
		{"vllm", "openai-compatible", "http://127.0.0.1:8000/v1", "none", "", "", true},
		{"lmstudio", "openai-compatible", "http://127.0.0.1:1234/v1", "none", "", "", true},
		{"llamacpp", "openai-compatible", "http://127.0.0.1:8080/v1", "none", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.preset, func(t *testing.T) {
			cfg, err := loadConfigYAML(t, "  routed:\n    preset: "+tc.preset+"\n    api_key: test-key\n    models: [test-model]\n")
			if err != nil {
				t.Fatalf("load preset %q: %v", tc.preset, err)
			}
			p := cfg.Providers["routed"]
			if got := p.ResolvedType(); got != tc.wantType {
				t.Errorf("resolved type = %q, want %q", got, tc.wantType)
			}
			if p.BaseURL != tc.wantBaseURL {
				t.Errorf("base_url = %q, want %q", p.BaseURL, tc.wantBaseURL)
			}
			if p.Auth.Type != tc.wantAuthType || p.Auth.Header != tc.wantAuthHeader || p.Auth.Scheme != tc.wantAuthScheme {
				t.Errorf("auth = %+v, want type=%q header=%q scheme=%q", p.Auth, tc.wantAuthType, tc.wantAuthHeader, tc.wantAuthScheme)
			}
			if p.AllowPrivate != tc.wantAllowPrivate {
				t.Errorf("allow_private = %v, want %v", p.AllowPrivate, tc.wantAllowPrivate)
			}
			if p.Paths.Chat != "/chat/completions" || p.Paths.Embeddings != "/embeddings" ||
				p.Paths.Models != "/models" || p.Paths.Health != "/models" {
				t.Errorf("paths = %+v, want the OpenAI-compatible defaults", p.Paths)
			}
			if p.Discover == nil || *p.Discover {
				t.Errorf("discover = %v, want false when models are listed", p.Discover)
			}
			if len(p.Models) != 1 || p.Models[0] != "test-model" {
				t.Errorf("models = %v, want the operator list only", p.Models)
			}
			if len(p.Query) != 0 {
				t.Errorf("query = %v, want no preset query defaults", p.Query)
			}
			if p.Timeout != 30*time.Second {
				t.Errorf("timeout = %v, want 30s", p.Timeout)
			}
		})
	}
}

func TestProviderPresetDoesNotSetSecretsOrModels(t *testing.T) {
	cfg, err := loadConfigYAML(t, "  groq:\n    preset: groq\n")
	if err != nil {
		t.Fatalf("load keyless preset: %v", err)
	}
	p := cfg.Providers["groq"]
	if p.APIKey != "" {
		t.Errorf("api_key = %q, preset must not invent a credential", p.APIKey)
	}
	if len(p.Models) != 0 {
		t.Errorf("models = %v, preset must not ship a model list", p.Models)
	}
	if p.Discover == nil || !*p.Discover {
		t.Errorf("discover = %v, want true for empty models with a models path", p.Discover)
	}
	if p.Enabled() {
		t.Error("bearer provider without a key must stay disabled")
	}
}

func TestProviderExplicitFieldsOverridePreset(t *testing.T) {
	cfg, err := loadConfigYAML(t, `
  custom:
    preset: groq
    type: openai
    base_url: https://llm.internal.example/v1
    api_key: test-key
    models: [custom-model]
    allow_private: true
    auth:
      type: header
      header: X-Api-Key
      scheme: Token
    headers:
      X-Org: platform
    query:
      api-version: "2024-10-21"
    paths:
      chat: /v1/chat/completions
      embeddings: /v1/embeddings
      models: /v1/models
      health: /v1/health
    discover: false
`)
	if err != nil {
		t.Fatalf("load override config: %v", err)
	}
	p := cfg.Providers["custom"]
	if p.Type != "openai" {
		t.Errorf("type = %q, explicit type must beat the preset", p.Type)
	}
	if p.BaseURL != "https://llm.internal.example/v1" {
		t.Errorf("base_url = %q, explicit value must beat the preset", p.BaseURL)
	}
	if !p.AllowPrivate {
		t.Error("explicit allow_private = true was overwritten by the preset")
	}
	if p.Auth.Type != "header" || p.Auth.Header != "X-Api-Key" || p.Auth.Scheme != "Token" {
		t.Errorf("auth = %+v, explicit values must beat the preset", p.Auth)
	}
	if p.Headers["X-Org"] != "platform" {
		t.Errorf("headers = %v, explicit header lost", p.Headers)
	}
	if p.Query["api-version"] != "2024-10-21" {
		t.Errorf("query = %v, explicit query lost", p.Query)
	}
	wantPaths := ProviderPathsConfig{
		Chat:       "/v1/chat/completions",
		Embeddings: "/v1/embeddings",
		Models:     "/v1/models",
		Health:     "/v1/health",
	}
	if p.Paths != wantPaths {
		t.Errorf("paths = %+v, want %+v", p.Paths, wantPaths)
	}
	if p.Discover == nil || *p.Discover {
		t.Errorf("discover = %v, want explicit false", p.Discover)
	}
}

func TestProviderTypeInference(t *testing.T) {
	cfg, err := loadConfigYAML(t, `
  openai:
    api_key: test-key
    base_url: https://api.openai.com/v1
    models: [m]
  anthropic:
    api_key: test-key
    base_url: https://api.anthropic.com
    models: [m]
  gemini:
    api_key: test-key
    base_url: https://generativelanguage.googleapis.com/v1beta
    models: [m]
  corp-gateway:
    api_key: test-key
    base_url: https://llm.internal.example/v1
    models: [m]
`)
	if err != nil {
		t.Fatalf("load inference config: %v", err)
	}
	want := map[string]string{
		"openai":       "openai",
		"anthropic":    "anthropic",
		"gemini":       "gemini",
		"corp-gateway": "openai-compatible",
	}
	for name, wantType := range want {
		if got := cfg.Providers[name].ResolvedType(); got != wantType {
			t.Errorf("%s type = %q, want %q", name, got, wantType)
		}
	}
	// Type inference only selects the adapter; auth keeps the generic default
	// unless a preset or explicit auth block says otherwise.
	if p := cfg.Providers["anthropic"]; p.Auth.Type != "bearer" || p.Auth.Header != "Authorization" {
		t.Errorf("inferred anthropic auth = %+v, want the generic bearer default", p.Auth)
	}
	if p := cfg.Providers["openai"]; p.Auth.Type != "bearer" || p.Auth.Scheme != "Bearer" {
		t.Errorf("inferred openai auth = %+v, want bearer", p.Auth)
	}
}

func TestProviderTypePrecedence(t *testing.T) {
	cases := []struct {
		name         string
		providers    string
		wantResolved string
	}{
		{
			name:         "key name",
			providers:    "  openai:\n    api_key: test-key\n    base_url: https://api.openai.com/v1\n    models: [m]\n",
			wantResolved: "openai",
		},
		{
			name:         "preset beats key name",
			providers:    "  openai:\n    preset: groq\n    api_key: test-key\n    models: [m]\n",
			wantResolved: "openai-compatible",
		},
		{
			name:         "explicit type beats preset",
			providers:    "  openai:\n    preset: groq\n    type: gemini\n    api_key: test-key\n    models: [m]\n",
			wantResolved: "gemini",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConfigYAML(t, tc.providers)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if got := cfg.Providers["openai"].ResolvedType(); got != tc.wantResolved {
				t.Fatalf("resolved type = %q, want %q", got, tc.wantResolved)
			}
		})
	}
}

func TestProviderResolvedTypeAndEnabled(t *testing.T) {
	typeCases := []struct {
		name string
		p    ProviderConfig
		want string
	}{
		{"explicit", ProviderConfig{Type: "gemini"}, "gemini"},
		{"preset fallback", ProviderConfig{Preset: "groq"}, "openai-compatible"},
		{"empty", ProviderConfig{}, "openai-compatible"},
	}
	for _, tc := range typeCases {
		t.Run("type/"+tc.name, func(t *testing.T) {
			if got := tc.p.ResolvedType(); got != tc.want {
				t.Fatalf("ResolvedType() = %q, want %q", got, tc.want)
			}
		})
	}

	enabledCases := []struct {
		name string
		p    ProviderConfig
		want bool
	}{
		{"keyless none", ProviderConfig{Auth: ProviderAuthConfig{Type: "none"}}, true},
		{"resolved key", ProviderConfig{APIKey: "sk-test"}, true},
		{"empty key", ProviderConfig{}, false},
		{"unresolved key", ProviderConfig{APIKey: "${GATEWAY_TEST_PROVIDER_KEY}"}, false},
	}
	for _, tc := range enabledCases {
		t.Run("enabled/"+tc.name, func(t *testing.T) {
			if got := tc.p.Enabled(); got != tc.want {
				t.Fatalf("Enabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProviderKeylessOllama(t *testing.T) {
	cfg, err := loadConfigYAML(t, "  ollama:\n    preset: ollama\n    models: [qwen2.5]\n")
	if err != nil {
		t.Fatalf("load keyless ollama: %v", err)
	}
	p := cfg.Providers["ollama"]
	if !p.Enabled() {
		t.Error("ollama preset with auth.type none must be enabled without an API key")
	}
	if p.Auth.Type != "none" {
		t.Errorf("auth.type = %q, want none", p.Auth.Type)
	}
	if !p.AllowPrivate {
		t.Error("ollama preset must allow the loopback endpoint")
	}
	if p.BaseURL != "http://127.0.0.1:11434/v1" {
		t.Errorf("base_url = %q", p.BaseURL)
	}
}

func TestProviderAzurePreset(t *testing.T) {
	cfg, err := loadConfigYAML(t, `
  azure-prod:
    preset: azure
    base_url: https://corp.openai.azure.com
    api_key: azure-key
    models: [gpt-4o]
    query:
      api-version: "2024-10-21"
`)
	if err != nil {
		t.Fatalf("load azure config: %v", err)
	}
	p := cfg.Providers["azure-prod"]
	if p.ResolvedType() != "openai-compatible" {
		t.Errorf("resolved type = %q, want openai-compatible", p.ResolvedType())
	}
	if p.Auth.Type != "header" || p.Auth.Header != "api-key" || p.Auth.Scheme != "" {
		t.Errorf("azure auth = %+v, want api-key header without scheme", p.Auth)
	}
	if p.Paths.Chat != "/openai/deployments/{model}/chat/completions" {
		t.Errorf("paths.chat = %q, want the deployment template", p.Paths.Chat)
	}
	if p.Paths.Embeddings != "/openai/deployments/{model}/embeddings" {
		t.Errorf("paths.embeddings = %q, want the deployment template", p.Paths.Embeddings)
	}
	if p.Paths.Models != "" || p.Paths.Health != "" {
		t.Errorf("paths = %+v, azure has no model listing endpoint", p.Paths)
	}
	if got := p.Query["api-version"]; got != "2024-10-21" {
		t.Errorf("query.api-version = %q, want explicit value", got)
	}
	if p.Discover == nil || *p.Discover {
		t.Errorf("discover = %v, want false for azure", p.Discover)
	}
}

func TestProviderExplicitEmptyPathsAndPrivateFlag(t *testing.T) {
	// health: "" must disable the probe instead of falling back to paths.models.
	cfg, err := loadConfigYAML(t, `
  custom:
    preset: groq
    api_key: test-key
    models: [m]
    paths:
      models: /v1/models
      health: ""
`)
	if err != nil {
		t.Fatalf("load explicit empty health: %v", err)
	}
	p := cfg.Providers["custom"]
	if p.Paths.Models != "/v1/models" {
		t.Errorf("paths.models = %q, want explicit /v1/models", p.Paths.Models)
	}
	if p.Paths.Health != "" {
		t.Errorf("paths.health = %q, explicit empty must disable the probe", p.Paths.Health)
	}
	if p.Discover == nil || *p.Discover {
		t.Errorf("discover = %v, want false when models are listed", p.Discover)
	}

	// paths.models: "" must disable discovery instead of falling back to /models.
	cfg, err = loadConfigYAML(t, "  custom:\n    preset: groq\n    api_key: test-key\n    models: [m]\n    paths:\n      models: \"\"\n")
	if err != nil {
		t.Fatalf("load explicit empty models path: %v", err)
	}
	p = cfg.Providers["custom"]
	if p.Paths.Models != "" {
		t.Errorf("paths.models = %q, explicit empty must disable discovery", p.Paths.Models)
	}
	if p.Paths.Chat != "/chat/completions" {
		t.Errorf("paths.chat = %q, untouched paths keep their defaults", p.Paths.Chat)
	}

	// allow_private: false must override a local preset.
	cfg, err = loadConfigYAML(t, "  local:\n    preset: ollama\n    models: [m]\n    allow_private: false\n")
	if err != nil {
		t.Fatalf("load explicit allow_private false: %v", err)
	}
	if p := cfg.Providers["local"]; p.AllowPrivate {
		t.Error("explicit allow_private: false was overwritten by the ollama preset")
	}
}
