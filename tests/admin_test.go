package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/admin"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/capability"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/config"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/provider"
	"github.com/Francisco-cor/LLM-API-Gateway/internal/proxy"
	"io"
	"log/slog"
)

func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	f, err := os.CreateTemp("", "config-*.yaml")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	f.Close()
	t.Cleanup(func() { os.Remove(f.Name()) })
	return f.Name()
}

func minimalValidConfig() string {
	return `
server:
  port: 8080
  read_timeout: 30s
  write_timeout: 60s
providers:
  openai:
    api_key: test-key
    base_url: https://api.openai.com/v1
    timeout: 30s
    models: [gpt-4o]
fallback_chain: [openai]
admin:
  port: 8081
  api_key: admin_secret_0123456789abcdef01234567
logging:
  level: info
  format: json
`
}

func TestAdmin_Auth(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	registry := proxy.NewRegistry([]provider.Provider{
		&mockProvider{name: "openai", models: []string{"gpt-4o"}},
	})
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, registry, nil, nil)
	h := srv.Handler()

	// no auth => 401
	req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("no auth got %d want 401", w.Code)
	}
	// wrong key => 401
	req = httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("wrong key got %d want 401", w.Code)
	}
	// correct Bearer => 200
	req = httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("correct auth got %d want 200 body %s", w.Code, w.Body.String())
	}
	// X-Admin-API-Key header => 200
	req = httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("X-Admin-API-Key", "admin_secret_0123456789abcdef01234567")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("X-Admin-API-Key got %d want 200", w.Code)
	}
	// auth disabled when apiKey empty => allow without header
	srv2 := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "", "", cfg, registry, nil, nil)
	h2 := srv2.Handler()
	req = httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	w = httptest.NewRecorder()
	h2.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("no apiKey disabled got %d want 200", w.Code)
	}
}

func TestAdmin_GetConfigRedacted(t *testing.T) {
	cfg, _ := config.Load(writeTempConfig(t, minimalValidConfig()))
	cfg.RateLimit.RedisURL = "redis://:supersecret@redis:6379/0"
	cfg.Ledger.PostgresURL = "postgres://gateway:supersecret@db:5432/gateway?sslmode=require"
	cfg.ControlPlane.PostgresURL = "postgres://gateway:supersecret@db:5432/gateway?sslmode=require"
	registry := proxy.NewRegistry([]provider.Provider{&mockProvider{name: "openai", models: []string{"gpt-4o"}}})
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, registry, nil, nil)
	h := srv.Handler()
	req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/config %d", w.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	// providers api_key should be redacted
	provs, ok := body["Providers"].(map[string]any)
	if !ok {
		t.Fatalf("Providers not in body %v", body)
	}
	openai, ok := provs["openai"].(map[string]any)
	if !ok {
		t.Fatalf("openai not found")
	}
	if openai["APIKey"] != "***" {
		t.Errorf("APIKey not redacted: %v", openai["APIKey"])
	}
	if rateLimit, ok := body["RateLimit"].(map[string]any); !ok || rateLimit["RedisURL"] != "***" {
		t.Errorf("RedisURL not redacted: %v", body["RateLimit"])
	}
	if ledger, ok := body["Ledger"].(map[string]any); !ok || ledger["PostgresURL"] != "***" {
		t.Errorf("PostgresURL not redacted: %v", body["Ledger"])
	}
	if controlPlane, ok := body["ControlPlane"].(map[string]any); !ok || controlPlane["PostgresURL"] != "***" {
		t.Errorf("control plane PostgresURL not redacted: %v", body["ControlPlane"])
	}
}

func TestAdmin_GetConfigRedactsProviderHeadersAndQuery(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, `
server:
  port: 8080
providers:
  openai:
    api_key: provider-secret
    base_url: https://api.openai.com/v1
    timeout: 30s
    models: [gpt-4o]
  custom:
    type: openai-compatible
    api_key: provider-secret
    base_url: https://api.example.com/v1
    timeout: 30s
    models: [custom-model]
    auth:
      type: none
    headers:
      Authorization: "Bearer header-secret"
      X-Org: platform
    query:
      api-version: "2024-10-21"
      key: query-secret
fallback_chain: [openai]
admin:
  port: 8081
  api_key: admin_secret_0123456789abcdef01234567
logging:
  level: info
  format: json
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	registry := proxy.NewRegistry([]provider.Provider{
		&mockProvider{name: "openai", models: []string{"gpt-4o"}},
		&mockProvider{name: "custom", models: []string{"custom-model"}},
	})
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, registry, nil, nil)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/config %d body %s", w.Code, w.Body.String())
	}
	raw := w.Body.String()
	for _, secret := range []string{"provider-secret", "header-secret", "query-secret"} {
		if strings.Contains(raw, secret) {
			t.Errorf("GET /admin/config leaked %q: %s", secret, raw)
		}
	}

	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	providers, ok := body["Providers"].(map[string]any)
	if !ok {
		t.Fatalf("Providers not in body: %v", body)
	}
	custom, ok := providers["custom"].(map[string]any)
	if !ok {
		t.Fatalf("custom provider not in body: %v", providers)
	}
	if custom["APIKey"] != "***" {
		t.Errorf("custom APIKey not redacted: %v", custom["APIKey"])
	}
	headers, ok := custom["Headers"].(map[string]any)
	if !ok {
		t.Fatalf("custom Headers not in body: %v", custom)
	}
	if headers["Authorization"] != "***" {
		t.Errorf("Authorization header not redacted: %v", headers["Authorization"])
	}
	if headers["X-Org"] != "platform" {
		t.Errorf("non-secret header was altered: %v", headers["X-Org"])
	}
	query, ok := custom["Query"].(map[string]any)
	if !ok {
		t.Fatalf("custom Query not in body: %v", custom)
	}
	if query["key"] != "***" {
		t.Errorf("query key not redacted: %v", query["key"])
	}
	if query["api-version"] != "2024-10-21" {
		t.Errorf("non-secret query value was altered: %v", query["api-version"])
	}

	// Redaction must not mutate the live config: later requests still use the
	// real credentials.
	if got := cfg.Providers["custom"].Headers["Authorization"]; got != "Bearer header-secret" {
		t.Errorf("live header mutated to %q", got)
	}
	if got := cfg.Providers["custom"].Query["key"]; got != "query-secret" {
		t.Errorf("live query mutated to %q", got)
	}

	// /admin/providers must stay a provider list, without leaking config.
	req = httptest.NewRequest(http.MethodGet, "/admin/providers", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/providers %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "provider-secret") || strings.Contains(w.Body.String(), "header-secret") {
		t.Errorf("GET /admin/providers leaked a credential: %s", w.Body.String())
	}
}

func TestAdmin_ReloadRollback(t *testing.T) {
	valid := minimalValidConfig()
	path := writeTempConfig(t, valid)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	registry := proxy.NewRegistry([]provider.Provider{&mockProvider{name: "openai", models: []string{"gpt-4o"}}})
	// track apply calls
	var applyCount int
	var mu sync.Mutex
	apply := func(newCfg *config.Config) error {
		mu.Lock()
		applyCount++
		mu.Unlock()
		// simulate live apply: update registry if needed (for test, just succeed)
		return nil
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", path, cfg, registry, apply, nil)
	h := srv.Handler()

	// invalid config: server.port out of range
	invalid := `
server:
  port: 99999
providers:
  openai:
    api_key: test
    base_url: https://api.openai.com/v1
    timeout: 30s
    models: [gpt-4o]
fallback_chain: [openai]
admin:
  port: 8081
  api_key: admin_secret_0123456789abcdef01234567
`
	if err := os.WriteFile(path, []byte(invalid), 0644); err != nil {
		t.Fatalf("write invalid: %v", err)
	}
	// POST reload should fail 400
	req := httptest.NewRequest(http.MethodPost, "/admin/reload", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid reload got %d want 400 body %s", w.Code, w.Body.String())
	}
	// GET config should still be old valid (port 8080)
	req = httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	srvMap, _ := got["Server"].(map[string]any)
	if srvMap["Port"].(float64) != 8080 {
		t.Errorf("after failed reload port %v want 8080 (rollback)", srvMap["Port"])
	}
	// valid reload should succeed
	if err := os.WriteFile(path, []byte(valid), 0644); err != nil {
		t.Fatalf("write valid: %v", err)
	}
	// need to wait a tiny for file to settle? POST will Load directly, not watch.
	req = httptest.NewRequest(http.MethodPost, "/admin/reload", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("valid reload got %d want 200 body %s", w.Code, w.Body.String())
	}
	mu.Lock()
	c := applyCount
	mu.Unlock()
	if c == 0 {
		t.Error("apply not called on valid reload")
	}
	// restore valid for other tests
	_ = os.WriteFile(path, []byte(valid), 0644)
}

func TestAdmin_PatchRuntime(t *testing.T) {
	cfg, _ := config.Load(writeTempConfig(t, minimalValidConfig()))
	registry := proxy.NewRegistry([]provider.Provider{&mockProvider{name: "openai", models: []string{"gpt-4o"}}})
	var applied *config.Config
	var mu sync.Mutex
	apply := func(newCfg *config.Config) error {
		mu.Lock()
		applied = newCfg
		mu.Unlock()
		return nil
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, registry, apply, nil)
	h := srv.Handler()

	// valid patch: change rate_limit burst and cache ttl
	patch := map[string]any{
		"rate_limit": map[string]any{"burst": 99, "redis_url": "redis://:secret@redis:6379/0"},
		"cache":      map[string]any{"ttl": "10m"},
		"resilience": map[string]any{"circuit": map[string]any{"failure_threshold": 10}},
	}
	body, _ := json.Marshal(patch)
	req := httptest.NewRequest(http.MethodPatch, "/admin/config", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH got %d want 200 body %s", w.Code, w.Body.String())
	}
	mu.Lock()
	if applied == nil || applied.RateLimit.Burst != 99 {
		t.Errorf("patch not applied burst %v", applied)
	}
	if applied.RateLimit.RedisURL != "redis://:secret@redis:6379/0" {
		t.Errorf("redis url not applied: %q", applied.RateLimit.RedisURL)
	}
	if applied.Cache.TTL != 10*time.Minute {
		t.Errorf("cache ttl %v want 10m", applied.Cache.TTL)
	}
	if applied.Resilience.Circuit.FailureThreshold != 10 {
		t.Errorf("circuit threshold %v want 10", applied.Resilience.Circuit.FailureThreshold)
	}
	mu.Unlock()

	// GET should reflect new values
	req = httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	rl, _ := got["RateLimit"].(map[string]any)
	if rl["Burst"].(float64) != 99 {
		t.Errorf("GET after patch burst %v want 99", rl["Burst"])
	}

	// invalid patch: bad duration
	patch2 := map[string]any{"cache": map[string]any{"ttl": "not-a-duration"}}
	body, _ = json.Marshal(patch2)
	req = httptest.NewRequest(http.MethodPatch, "/admin/config", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid patch got %d want 400", w.Code)
	}
	// config should remain previous valid (burst 99)
	req = httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	rl, _ = got["RateLimit"].(map[string]any)
	if rl["Burst"].(float64) != 99 {
		t.Errorf("after invalid patch burst %v want 99 (rollback)", rl["Burst"])
	}

	// invalid patch: validation fails (burst negative)
	patch3 := map[string]any{"rate_limit": map[string]any{"burst": -1}}
	body, _ = json.Marshal(patch3)
	req = httptest.NewRequest(http.MethodPatch, "/admin/config", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("negative burst patch got %d want 400", w.Code)
	}
}

func TestAdmin_ConcurrentReloadSafety(t *testing.T) {
	cfg, _ := config.Load(writeTempConfig(t, minimalValidConfig()))
	registry := proxy.NewRegistry([]provider.Provider{&mockProvider{name: "openai", models: []string{"gpt-4o"}}})
	var mu sync.Mutex
	var count int
	apply := func(newCfg *config.Config) error {
		mu.Lock()
		count++
		mu.Unlock()
		// simulate small work
		time.Sleep(10 * time.Millisecond)
		return nil
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, registry, apply, nil)
	h := srv.Handler()

	var wg sync.WaitGroup
	errs := make([]int, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			patch := map[string]any{"rate_limit": map[string]any{"burst": 10 + idx}}
			body, _ := json.Marshal(patch)
			req := httptest.NewRequest(http.MethodPatch, "/admin/config", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			errs[idx] = w.Code
		}(i)
	}
	wg.Wait()
	for i, code := range errs {
		if code != http.StatusOK && code != http.StatusBadRequest {
			t.Errorf("concurrent %d got %d", i, code)
		}
	}
	// final GET should be valid
	req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("final GET %d", w.Code)
	}
	mu.Lock()
	c := count
	mu.Unlock()
	if c != 20 {
		t.Errorf("apply count %d want 20", c)
	}
}

func TestAdmin_GetProviders(t *testing.T) {
	cfg, _ := config.Load(writeTempConfig(t, minimalValidConfig()))
	registry := proxy.NewRegistry([]provider.Provider{
		&mockProvider{name: "openai", models: []string{"gpt-4o", "text-embedding-3-small"}},
		&mockProvider{name: "gemini", models: []string{"gemini-2.5-flash"}},
	})
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, registry, nil, nil)
	h := srv.Handler()
	req := httptest.NewRequest(http.MethodGet, "/admin/providers", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/providers %d", w.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	provs, ok := body["providers"].([]any)
	// admin returns {"providers": [...]} lower case for this endpoint (custom)
	if !ok {
		// fallback to Providers capital if marshaled via config struct? but providers endpoint uses custom struct with json tag "providers"
		provs, ok = body["Providers"].([]any)
	}
	if !ok || len(provs) != 2 {
		t.Fatalf("providers %v", body["providers"])
	}
}

func TestAdmin_GetProvidersIncludesCapabilities(t *testing.T) {
	cfg, _ := config.Load(writeTempConfig(t, minimalValidConfig()))
	registry := proxy.NewRegistryWithCapabilities(
		[]provider.Provider{
			&mockProvider{name: "openai", models: []string{"gpt-4o", "text-embedding-3-small"}},
		},
		nil,
		nil,
		map[string]capability.Table{"openai": capability.NewTable("openai", "", nil)},
	)
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, registry, nil, nil)
	h := srv.Handler()
	req := httptest.NewRequest(http.MethodGet, "/admin/providers", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/providers %d", w.Code)
	}
	var body struct {
		Providers []struct {
			Name         string                    `json:"name"`
			Capabilities map[string]capability.Set `json:"capabilities"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Providers) != 1 {
		t.Fatalf("providers = %d", len(body.Providers))
	}
	caps := body.Providers[0].Capabilities
	if caps["gpt-4o"].Chat != true || caps["gpt-4o"].Vision != true {
		t.Errorf("gpt-4o capabilities = %+v", caps["gpt-4o"])
	}
	if caps["text-embedding-3-small"].Chat != false || caps["text-embedding-3-small"].Embeddings != true {
		t.Errorf("embedding capabilities = %+v", caps["text-embedding-3-small"])
	}
}

func TestAdmin_WatchFile(t *testing.T) {
	// test config.Watch polling detects change
	valid := minimalValidConfig()
	path := writeTempConfig(t, valid)
	cfg, _ := config.Load(path)
	var mu sync.Mutex
	var seen *config.Config
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = config.Watch(ctx, path, 200*time.Millisecond, func(newCfg *config.Config) error {
			mu.Lock()
			seen = newCfg
			mu.Unlock()
			return nil
		})
	}()
	// wait a bit then modify file to change fallback_chain
	time.Sleep(300 * time.Millisecond)
	modified := `
server:
  port: 8080
providers:
  openai:
    api_key: test-key
    base_url: https://api.openai.com/v1
    timeout: 30s
    models: [gpt-4o, gpt-4o-mini]
fallback_chain: [openai]
admin:
  port: 8081
  api_key: admin_secret_0123456789abcdef01234567
`
	if err := os.WriteFile(path, []byte(modified), 0644); err != nil {
		t.Fatalf("write modified: %v", err)
	}
	// wait for watcher to pick up (poll interval 200ms + debounce 100ms)
	time.Sleep(800 * time.Millisecond)
	mu.Lock()
	got := seen
	mu.Unlock()
	if got == nil {
		t.Fatal("watch did not detect change")
	}
	if len(got.Providers["openai"].Models) != 2 {
		t.Errorf("watched models %v want 2", got.Providers["openai"].Models)
	}
	_ = cfg // avoid unused
}

func TestAdmin_ReloadViaFileWatcherRollback(t *testing.T) {
	// Ensure invalid file change does not trigger onChange
	valid := minimalValidConfig()
	path := writeTempConfig(t, valid)
	var called bool
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = config.Watch(ctx, path, 200*time.Millisecond, func(newCfg *config.Config) error {
			called = true
			return nil
		})
	}()
	time.Sleep(300 * time.Millisecond)
	// write invalid yaml
	if err := os.WriteFile(path, []byte("not: yaml: [bad"), 0644); err != nil {
		t.Fatalf("write invalid: %v", err)
	}
	time.Sleep(600 * time.Millisecond)
	if called {
		t.Error("watch should not call onChange for invalid yaml")
	}
}

func TestAdmin_PatchIfMatchETag(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	registry := proxy.NewRegistry([]provider.Provider{&mockProvider{name: "openai", models: []string{"gpt-4o"}}})
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, registry, nil, nil)
	h := srv.Handler()

	get := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
		req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	patch := func(ifMatch string, burst int) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"rate_limit": map[string]any{"burst": burst}})
		req := httptest.NewRequest(http.MethodPatch, "/admin/config", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
		req.Header.Set("Content-Type", "application/json")
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	first := get()
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("GET /admin/config did not return an ETag")
	}

	stale := patch(`"stale-version"`, 77)
	if stale.Code != http.StatusConflict {
		t.Fatalf("stale If-Match got %d, want 409 body %s", stale.Code, stale.Body.String())
	}
	if got := patch(etag, 88); got.Code != http.StatusOK {
		t.Fatalf("current If-Match got %d, want 200 body %s", got.Code, got.Body.String())
	}
	updated := get()
	if updated.Header().Get("ETag") == etag {
		t.Fatal("ETag did not change after a successful patch")
	}
	if got := patch("*", 99); got.Code != http.StatusOK {
		t.Fatalf("If-Match * got %d, want 200", got.Code)
	}
}

func TestAdmin_RedactsProviderURLSecrets(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	p := cfg.Providers["openai"]
	p.BaseURL = "https://user:password@api.example.com/v1?api-version=secret-value"
	cfg.Providers["openai"] = p
	cfg.Auth.KeyPepper = "super-secret-pepper"

	registry := proxy.NewRegistry([]provider.Provider{&mockProvider{name: "openai", models: []string{"gpt-4o"}}})
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, registry, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/config %d", w.Code)
	}
	body := w.Body.String()
	for _, secret := range []string{"password", "secret-value", "super-secret-pepper"} {
		if strings.Contains(body, secret) {
			t.Fatalf("response leaked %q: %s", secret, body)
		}
	}
	if !strings.Contains(body, "api.example.com") {
		t.Fatalf("response lost the endpoint host: %s", body)
	}
}

func TestAdmin_AuditRecordsAuthAndPatch(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	var logs bytes.Buffer
	srv := admin.New(slog.New(slog.NewTextHandler(&logs, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, nil, nil, nil)
	h := srv.Handler()

	// Failed auth.
	req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Bearer wrong-key")
	req.Header.Set("X-Request-ID", "req-audit-1")
	h.ServeHTTP(httptest.NewRecorder(), req)

	// Authenticated patch.
	body, _ := json.Marshal(map[string]any{"rate_limit": map[string]any{"burst": 42}})
	req = httptest.NewRequest(http.MethodPatch, "/admin/config", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	req.Header.Set("X-Request-ID", "req-audit-2")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH got %d", rec.Code)
	}

	out := logs.String()
	for _, want := range []string{
		"admin_audit=true",
		"action=auth_failure",
		"action=patch",
		"remote_ip=",
		"request_id=req-audit-1",
		"request_id=req-audit-2",
		"detail=",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("audit log missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "wrong-key") || strings.Contains(out, "admin_secret_0123456789abcdef01234567") {
		t.Fatalf("audit log leaked a credential:\n%s", out)
	}
}

func TestAdmin_SetAPIKeyRotatesWithoutRestart(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "old-admin-key", "", cfg, nil, nil, nil)
	srv.SetRequireAuth(true)
	h := srv.Handler()

	do := func(key string) int {
		req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	if got := do("old-admin-key"); got != http.StatusOK {
		t.Fatalf("old key before rotation got %d", got)
	}
	srv.SetAPIKey("new-admin-key")
	if got := do("old-admin-key"); got != http.StatusUnauthorized {
		t.Fatalf("rotated-out key got %d, want 401", got)
	}
	if got := do("new-admin-key"); got != http.StatusOK {
		t.Fatalf("rotated-in key got %d, want 200", got)
	}
}

func TestAdmin_FailedAuthIsRateLimited(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, nil, nil, nil)
	h := srv.Handler()

	do := func(remoteAddr, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
		req.RemoteAddr = remoteAddr
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	var last *httptest.ResponseRecorder
	for i := 0; i < 20; i++ {
		last = do("203.0.113.50:1234", "bad")
		want := http.StatusUnauthorized
		if i == 19 {
			want = http.StatusTooManyRequests
		}
		if last.Code != want {
			t.Fatalf("attempt %d got %d, want %d", i, last.Code, want)
		}
	}
	if last.Header().Get("Retry-After") == "" {
		t.Fatal("429 response is missing Retry-After")
	}
	// A valid admin key is never throttled by another operator's failures.
	valid := do("203.0.113.50:1235", "admin_secret_0123456789abcdef01234567")
	if valid.Code != http.StatusOK {
		t.Fatalf("valid admin key on a blocked IP got %d, want 200", valid.Code)
	}
	if valid.Header().Get("Retry-After") != "" {
		t.Fatal("accepted admin key must not carry Retry-After")
	}
	if got := do("198.51.100.60:9999", "admin_secret_0123456789abcdef01234567"); got.Code != http.StatusOK {
		t.Fatalf("different IP got %d, want 200", got.Code)
	}
	// The successful auth reset the blocked bucket.
	if got := do("203.0.113.50:1236", "bad"); got.Code != http.StatusUnauthorized {
		t.Fatalf("failure after reset got %d, want 401", got.Code)
	}
}

func TestAdmin_PatchDoesNotRewriteConfigFile(t *testing.T) {
	path := writeTempConfig(t, minimalValidConfig())
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", path, cfg, nil, nil, nil)

	body, _ := json.Marshal(map[string]any{"cache": map[string]any{"ttl": "7m", "max_bytes": 4096}})
	req := httptest.NewRequest(http.MethodPatch, "/admin/config", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH got %d body %s", w.Code, w.Body.String())
	}

	// PATCH is in-memory by design: it must not persist env-expanded secrets
	// or fail on a read-only ConfigMap mount.
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("PATCH rewrote the config file; persistence must be opt-in/impossible by default")
	}
}

func TestAdmin_PatchRejectsOutOfRangeLimits(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, nil, nil, nil)
	h := srv.Handler()

	cases := []map[string]any{
		{"cache": map[string]any{"max_bytes": int64(1) << 40}},
		{"cache": map[string]any{"max_size": 2_000_000}},
		{"cache": map[string]any{"ttl": "48h"}},
		{"rate_limit": map[string]any{"requests_per_minute": 2_000_000}},
		{"resilience": map[string]any{"retry": map[string]any{"max_attempts": 99}}},
	}
	for _, patch := range cases {
		body, _ := json.Marshal(patch)
		req := httptest.NewRequest(http.MethodPatch, "/admin/config", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("patch %v got %d, want 400 body %s", patch, w.Code, w.Body.String())
		}
	}
}

func TestAdmin_PatchBodyLimit(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, nil, nil, nil)

	// One byte over the 1 MiB admin body limit.
	body := bytes.Repeat([]byte("a"), (1<<20)+1)
	req := httptest.NewRequest(http.MethodPatch, "/admin/config", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("oversized admin body got %d, want 400", w.Code)
	}
}

// TestAdmin_TrustedProxyKeepsOperatorBucketsSeparate ensures the admin
// throttle uses the same forwarded-client resolution as the data plane.
func TestAdmin_TrustedProxyKeepsOperatorBucketsSeparate(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, nil, nil, nil)
	srv.SetTrustedProxies([]string{"10.0.0.10/32"})
	h := srv.Handler()

	do := func(xff, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
		req.RemoteAddr = "10.0.0.10:4000"
		req.Header.Set("X-Forwarded-For", xff)
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	for i := 0; i < 20; i++ {
		want := http.StatusUnauthorized
		if i == 19 {
			want = http.StatusTooManyRequests
		}
		if got := do("203.0.113.20", "bad"); got.Code != want {
			t.Fatalf("operator A attempt %d got %d, want %d", i, got.Code, want)
		}
	}
	// A valid key from A is accepted even though A's bucket is blocked.
	if got := do("203.0.113.20", "admin_secret_0123456789abcdef01234567"); got.Code != http.StatusOK {
		t.Fatalf("valid admin key from blocked operator A got %d, want 200", got.Code)
	}
	if got := do("203.0.113.21", "admin_secret_0123456789abcdef01234567"); got.Code != http.StatusOK {
		t.Fatalf("operator B behind the same proxy got %d, want 200 (proxy-wide lockout)", got.Code)
	}
	// The valid key reset A's bucket, so the next bad credential is a 401.
	if got := do("203.0.113.20", "bad"); got.Code != http.StatusUnauthorized {
		t.Fatalf("failure after A's valid key got %d, want 401 (reset expected)", got.Code)
	}
}

// TestAdmin_ValidKeyNotThrottledByAnotherOperator is the admin counterpart of
// the data-plane regression: an operator behind the ingress must not inherit
// another operator's lockout when presenting the correct key.
func TestAdmin_ValidKeyNotThrottledByAnotherOperator(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, nil, nil, nil)
	srv.SetTrustedProxies([]string{"10.0.0.0/8"})
	h := srv.Handler()

	do := func(xff, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
		req.RemoteAddr = "10.0.0.5:4000"
		req.Header.Set("X-Forwarded-For", xff)
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	for i := 0; i < 20; i++ {
		want := http.StatusUnauthorized
		if i == 19 {
			want = http.StatusTooManyRequests
		}
		if got := do("203.0.113.30", "bad"); got.Code != want {
			t.Fatalf("operator A attempt %d got %d, want %d", i, got.Code, want)
		}
	}
	if got := do("203.0.113.30", "still-bad"); got.Code != http.StatusTooManyRequests {
		t.Fatalf("blocked operator A got %d, want 429", got.Code)
	}
	if got := do("203.0.113.31", "admin_secret_0123456789abcdef01234567"); got.Code != http.StatusOK {
		t.Fatalf("operator B valid key got %d, want 200", got.Code)
	}
	if got := do("203.0.113.30", "admin_secret_0123456789abcdef01234567"); got.Code != http.StatusOK {
		t.Fatalf("operator A valid key got %d, want 200", got.Code)
	}
	if got := do("203.0.113.30", "bad-again"); got.Code != http.StatusUnauthorized {
		t.Fatalf("failure after a valid key got %d, want 401", got.Code)
	}
}

func TestAdmin_BearerSchemeIsCaseInsensitive(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, nil, nil, nil)
	h := srv.Handler()

	for _, header := range []string{"Bearer admin_secret_0123456789abcdef01234567", "bearer admin_secret_0123456789abcdef01234567", "BEARER admin_secret_0123456789abcdef01234567", "Bearer   admin_secret_0123456789abcdef01234567"} {
		req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
		req.Header.Set("Authorization", header)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("Authorization %q got %d, want 200", header, w.Code)
		}
	}

	// A non-Bearer scheme must not fall back to the secondary header.
	req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Basic admin_secret_0123456789abcdef01234567")
	req.Header.Set("X-Admin-API-Key", "admin_secret_0123456789abcdef01234567")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("Basic scheme with X-Admin-API-Key got %d, want 401", w.Code)
	}
}

func TestAdmin_ResponsesAreNotCacheable(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, nil, nil, nil)
	h := srv.Handler()

	check := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s Cache-Control = %q, want no-store", name, got)
		}
		if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s X-Content-Type-Options = %q, want nosniff", name, got)
		}
	}

	okReq := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	okReq.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	ok := httptest.NewRecorder()
	h.ServeHTTP(ok, okReq)
	check("200", ok)

	denied := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	deniedRec := httptest.NewRecorder()
	h.ServeHTTP(deniedRec, denied)
	check("401", deniedRec)

	reload := httptest.NewRequest(http.MethodPost, "/admin/reload", nil)
	reload.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
	reloadRec := httptest.NewRecorder()
	h.ServeHTTP(reloadRec, reload)
	check("reload", reloadRec)
}

func TestAdmin_IfMatchAcceptsList(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, minimalValidConfig()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	srv := admin.New(slog.New(slog.NewTextHandler(io.Discard, nil)), "admin_secret_0123456789abcdef01234567", "", cfg, nil, nil, nil)
	h := srv.Handler()

	getETag := func() string {
		req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
		req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Header().Get("ETag")
	}
	patch := func(ifMatch string, burst int) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"rate_limit": map[string]any{"burst": burst}})
		req := httptest.NewRequest(http.MethodPatch, "/admin/config", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin_secret_0123456789abcdef01234567")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", ifMatch)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	etag := getETag()
	if got := patch(`"stale", `+etag, 75); got.Code != http.StatusOK {
		t.Fatalf("If-Match list with current tag got %d, want 200 body %s", got.Code, got.Body.String())
	}
	if got := patch(`"stale", "older"`, 76); got.Code != http.StatusConflict {
		t.Fatalf("If-Match list without current tag got %d, want 409", got.Code)
	}
}
