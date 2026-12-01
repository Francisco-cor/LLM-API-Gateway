# Providers

The gateway speaks the OpenAI Chat Completions wire format on the client side and
supports four provider kinds:

| `type` | Wire format | Native fields |
|---|---|---|
| `openai` | OpenAI Chat Completions | tools, vision, JSON schema, audio (model-dependent) |
| `anthropic` | Anthropic Messages | tools, vision, native thinking |
| `gemini` | Google Gemini generateContent | tools, vision, JSON object |
| `openai-compatible` | Any OpenAI-compatible endpoint | whatever the backend implements |

Any provider that exposes an OpenAI-compatible `/chat/completions` can be added
**without writing Go code**. The `preset` field fills sensible defaults for common
vendors; explicit YAML always wins.

## Quick start

```yaml
providers:
  groq:
    preset: groq
    api_key: ${GROQ_API_KEY}
    models:
      - llama-3.3-70b-versatile
```

That is the whole configuration. The gateway resolves the preset to
`https://api.groq.com/openai/v1`, bearer auth and the standard paths. Requests to
`llama-3.3-70b-versatile` are routed to Groq; the client keeps using the OpenAI SDK.

## Presets

| Preset | Kind | Base URL | Auth |
|---|---|---|---|
| `openai` | openai | `https://api.openai.com/v1` | `Authorization: Bearer` |
| `anthropic` | anthropic | `https://api.anthropic.com` | `x-api-key` |
| `gemini` | gemini | `https://generativelanguage.googleapis.com/v1beta` | `x-goog-api-key` |
| `groq` | openai-compatible | `https://api.groq.com/openai/v1` | bearer |
| `deepseek` | openai-compatible | `https://api.deepseek.com/v1` | bearer |
| `openrouter` | openai-compatible | `https://openrouter.ai/api/v1` | bearer |
| `together` | openai-compatible | `https://api.together.xyz/v1` | bearer |
| `fireworks` | openai-compatible | `https://api.fireworks.ai/inference/v1` | bearer |
| `mistral` | openai-compatible | `https://api.mistral.ai/v1` | bearer |
| `xai` | openai-compatible | `https://api.x.ai/v1` | bearer |
| `ollama` | openai-compatible | `http://127.0.0.1:11434/v1` | none |
| `vllm` | openai-compatible | `http://127.0.0.1:8000/v1` | none |
| `lmstudio` | openai-compatible | `http://127.0.0.1:1234/v1` | none |
| `llamacpp` | openai-compatible | `http://127.0.0.1:8080/v1` | none |
| `azure` | openai-compatible | requires `base_url` | `api-key` header |

Presets never contain models, prices or credentials. Models go stale quickly and
belong to the operator.

## Local and keyless backends

Ollama, vLLM, LM Studio and llama.cpp usually have no API key. Set `auth.type: none`
or use their preset, which already does:

```yaml
providers:
  ollama:
    preset: ollama
    models:
      - qwen2.5-coder:7b
```

Strict production mode still requires `allow_private: true` for `http`/private
addresses. The presets set it for the loopback defaults; if you point a preset at a
different host, set it explicitly.

## Any OpenAI-compatible endpoint

```yaml
providers:
  corp-gateway:
    type: openai-compatible
    base_url: https://llm.corp.example/v1
    api_key: ${CORP_GATEWAY_KEY}
    timeout: 45s
    stream_idle_timeout: 120s   # gap between SSE bytes; 90s default
    models:
      - corp-chat-large
    auth:
      type: header            # bearer | header | none
      header: X-Api-Key
      scheme: ""              # bearer uses "Bearer" by default
    headers:
      X-Org: platform
    query:
      api-version: "2024-10-21"
    paths:
      chat: /chat/completions
      embeddings: /embeddings
      models: /models
      health: /models         # empty disables the health request
    capabilities:
      default: {tools: true, json_object: true}
```

Resolution rules:

1. `type` explicit, else `preset`, else the provider key name (`openai`,
   `anthropic`, `gemini`), else `openai-compatible`.
2. Auth defaults to `bearer` / `Authorization` / `Bearer`. Use `auth.type: none`
   for a keyless backend.
3. Paths default to `/chat/completions`, `/embeddings` and `/models`; `health`
   defaults to the models path. A path can contain `{model}`, URL-escaped at
   request time.
4. Extra `headers` and `query` parameters are applied to every upstream request.
   The auth header wins on a collision; `Host`, `Content-Length`,
   `Transfer-Encoding` and CR/LF are rejected.
5. `auth.type: none` makes an empty `api_key` valid. Any other auth type with an
   empty/unresolved key leaves the provider disabled (or fails at startup if it is
   in `fallback_chain`).

## Azure OpenAI

Azure uses a deployment name and an `api-version` query parameter:

```yaml
providers:
  azure:
    preset: azure
    base_url: https://corp.openai.azure.com
    api_key: ${AZURE_OPENAI_KEY}
    models:
      - gpt-4o-deploy
    query:
      api-version: "2024-10-21"
```

The preset sets:

- `auth: {type: header, header: api-key}`
- `paths.chat: /openai/deployments/{model}/chat/completions`
- `paths.embeddings: /openai/deployments/{model}/embeddings`
- no model-listing path

Azure does not expose the OpenAI `/models` listing, so keep `models` explicit.

## OpenRouter

OpenRouter accepts optional attribution headers. They are not secrets, so they
stay visible in `/admin/config`:

```yaml
providers:
  openrouter:
    preset: openrouter
    api_key: ${OPENROUTER_API_KEY}
    headers:
      HTTP-Referer: https://your-app.example
      X-Title: your-app
    models:
      - anthropic/claude-sonnet-4
      - openai/gpt-4o
```

## Capabilities

The gateway gates tools, vision, audio, `json_object`, `json_schema` and
embeddings **before** calling a provider, and fallback only chooses models that
preserve the required capabilities. Built-in defaults are conservative for
generic providers (chat + stream), while presets known to support tools and JSON
add those. Override per model or glob:

```yaml
capabilities:
  default: {tools: true, json_object: true, json_schema: true}
  "small-*": {tools: false}
  "text-embedding-*": {chat: false, embeddings: true}
```

Unknown capabilities are not assumed. If a request needs tools and the selected
model is not marked as supporting them, the gateway returns `400
model_capability_mismatch` with the responsible parameter instead of silently
degrading.

## Health and discovery

- `models: []` + a models path enables auto-discovery by default.
- `discover: false` disables it explicitly.
- `paths.health: ""` disables the per-provider health request; the provider is
  reported as healthy if it cannot be checked, which is documented in
  `/health/providers`.
- `/readyz` is 503 when no provider is configured or every checked provider is
  unhealthy.

## Transport hardening

- `timeout` bounds one non-streaming request, including the response body. A
  stream cannot use an overall timeout (long generations are legitimate), so
  `stream_idle_timeout` bounds the gap between SSE bytes instead. Default 90s,
  configurable per provider up to 15m; a stalled upstream surfaces
  `upstream stream idle timeout` and is not retried.
- **Redirects are never followed.** A 301/302/307 from an upstream fails the
  call instead of replaying the request (and its credential header) to an
  address that was never validated.
- **DNS is resolved and validated at dial time.** Every address a hostname
  resolves to must be public unless `allow_private: true`; metadata addresses
  (`169.254.169.254`, `100.100.100.200`, `fd00:ec2::254`) are always rejected.
  The validated literal IP is dialed, so a DNS rebind between validation and
  connection cannot redirect the request. Literal IPs are validated at config
  load.
- **Egress proxies are not used** for provider calls: a proxy would resolve the
  target itself and bypass the dial-time guard. Use network policy for egress.
- TLS verification is the Go default; the dial override does not disable it.

## Fallback, sampling hints and hedge

Fallback does **not** translate OpenAI sampling hints into Anthropic or Gemini
semantics. `seed`, `logprobs`, `n` and penalties are passthroughs whose support
depends on the adapter:

- Anthropic rejects `n>1`, `seed`, non-zero `presence_penalty`/`frequency_penalty`,
  `logprobs` and non-text `response_format` with `400 unsupported_parameter`.
- Gemini rejects `n>1`.
- OpenAI forwards these fields as provided.

When the primary fails and a fallback cannot adapt the request, the gateway keeps
the **primary** provider error: a fallback's translation `400` cannot mask a
primary 429/502/503. This is why a request that works on OpenAI may still fail
over on Anthropic; capability hints and sampling fields need to be accepted by
every candidate in `fallback_chain`.

Hedging is non-streaming only and races the primary against up to two fallbacks
after `resilience.hedge.delay` (300 ms). `resilience.hedge.timeout` (60 s default)
bounds the whole hedged dispatch. Streaming never hedges; a first-chunk timeout is
a provider failure that opens the breaker and tries fallback, and the gateway
returns `504` only when every candidate times out before its first chunk.

## Limitations

- Native Anthropic/Gemini adapters translate the OpenAI pivot; they do not
  implement every OpenAI field. See the per-adapter limitations in the README
  and the translation tests under `internal/translate/`.
- A generic provider is passed through verbatim: the gateway validates the
  capability gate but does not rewrite provider-specific fields.
- Provider configuration is operator input, not tenant input. It is loaded from
  YAML/environment and cannot be changed through the data-plane API.
- SSRF protections combine config-load validation (scheme, literal
  private/loopback/link-local/metadata hosts, unless `allow_private: true`) with
  dial-time resolution/pinning and redirect refusal. A generic provider still
  requires a trusted operator; do not expose provider config to untrusted users.
