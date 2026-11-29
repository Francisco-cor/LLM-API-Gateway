package config

import (
	"sort"
	"time"

	"gopkg.in/yaml.v3"
)

// providerPreset holds the built-in endpoint wiring for a well-known vendor.
// Presets never carry credentials, model lists or prices: those are operator
// configuration and go stale when embedded in code.
type providerPreset struct {
	Type         string
	BaseURL      string
	AllowPrivate bool
	Auth         ProviderAuthConfig
	Paths        ProviderPathsConfig
	// Query holds query defaults. Azure's api-version is version- and
	// tenant-specific, so it lives in RequiredQuery instead of being guessed.
	Query map[string]string
	// NoModelsPath marks a preset whose API has no model-listing endpoint. The
	// generic /models default must not be filled in, and discovery stays off.
	NoModelsPath bool
	// RequiredQuery lists query parameters the operator must provide because
	// the preset cannot supply a safe value.
	RequiredQuery []string
}

var providerPresets = map[string]providerPreset{
	"openai": {
		Type:    "openai",
		BaseURL: "https://api.openai.com/v1",
		Auth:    ProviderAuthConfig{Type: "bearer", Header: "Authorization", Scheme: "Bearer"},
		Paths:   presetPaths(),
	},
	"anthropic": {
		Type:    "anthropic",
		BaseURL: "https://api.anthropic.com",
		Auth:    ProviderAuthConfig{Type: "header", Header: "x-api-key"},
		Paths:   presetPaths(),
	},
	"gemini": {
		Type:    "gemini",
		BaseURL: "https://generativelanguage.googleapis.com/v1beta",
		Auth:    ProviderAuthConfig{Type: "header", Header: "x-goog-api-key"},
		Paths:   presetPaths(),
	},
	"groq": {
		Type:    "openai-compatible",
		BaseURL: "https://api.groq.com/openai/v1",
		Auth:    ProviderAuthConfig{Type: "bearer", Header: "Authorization", Scheme: "Bearer"},
		Paths:   presetPaths(),
	},
	"deepseek": {
		Type:    "openai-compatible",
		BaseURL: "https://api.deepseek.com/v1",
		Auth:    ProviderAuthConfig{Type: "bearer", Header: "Authorization", Scheme: "Bearer"},
		Paths:   presetPaths(),
	},
	"openrouter": {
		Type:    "openai-compatible",
		BaseURL: "https://openrouter.ai/api/v1",
		Auth:    ProviderAuthConfig{Type: "bearer", Header: "Authorization", Scheme: "Bearer"},
		Paths:   presetPaths(),
	},
	"together": {
		Type:    "openai-compatible",
		BaseURL: "https://api.together.xyz/v1",
		Auth:    ProviderAuthConfig{Type: "bearer", Header: "Authorization", Scheme: "Bearer"},
		Paths:   presetPaths(),
	},
	"fireworks": {
		Type:    "openai-compatible",
		BaseURL: "https://api.fireworks.ai/inference/v1",
		Auth:    ProviderAuthConfig{Type: "bearer", Header: "Authorization", Scheme: "Bearer"},
		Paths:   presetPaths(),
	},
	"mistral": {
		Type:    "openai-compatible",
		BaseURL: "https://api.mistral.ai/v1",
		Auth:    ProviderAuthConfig{Type: "bearer", Header: "Authorization", Scheme: "Bearer"},
		Paths:   presetPaths(),
	},
	"xai": {
		Type:    "openai-compatible",
		BaseURL: "https://api.x.ai/v1",
		Auth:    ProviderAuthConfig{Type: "bearer", Header: "Authorization", Scheme: "Bearer"},
		Paths:   presetPaths(),
	},
	// Local presets are keyless and explicitly allow loopback HTTP. They stay
	// loopback by default; the operator must still opt into another private
	// host with allow_private.
	"ollama": {
		Type:         "openai-compatible",
		BaseURL:      "http://127.0.0.1:11434/v1",
		AllowPrivate: true,
		Auth:         ProviderAuthConfig{Type: "none"},
		Paths:        presetPaths(),
	},
	"vllm": {
		Type:         "openai-compatible",
		BaseURL:      "http://127.0.0.1:8000/v1",
		AllowPrivate: true,
		Auth:         ProviderAuthConfig{Type: "none"},
		Paths:        presetPaths(),
	},
	"lmstudio": {
		Type:         "openai-compatible",
		BaseURL:      "http://127.0.0.1:1234/v1",
		AllowPrivate: true,
		Auth:         ProviderAuthConfig{Type: "none"},
		Paths:        presetPaths(),
	},
	"llamacpp": {
		Type:         "openai-compatible",
		BaseURL:      "http://127.0.0.1:8080/v1",
		AllowPrivate: true,
		Auth:         ProviderAuthConfig{Type: "none"},
		Paths:        presetPaths(),
	},
	// Azure OpenAI is tenant-specific: the resource endpoint and the
	// api-version must come from the operator, and deployments are addressed
	// through the {model} path template.
	"azure": {
		Type: "openai-compatible",
		Auth: ProviderAuthConfig{Type: "header", Header: "api-key"},
		Paths: ProviderPathsConfig{
			Chat:       "/openai/deployments/{model}/chat/completions",
			Embeddings: "/openai/deployments/{model}/embeddings",
		},
		NoModelsPath:  true,
		RequiredQuery: []string{"api-version"},
	},
}

var supportedProviderTypes = []string{"anthropic", "gemini", "openai", "openai-compatible"}

var supportedProviderPresets = func() []string {
	names := make([]string, 0, len(providerPresets))
	for name := range providerPresets {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}()

func presetPaths() ProviderPathsConfig {
	return ProviderPathsConfig{
		Chat:       "/chat/completions",
		Embeddings: "/embeddings",
		Models:     "/models",
	}
}

// providerExplicitFields records which provider fields the operator wrote in
// the YAML source. A scalar's zero value cannot tell "absent" from "explicitly
// empty/false", so this map lets setDefaults honor paths.models: "" (disable
// discovery), paths.health: "" (disable the probe) and allow_private: false.
func providerExplicitFields(data string) map[string]map[string]bool {
	var doc struct {
		Providers map[string]map[string]yaml.Node `yaml:"providers"`
	}
	if err := yaml.Unmarshal([]byte(data), &doc); err != nil {
		return nil
	}
	out := make(map[string]map[string]bool, len(doc.Providers))
	for name, fields := range doc.Providers {
		explicit := make(map[string]bool, 2)
		if _, ok := fields["allow_private"]; ok {
			explicit["allow_private"] = true
		}
		if node, ok := fields["paths"]; ok {
			var paths map[string]yaml.Node
			if err := node.Decode(&paths); err == nil {
				for _, field := range []string{"chat", "embeddings", "models", "health"} {
					if _, ok := paths[field]; ok {
						explicit["paths."+field] = true
					}
				}
			}
		}
		if len(explicit) > 0 {
			out[name] = explicit
		}
	}
	return out
}

// resolveProviderDefaults applies the preset (if any), then fills the generic
// defaults. It runs inside setDefaults, before Validate, so explicit YAML
// values are already present and are never overwritten by a preset.
func resolveProviderDefaults(name string, p ProviderConfig, explicit map[string]bool) ProviderConfig {
	hasExplicit := func(field string) bool {
		return explicit != nil && explicit[field]
	}
	preset, hasPreset := providerPresets[p.Preset]
	if hasPreset {
		if p.Type == "" {
			p.Type = preset.Type
		}
		if p.BaseURL == "" {
			p.BaseURL = preset.BaseURL
		}
		if !p.AllowPrivate && !hasExplicit("allow_private") {
			p.AllowPrivate = preset.AllowPrivate
		}
		if p.Auth.Type == "" {
			p.Auth.Type = preset.Auth.Type
		}
		if p.Auth.Header == "" {
			p.Auth.Header = preset.Auth.Header
		}
		if p.Auth.Scheme == "" {
			p.Auth.Scheme = preset.Auth.Scheme
		}
		if p.Paths.Chat == "" && !hasExplicit("paths.chat") {
			p.Paths.Chat = preset.Paths.Chat
		}
		if p.Paths.Embeddings == "" && !hasExplicit("paths.embeddings") {
			p.Paths.Embeddings = preset.Paths.Embeddings
		}
		if p.Paths.Models == "" && !hasExplicit("paths.models") {
			p.Paths.Models = preset.Paths.Models
		}
		if p.Paths.Health == "" && !hasExplicit("paths.health") {
			p.Paths.Health = preset.Paths.Health
		}
		for key, value := range preset.Query {
			if p.Query == nil {
				p.Query = make(map[string]string, len(preset.Query))
			}
			if _, exists := p.Query[key]; !exists {
				p.Query[key] = value
			}
		}
	}

	// Explicit type > preset > provider key name > openai-compatible.
	if p.Type == "" {
		switch name {
		case "openai", "anthropic", "gemini":
			p.Type = name
		default:
			p.Type = "openai-compatible"
		}
	}

	// Auth defaults. Presets that use a vendor-specific header set it above;
	// every other provider gets Authorization: Bearer.
	if p.Auth.Type == "" {
		p.Auth.Type = "bearer"
	}
	if p.Auth.Type != "none" {
		if p.Auth.Header == "" {
			p.Auth.Header = "Authorization"
		}
		if p.Auth.Type == "bearer" && p.Auth.Scheme == "" {
			p.Auth.Scheme = "Bearer"
		}
	}

	defaults := presetPaths()
	if p.Paths.Chat == "" && !hasExplicit("paths.chat") {
		p.Paths.Chat = defaults.Chat
	}
	if p.Paths.Embeddings == "" && !hasExplicit("paths.embeddings") {
		p.Paths.Embeddings = defaults.Embeddings
	}
	// Azure deliberately disables the model listing endpoint; only presets
	// marked NoModelsPath may leave the models path empty.
	if p.Paths.Models == "" && !hasExplicit("paths.models") && (!hasPreset || !preset.NoModelsPath) {
		p.Paths.Models = defaults.Models
	}
	if p.Paths.Health == "" && !hasExplicit("paths.health") {
		p.Paths.Health = p.Paths.Models
	}
	if p.Discover == nil {
		discover := len(p.Models) == 0 && p.Paths.Models != ""
		p.Discover = &discover
	}
	if p.Timeout == 0 {
		p.Timeout = 30 * time.Second
	}
	return p
}
