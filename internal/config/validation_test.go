package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	prev, had := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, prev)
		}
	})
}

func TestProviderValidationUnknownTypeAndPreset(t *testing.T) {
	cases := []struct {
		name      string
		providers string
		want      []string
	}{
		{
			name:      "unknown type",
			providers: "  foo:\n    type: openai-compat\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n",
			want:      []string{"openai-compat", "openai-compatible", "anthropic", "gemini"},
		},
		{
			name:      "unknown preset",
			providers: "  foo:\n    preset: groqq\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n",
			want:      []string{"groqq", "ollama", "openai", "azure"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfigYAML(t, tc.providers)
			if err == nil {
				t.Fatal("invalid provider type/preset was accepted")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not list %q", err, want)
				}
			}
		})
	}
}

func TestProviderAuthTypeValidation(t *testing.T) {
	providers := "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n    auth:\n      type: apikey\n"
	_, err := loadConfigYAML(t, providers)
	if err == nil {
		t.Fatal("unknown auth.type was accepted")
	}
	for _, want := range []string{"bearer", "header", "none"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not list auth type %q", err, want)
		}
	}
}

func TestProviderHeaderValidation(t *testing.T) {
	cases := []struct {
		name string
		auth string
		want string
	}{
		{"space in auth header", "    auth:\n      type: header\n      header: \"Bad Header\"\n", "auth.header"},
		{"colon in auth header", "    auth:\n      type: header\n      header: \"X:Key\"\n", "auth.header"},
		{"space in custom header", "    headers:\n      \"Bad Header\": value\n", "headers"},
		{"crlf in header value", "    headers:\n      X-Test: \"a\\r\\nInjected: x\"\n", "CR/LF"},
		{"crlf in query value", "    query:\n      api-version: \"a\\r\\nInjected: x\"\n", "CR/LF"},
		{"crlf in auth scheme", "    auth:\n      type: bearer\n      scheme: \"Bearer\\r\\nX-Injected: x\"\n", "CR/LF"},
		{"auth header collision", "    auth:\n      type: bearer\n    headers:\n      Authorization: custom\n", "collides"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			providers := "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n" + tc.auth
			_, err := loadConfigYAML(t, providers)
			if err == nil {
				t.Fatalf("invalid header/query was accepted: %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestProviderPathValidation(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{"missing leading slash", "chat/completions"},
		{"parent traversal", "/v1/../admin"},
		{"absolute URL", "https://evil.example/v1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			providers := "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n    paths:\n      chat: " + tc.path + "\n"
			_, err := loadConfigYAML(t, providers)
			if err == nil {
				t.Fatalf("invalid path %q was accepted", tc.path)
			}
			if !strings.Contains(err.Error(), "paths.chat") {
				t.Fatalf("error = %v, want a paths.chat error", err)
			}
		})
	}

	t.Run("model template allowed", func(t *testing.T) {
		cfg, err := loadConfigYAML(t, "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n    paths:\n      chat: /deployments/{model}/chat/completions\n")
		if err != nil {
			t.Fatalf("literal {model} path rejected: %v", err)
		}
		if got := cfg.Providers["foo"].Paths.Chat; got != "/deployments/{model}/chat/completions" {
			t.Fatalf("paths.chat = %q, the template must be preserved verbatim", got)
		}
	})
}

func TestProviderUnresolvedBaseURL(t *testing.T) {
	const envVar = "GATEWAY_TEST_UNRESOLVED_BASE_URL_9f3"
	unsetEnv(t, envVar)

	providers := "  foo:\n    api_key: test-key\n    base_url: ${" + envVar + "}\n    models: [m]\n"
	_, err := loadConfigYAML(t, providers)
	if err == nil || !strings.Contains(err.Error(), "base_url") {
		t.Fatalf("unresolved base_url error = %v, want a base_url error", err)
	}

	// ValidateStrict must reject it too when a config is mutated after Load.
	cfg, err := loadConfigYAML(t, "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n")
	if err != nil {
		t.Fatalf("load valid: %v", err)
	}
	p := cfg.Providers["foo"]
	p.BaseURL = "${" + envVar + "}"
	cfg.Providers["foo"] = p
	if err := cfg.ValidateStrict(); err == nil || !strings.Contains(err.Error(), "base_url") {
		t.Fatalf("strict unresolved base_url error = %v, want a base_url error", err)
	}
}

func TestProviderDiscoverValidation(t *testing.T) {
	_, err := loadConfigYAML(t, "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n    discover: false\n")
	if err == nil || !strings.Contains(err.Error(), "discover") {
		t.Fatalf("discover=false with no models error = %v, want a discover error", err)
	}

	if _, err := loadConfigYAML(t, "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n    discover: false\n"); err != nil {
		t.Fatalf("discover=false with models was rejected: %v", err)
	}

	cfg, err := loadConfigYAML(t, "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n")
	if err != nil {
		t.Fatalf("load discovery default: %v", err)
	}
	p := cfg.Providers["foo"]
	if p.Discover == nil || !*p.Discover {
		t.Fatalf("discover = %v, want true when models are empty and a models path is set", p.Discover)
	}
}

func TestProviderAzureRequiredWiring(t *testing.T) {
	const base = "  azure-prod:\n    preset: azure\n    api_key: test-key\n    models: [gpt-4o]\n"
	cases := []struct {
		name  string
		extra string
		want  string
	}{
		{"missing api-version", "    base_url: https://corp.openai.azure.com\n", "api-version"},
		{"empty api-version", "    base_url: https://corp.openai.azure.com\n    query:\n      api-version: \"\"\n", "api-version"},
		{"missing base_url", "    query:\n      api-version: \"2024-10-21\"\n", "base_url"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfigYAML(t, base+tc.extra)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("azure error = %v, want substring %q", err, tc.want)
			}
		})
	}

	// A disabled Azure provider still needs its tenant endpoint: otherwise a
	// later key rotation would resurrect an unusable provider.
	disabled := "  azure-prod:\n    preset: azure\n    models: [gpt-4o]\n    query:\n      api-version: \"2024-10-21\"\n"
	if _, err := loadConfigYAML(t, disabled); err == nil || !strings.Contains(err.Error(), "base_url") {
		t.Fatalf("keyless azure without base_url error = %v, want a base_url error", err)
	}

	if _, err := loadConfigYAML(t, base+"    base_url: https://corp.openai.azure.com\n    query:\n      api-version: \"2024-10-21\"\n"); err != nil {
		t.Fatalf("fully configured azure preset rejected: %v", err)
	}

	// The preset wiring error must surface even when no models are listed, so
	// the operator fixes api-version instead of guessing at discovery.
	if _, err := loadConfigYAML(t, "  azure-prod:\n    preset: azure\n    api_key: test-key\n    base_url: https://corp.openai.azure.com\n"); err == nil || !strings.Contains(err.Error(), "api-version") {
		t.Fatalf("azure without models or api-version error = %v, want an api-version error", err)
	}
}

func TestProviderAuthNoneAllowsEmptyKey(t *testing.T) {
	cfg, err := loadConfigYAML(t, `
  local:
    type: openai-compatible
    base_url: http://127.0.0.1:8000/v1
    allow_private: true
    auth:
      type: none
    models: [local-model]
`)
	if err != nil {
		t.Fatalf("keyless auth.none provider rejected: %v", err)
	}
	p := cfg.Providers["local"]
	if !p.Enabled() {
		t.Fatal("auth.type none provider with no key must be enabled")
	}
	if p.APIKey != "" {
		t.Fatalf("api_key = %q, want empty", p.APIKey)
	}
}

func TestProviderStreamIdleTimeoutParsed(t *testing.T) {
	cfg, err := loadConfigYAML(t, "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n    stream_idle_timeout: 45s\n")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Providers["foo"].StreamIdleTimeout; got != 45*time.Second {
		t.Fatalf("stream_idle_timeout = %v, want 45s", got)
	}
}

func TestProviderStreamIdleTimeoutBounds(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  string
	}{
		{"negative", "-1s", "must be >= 0"},
		{"above maximum", "16m", "must be <="},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			providers := "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n    stream_idle_timeout: " + tc.value + "\n"
			_, err := loadConfigYAML(t, providers)
			if err == nil {
				t.Fatalf("stream_idle_timeout %s was accepted", tc.value)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want %q", err, tc.want)
			}
		})
	}
}

func TestLedgerConfigValidation(t *testing.T) {
	valid := LedgerConfig{
		Enabled:       true,
		PostgresURL:   "postgres://user:pass@db.example:5432/gateway?sslmode=require",
		QueueSize:     100,
		BatchSize:     10,
		FlushInterval: time.Second,
		WriteTimeout:  5 * time.Second,
		MaxAttempts:   3,
		RetryDelay:    500 * time.Millisecond,
	}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid ledger config rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*LedgerConfig)
		want   string
	}{
		{"missing url", func(l *LedgerConfig) { l.PostgresURL = "" }, "postgres_url is required"},
		{"unresolved env", func(l *LedgerConfig) { l.PostgresURL = "${LEDGER_POSTGRES_URL}" }, "unset environment variable"},
		{"bad scheme", func(l *LedgerConfig) { l.PostgresURL = "mysql://db/gateway" }, "postgres:// or postgresql://"},
		{"batch above queue", func(l *LedgerConfig) { l.BatchSize = l.QueueSize + 1 }, "batch_size"},
		{"flush too long", func(l *LedgerConfig) { l.FlushInterval = 2 * time.Minute }, "flush_interval"},
		{"too many attempts", func(l *LedgerConfig) { l.MaxAttempts = 11 }, "max_attempts"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			tc.mutate(&cfg)
			err := cfg.validate()
			if err == nil {
				t.Fatalf("invalid ledger config accepted: %+v", cfg)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want %q", err, tc.want)
			}
		})
	}
}

func TestLedgerRequiresRestartButDoesNotBlockOtherReloads(t *testing.T) {
	prev := &Config{Ledger: LedgerConfig{Enabled: true, PostgresURL: "postgres://db/one"}}
	next := &Config{Ledger: LedgerConfig{Enabled: true, PostgresURL: "postgres://db/two"}}
	warnings := next.DeferredRestartFields(prev)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "ledger") {
		t.Fatalf("warnings = %v, want one ledger restart warning", warnings)
	}
	next.ApplyReloadable(prev)
	if next.Ledger != prev.Ledger {
		t.Fatalf("ledger was not kept at the running value: %+v", next.Ledger)
	}
}

func TestControlPlaneConfigValidation(t *testing.T) {
	valid := ControlPlaneConfig{
		Enabled:        true,
		PostgresURL:    "postgres://user:pass@db.example:5432/gateway?sslmode=require",
		ReloadInterval: 5 * time.Second,
	}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid control plane rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*ControlPlaneConfig)
		want   string
	}{
		{"missing url", func(c *ControlPlaneConfig) { c.PostgresURL = "" }, "postgres_url is required"},
		{"unresolved env", func(c *ControlPlaneConfig) { c.PostgresURL = "${CONTROL_PLANE_POSTGRES_URL}" }, "unset environment variable"},
		{"bad scheme", func(c *ControlPlaneConfig) { c.PostgresURL = "mysql://db/gateway" }, "postgres:// or postgresql://"},
		{"interval too small", func(c *ControlPlaneConfig) { c.ReloadInterval = 10 * time.Millisecond }, "reload_interval"},
		{"interval too large", func(c *ControlPlaneConfig) { c.ReloadInterval = 10 * time.Minute }, "reload_interval"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			tc.mutate(&cfg)
			err := cfg.validate()
			if err == nil {
				t.Fatalf("invalid control plane accepted: %+v", cfg)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want %q", err, tc.want)
			}
		})
	}
}

func TestControlPlaneRequiresRestart(t *testing.T) {
	prev := &Config{ControlPlane: ControlPlaneConfig{Enabled: true, PostgresURL: "postgres://db/one"}}
	next := &Config{ControlPlane: ControlPlaneConfig{Enabled: false, PostgresURL: "postgres://db/two"}}
	warnings := next.DeferredRestartFields(prev)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "control_plane") {
		t.Fatalf("warnings = %v, want one control_plane restart warning", warnings)
	}
	next.ApplyReloadable(prev)
	if next.ControlPlane != prev.ControlPlane {
		t.Fatalf("control plane was not kept at the running value: %+v", next.ControlPlane)
	}
}

func TestStrictControlPlaneNeedsAuth(t *testing.T) {
	cfg, err := loadConfigYAML(t, "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n")
	if err != nil {
		t.Fatalf("base config: %v", err)
	}
	cfg.Auth.Enabled = false
	cfg.ControlPlane = ControlPlaneConfig{Enabled: true, PostgresURL: "postgres://db/gateway", ReloadInterval: 5 * time.Second}
	err = cfg.ValidateStrict()
	if err == nil || !strings.Contains(err.Error(), "control_plane.enabled requires auth.enabled") {
		t.Fatalf("strict error = %v, want control_plane/auth message", err)
	}
}

func TestLedgerReconciliationDefaultsAndBounds(t *testing.T) {
	cfg := &Config{Ledger: LedgerConfig{Enabled: true, PostgresURL: "postgres://db/gateway"}}
	setDefaults(cfg)
	if cfg.Ledger.ReconcileInterval != time.Hour {
		t.Fatalf("reconcile_interval = %v, want 1h", cfg.Ledger.ReconcileInterval)
	}
	if cfg.Ledger.ReconcileThreshold != 0.005 {
		t.Fatalf("reconcile_threshold = %v, want 0.005", cfg.Ledger.ReconcileThreshold)
	}
	base := LedgerConfig{
		Enabled:            true,
		PostgresURL:        "postgres://db/gateway",
		QueueSize:          10,
		BatchSize:          1,
		FlushInterval:      time.Second,
		WriteTimeout:       time.Second,
		MaxAttempts:        1,
		ReconcileInterval:  time.Minute,
		ReconcileThreshold: 0.01,
	}
	cases := []struct {
		name   string
		mutate func(*LedgerConfig)
		want   string
	}{
		{"interval too small", func(l *LedgerConfig) { l.ReconcileInterval = 30 * time.Second }, "at least 1m"},
		{"interval too large", func(l *LedgerConfig) { l.ReconcileInterval = 48 * time.Hour }, "reconcile_interval"},
		{"threshold above one", func(l *LedgerConfig) { l.ReconcileThreshold = 1.5 }, "reconcile_threshold"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := base
			tc.mutate(&l)
			err := l.validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestHedgeTimeoutDefaultAndValidation(t *testing.T) {
	cfg, err := loadConfigYAML(t, "  foo:\n    api_key: test-key\n    base_url: https://llm.example/v1\n    models: [m]\n")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got := cfg.Resilience.Hedge.Timeout; got != 60*time.Second {
		t.Fatalf("default hedge timeout = %v, want 60s", got)
	}

	cfg.Resilience.Hedge.Timeout = -time.Second
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "resilience.hedge.timeout") {
		t.Fatalf("negative hedge timeout error = %v", err)
	}

	cfg.Resilience.Hedge.Timeout = 11 * time.Minute
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "resilience.hedge.timeout") {
		t.Fatalf("oversized hedge timeout error = %v", err)
	}

	cfg.Resilience.Hedge.Timeout = 10 * time.Minute
	if err := cfg.Validate(); err != nil {
		t.Fatalf("maximum hedge timeout rejected: %v", err)
	}
}

func loadConfigWithServer(t *testing.T, serverExtra string) (*Config, error) {
	t.Helper()
	content := `
server:
  port: 8080
  read_timeout: 5s
  write_timeout: 5s
` + serverExtra + `
providers:
  foo:
    api_key: test-key
    base_url: https://llm.example/v1
    models: [m]
admin:
  port: 8081
  api_key: admin-test-key-0123456789abcdef0123
  allow_insecure: false
`
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return Load(path)
}

func TestMetricsTokenValidation(t *testing.T) {
	sixteen := strings.Repeat("a", 16)
	cfg, err := loadConfigWithServer(t, "  metrics_token: "+sixteen+"\n")
	if err != nil {
		t.Fatalf("valid metrics token rejected: %v", err)
	}
	if cfg.Server.MetricsToken != sixteen {
		t.Fatalf("metrics_token = %q", cfg.Server.MetricsToken)
	}

	if _, err := loadConfigWithServer(t, ""); err != nil {
		t.Fatalf("unset metrics_token rejected: %v", err)
	}
	if _, err := loadConfigWithServer(t, "  metrics_token: \"\"\n"); err != nil {
		t.Fatalf("empty metrics_token rejected: %v", err)
	}
	if _, err := loadConfigWithServer(t, "  metrics_token: \""+strings.Repeat("x", 512)+"\"\n"); err != nil {
		t.Fatalf("512-byte metrics token rejected: %v", err)
	}

	t.Setenv("W4_METRICS_TOKEN", sixteen)
	fromEnv, err := loadConfigWithServer(t, "  metrics_token: ${W4_METRICS_TOKEN}\n")
	if err != nil {
		t.Fatalf("metrics token from env rejected: %v", err)
	}
	if fromEnv.Server.MetricsToken != sixteen {
		t.Fatalf("metrics token from env = %q", fromEnv.Server.MetricsToken)
	}

	unsetEnv(t, "W4_UNSET_METRICS_TOKEN")
	cases := []struct {
		name  string
		value string
		want  string
	}{
		{"too short", `"` + strings.Repeat("a", 15) + `"`, "16..512"},
		{"too long", `"` + strings.Repeat("a", 513) + `"`, "16..512"},
		{"internal space", `"aaaaaaaaaaaa aaa"`, "whitespace"},
		{"leading space", `" aaaaaaaaaaaaaaaa"`, "whitespace"},
		{"trailing space", `"aaaaaaaaaaaaaaaa "`, "whitespace"},
		{"blank", `"   "`, "blank"},
		{"unresolved env", `"${W4_UNSET_METRICS_TOKEN}"`, "unset environment variable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfigWithServer(t, "  metrics_token: "+tc.value+"\n")
			if err == nil {
				t.Fatal("invalid metrics_token accepted")
			}
			if !strings.Contains(err.Error(), "server.metrics_token") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want server.metrics_token and %q", err, tc.want)
			}
		})
	}
}

func TestMetricsTokenIsRestartOnly(t *testing.T) {
	running := strings.Repeat("a", 16)
	cfg, err := loadConfigWithServer(t, "  metrics_token: "+running+"\n")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	candidate := cfg.Clone()
	requested := strings.Repeat("b", 16)
	candidate.Server.MetricsToken = requested

	warnings := candidate.ApplyReloadable(cfg)
	if candidate.Server.MetricsToken != running {
		t.Fatalf("token = %q, want the running value kept", candidate.Server.MetricsToken)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "server.metrics_token") {
		t.Fatalf("warnings = %v, want one server.metrics_token warning", warnings)
	}
	if strings.Contains(warnings[0], requested) || strings.Contains(warnings[0], running) {
		t.Fatalf("warning leaked the token: %q", warnings[0])
	}
}
