# Portico

[![CI](https://github.com/Francisco-cor/portico/actions/workflows/ci.yaml/badge.svg)](https://github.com/Francisco-cor/portico/actions/workflows/ci.yaml)
[![Go 1.26](https://img.shields.io/badge/go-1.26-blue.svg)](go.mod)
[![Version: 1.4.0](https://img.shields.io/badge/version-1.4.0-blue.svg)](VERSION)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

**Portico — one OpenAI-compatible endpoint in front of OpenAI, Anthropic, Gemini and any OpenAI-compatible backend.** Point an OpenAI SDK at the gateway, keep your client code, and get fallback, streaming, rate limits, budgets, caching and observability without adopting a Python proxy stack.

> **Status: `v1.4.0` — production-oriented beta with a generic provider layer, not a finished product.**
> The data plane is solid and tested. Provider, routing and budget configuration still lives in YAML, but an **opt-in Postgres control plane** provides tenant/API-key CRUD, an append-only audit trail, revision-based propagation to every replica and key rotation with an overlap window. An **opt-in usage ledger** records provider-billed events asynchronously, dead-letters anything it cannot write and reconciles against budget counters. This round hardened identity (`internal/tenant`, peer-based limits when auth is off), made the auth throttle unable to lock out a valid credential, added an optional bearer token for `/metrics` and shipped deployment gates in CI. The project is now **Portico**: the old GitHub URL redirects, the Go module is `github.com/Francisco-cor/portico`, and the binary/image/chart are `portico`. Wire-compatible identifiers (`GATEWAY_*` env vars, `gateway_*` metrics, `X-Gateway-*` headers) keep their names on purpose. There is still **no config CRUD, operator UI or invoicing**; the Helm chart ships in `deploy/helm/portico`. The honest gap list and the plan are in **[`docs/ROADMAP.md`](docs/ROADMAP.md)**. If you need a self-service UI or billing today, read [“When this is not for you”](#when-this-is-not-for-you) first.

---

## Why it exists

You have one app and three model vendors. You do not want three SDKs, three retry policies and three dashboards. The gateway gives you:

- **A stable contract** — `POST /v1/chat/completions`, `POST /v1/embeddings`, `GET /v1/models`; OpenAI-shaped requests, responses, errors and SSE.
- **Provider choice without client changes** — route `gpt-*`, `claude-*` and `gemini-*` to their APIs, with alias remapping on fallback.
- **Bring any OpenAI-compatible backend** — Groq, DeepSeek, OpenRouter, Together, Fireworks, Mistral, xAI, Ollama, vLLM, LM Studio, llama.cpp, Azure and custom gateways are added by YAML, not Go code. See [`docs/PROVIDERS.md`](docs/PROVIDERS.md).
- **Resilience as code** — retry with jitter, circuit breaker, hedge for non-streaming calls, fallback before the first SSE chunk.
- **Cost and traffic control** — per-client request/token buckets (local or Redis), monthly token/USD budgets, pricing catalog, exact and opt-in semantic cache.
- **Operability** — health/readiness, Prometheus, OTLP traces, redacted logs, validated hot reload and an admin API that fails closed and rotates its key live.

It is a single Go binary with a small dependency set (see `go.mod`) and no framework.

---

## Quick start (under 2 minutes)

### Docker Compose

```bash
git clone https://github.com/Francisco-cor/portico.git
cd portico

cp .env.example .env
# Edit .env: set at least one of OPENAI_API_KEY / ANTHROPIC_API_KEY / GEMINI_API_KEY.
# Optional: GATEWAY_API_KEY, ADMIN_API_KEY, AUTH_KEY_PEPPER, REDIS_URL.

docker compose up --build -d
docker compose ps
curl -s http://localhost:8080/health | jq
# { "status": "ok", "uptime_seconds": 1.2, "start_time": "...", "ready": true }
```

The default `config.yaml` has `auth.enabled: false`, so the demo below needs no `Authorization` header. The production profile (`config.prod.yaml`, `docker compose --profile prod`) requires `GATEWAY_API_KEY` and `ADMIN_API_KEY`, enables budgets with `require_shared_store: true`, and is meant to run with `GATEWAY_ENV=prod` (strict validation). The K8s manifests already set `GATEWAY_ENV=prod`.

> The process exits with `no providers configured` if no provider key is set. That is intentional: the gateway does not ship a mock mode.

### Docker

```bash
docker build -t portico .
docker run --rm -p 8080:8080 \
  -e OPENAI_API_KEY="$OPENAI_API_KEY" \
  -e ADMIN_API_KEY="$ADMIN_API_KEY" \
  portico
```

### Local Go

```bash
export OPENAI_API_KEY="sk-..."                # or ANTHROPIC_API_KEY / GEMINI_API_KEY
go run ./cmd/portico -config config.dev.yaml   # auth disabled, admin loopback, text logs
# or: make dev                                   # air live-reload if installed, else go run
```

Production-like startup with strict validation (also enforced on every reload):

```bash
GATEWAY_ENV=prod ./portico -config config.prod.yaml
# equivalent: ./portico -strict -config config.prod.yaml
```

`--strict` / `GATEWAY_ENV=prod` additionally require `auth.enabled: true`, an admin key, `admin.allow_insecure: false`, pprof off, no wildcard CORS, `https` provider URLs (unless `allow_private: true`) and a Redis URL for shared limits. Validation errors are printed one per line and the process does not start.

---

## Demo

Use a model that belongs to the provider key you configured. The examples below assume `OPENAI_API_KEY` and the shipped `config.yaml`.

```bash
# Chat
curl -s http://localhost:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "gpt-4o",
    "messages": [{"role":"user","content":"Explain a token bucket in one sentence."}],
    "max_tokens": 64
  }' | jq '{id, object, model, choices: [.choices[] | {finish_reason, content: .message.content}], usage}'

# Streaming SSE
curl -N http://localhost:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"gpt-4o","messages":[{"role":"user","content":"Count to 3"}],"stream":true}'
# data: {"id":"...","object":"chat.completion.chunk",...}
# data: [DONE]          <- only on a complete stream
#
# If the provider dies mid-stream:
# event: error
# data: {"error":{"message":"...","type":"provider_error","code":"stream_truncated"}}
# (and NO [DONE]: [DONE] means success)

# Embeddings
curl -s http://localhost:8080/v1/embeddings \
  -H 'Content-Type: application/json' \
  -d '{"model":"text-embedding-3-small","input":["hello","world"]}' | jq '{object, model, usage, dimensions: (.data[0].embedding | length)}'

# Models and provider health
curl -s http://localhost:8080/v1/models | jq '.data[].id'
curl -s http://localhost:8080/health/providers | jq

# Which provider served the request?
curl -sS -D - -o /dev/null http://localhost:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"max_tokens":8}' \
  | grep -i x-gateway-provider
```

With `auth.enabled: true`, add `-H "Authorization: Bearer $GATEWAY_API_KEY"`. A key must declare at least one allowed scope (`chat:write`, `embeddings:write`, `models:read`, `admin:write`, `resource:<name>`, `*`); the server refuses to start otherwise unless `auth.require_scopes: false` is set explicitly.

Metrics and admin:

```bash
curl -s http://localhost:8080/metrics | grep -E '^gateway_(requests_total|provider_errors_total|circuit_state|stream_ttft_seconds)'

# Admin requires ADMIN_API_KEY when admin.allow_insecure is false.
# GET /admin/config serializes Go field names, and durations as integer nanoseconds.
curl -sS -D - http://127.0.0.1:8081/admin/config \
  -H "Authorization: Bearer $ADMIN_API_KEY" | jq '.Admin.APIKey'
# "***"
# The response carries an ETag; send If-Match on PATCH to avoid lost updates (409 on mismatch).
```

The admin listener binds to `127.0.0.1` by default. In Docker Compose, `config.yaml` therefore keeps the admin API **inside the container** even though the port is published; expose it deliberately with a config that sets `admin.bind_address` and a network/ACL. pprof is not on `:6060`: it is opt-in inside the admin mux (`admin.pprof_enabled: true`) and still requires the admin key.

More runnable clients: [`examples/curl`](examples/curl), [`examples/openai-python`](examples/openai-python), [`examples/openai-node`](examples/openai-node), [`examples/langchain`](examples/langchain), [`examples/postman`](examples/postman).

---

## What is implemented (verified)

| Capability | Status | Notes |
|---|---|---|
| OpenAI chat completions | Yes | Text, multimodal content parts, tools, tool results, `response_format` incl. `json_schema`, audio fields, `stop`, `max_completion_tokens`. `seed`, `logprobs`, `n` and penalties are OpenAI passthroughs: Anthropic rejects `n>1`, `seed`, non-zero penalties, `logprobs` and non-text `response_format` with `400 unsupported_parameter`; Gemini rejects `n>1`. A rejected fallback never masks the primary provider error. Unknown request fields are tolerated and ignored; only the model/messages shape is validated. |
| Tools, streaming, usage | Yes | Provider-native tool contracts; `index` on choices and tool-call deltas; real provider usage in the final SSE chunk when `stream_options.include_usage` is set; rolling 60 s write deadline and a configurable per-provider `stream_idle_timeout` (90 s default); **truncated streams emit `event: error` and no `[DONE]`** |
| Embeddings | Yes (OpenAI, Gemini) | Anthropic has no embeddings API; embeddings have their own budget/retry/cache path |
| Models endpoint | Yes | Configured registry, wildcard/regex matching, optional auto-discovery via upstream `/models` |
| Providers | 3 native + any OpenAI-compatible | `openai`, `anthropic`, `gemini` adapters, plus `type: openai-compatible` with presets for Groq, DeepSeek, OpenRouter, Together, Fireworks, Mistral, xAI, Ollama, vLLM, LM Studio, llama.cpp and Azure. See [`docs/PROVIDERS.md`](docs/PROVIDERS.md) |
| Routing | Yes | Exact, glob, regex, weighted canary, `model_aliases` on fallback, capability-aware selection |
| Resilience | Yes | Retry 3× with jitter, circuit breaker 5 failures → 30 s open → 1 half-open probe, hedge 300 ms for **non-streaming** with a 60 s `resilience.hedge.timeout` budget, fallback before first SSE chunk. A first-chunk timeout settles as a provider failure: it opens the breaker and tries fallback, and the gateway returns 504 only when every candidate expires. Fallback never drops a required capability |
| Rate limiting | Yes | 16-shard token bucket, TTL cleanup; **separate token bucket measured in tokens** (`tokens_per_minute`/`token_burst`), per-tenant/model overrides with isolated buckets, Redis Lua, local fallback on Redis failure; `X-RateLimit-Limit/Remaining/Reset` on successful and 429 responses |
| Budget | Yes | Atomic monthly token/USD reservation with **leases** (TTL + reconciliation), UTC months, versioned per-million pricing catalog, cached-token rates (Anthropic cache reads and cache writes are priced separately), `require_shared_store` fail-closed mode, `insufficient_quota` / `budget_unavailable` |
| Usage ledger (opt-in) | Yes | Append-only `usage_events` in Postgres 15+: async bounded writer, idempotent inserts by `event_id` (migration 0003 removes the global `(tenant, Idempotency-Key)` unique, so two billable requests may share a key), startup migrations under an advisory lock, queue/write metrics. Events that cannot be written are dead-lettered to the log (`event_id`, tenant, provider, model, tokens, cost; never prompts) and counted; replay is documented in RUNBOOK §4.13. Periodic ledger↔budget reconciliation exports drift ratios and ships a Prometheus alert. Never blocks the request and is not read in the hot path |
| Cache | Yes | Exact LRU or Redis, byte budget (`max_bytes`), TTL cap (`max_ttl`; `0` disables the cap, as does `SetCacheMaxTTL(0)`), `X-Cache-Skip` / `X-Cache-TTL`, **single-flight** for concurrent chat misses, semantic cache with one embedding per request, real Redis stats. Streams are never cached and there is no runtime memory fallback if Redis dies |
| Admin | Yes | Redacted config, validated reload, provider list, hot knobs, live key rotation, `ETag`/`If-Match`, audit records, `SIGHUP`, 1 s file watcher with retry/backoff |
| Health | Yes | `/health`, `/health/providers`, `/livez`, `/readyz` with drain semantics and cached provider checks; readiness survives client disconnects |
| Observability | Yes | 23 `gateway_*` metric families (incl. stream TTFT/duration, ledger and control-plane state), OTLP/gRPC traces, `slog` with `request_id`/tenant/provider/latency; `/metrics` is public by default and optionally requires `Authorization: Bearer` when `server.metrics_token` is set |
| Auth | Yes | Static tenant keys and Postgres control-plane keys, mandatory scopes (fail-closed), expiry, HMAC-SHA256 pepper (`auth.key_pepper` / `AUTH_KEY_PEPPER`), 32-char minimum in production, per-IP 401 throttle that validates the credential first (a valid key is never throttled for another client's failures), `server.trusted_proxies` for client-IP resolution, admin bound to loopback by default in K8s/Helm |
| Idempotency | Yes | `Idempotency-Key` on non-streaming chat/embeddings; successful responses replayed, `409` on key reuse or in-flight duplicate; bounded local store, shared through Redis when configured |
| Conformance | Yes | Official `openai` Python and Node SDKs against the real gateway + fake upstream: chat, streaming usage, tools, embeddings, models, 404 mapping, idempotency (`make conformance`) |
| HTTP hardening | Yes | **8 MiB** request cap (vision/audio), 8 MiB upstream cap, trailing-JSON rejection, CORS allowlist, `nosniff`/`DENY`/`no-referrer`; config and admin stay strict on unknown fields |
| Deployment | Helm + manifests | Dockerfile (non-root, read-only root FS) with base images pinned by digest, production Helm chart (`deploy/helm/portico`) with probes/HPA/PDB/ServiceMonitor/PrometheusRule/NetworkPolicy/ServiceAccount, raw K8s manifests as an example, Grafana dashboard and Prometheus alerts, **`make deploy-validate`** (helm/kubeconform/promtool/compose/actionlint/shellcheck), CI with a real Postgres, multi-arch image, SBOM and cosign signing on tag. **No Terraform** |
| Control plane (opt-in) | Yes | Postgres tenants/API keys with admin CRUD, SHA-256 key hashes, atomic rotation with configurable overlap, an audit trail and a revision counter replicas poll (`control_plane.reload_interval`, default 5s) for key creation/revocation without restart. Rotation refuses an already expired source key. YAML remains the source for providers/routing; static keys merge with DB keys |
| Persistence / tenancy / billing | **Partial** | Opt-in Postgres control plane (tenants/keys) and append-only usage ledger with dead-letter and reconciliation; no provider/route config CRUD, operator UI or invoicing. See roadmap |

Not implemented: provider/route config CRUD and versioning, an operator UI, `/v1/responses`, audio transcription, files/batches, Realtime, fine-tuning, prompt guardrails, PII redaction, native Bedrock/Vertex and invoicing. Azure OpenAI works today through the generic provider preset.

---

## Architecture

```mermaid
flowchart LR
    SDK[OpenAI SDK / curl] -->|Bearer tenant key| GW[Gateway :8080]
    GW --> AUTH[Auth + scopes]
    AUTH --> LIM[Request bucket + token bucket]
    LIM --> BUDGET{Budget lease}
    BUDGET --> CACHE{Exact cache?}
    CACHE -->|hit| OUT[Response + X-Cache]
    CACHE -->|miss, single-flight| ROUTER[Model registry: exact/glob/weighted/alias]
    ROUTER --> RES[Retry + circuit + hedge]
    RES --> OAI[OpenAI]
    RES --> ANT[Anthropic]
    RES --> GEM[Gemini]
    OAI & ANT & GEM --> TR[Translate to OpenAI shape]
    TR --> SSE[SSE or JSON]
    SSE --> OUT
    OUT --> METRICS["/metrics + OTLP"]
    ADMIN["Admin :8081<br/>ETag · audit · pprof opt-in"] -.-> ROUTER
    ADMIN -.-> LIM
```

- Canonical format is OpenAI (`internal/types`); Anthropic/Gemini translation lives in `internal/translate`.
- The registry resolves exact → weighted exact → weighted pattern → pattern; wildcard patterns are glob-to-regex.
- The data plane holds state in memory plus Redis. Postgres is optional: the control plane serves tenant/key CRUD and replicas poll a revision counter; the usage ledger writes asynchronously. Postgres is never read in the request path.
- Full C4, component map, sequence diagram and corrected operational caveats: [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md). Decisions: [`docs/adr`](docs/adr).

### Helm

```bash
helm install portico ./deploy/helm/portico \
  --namespace portico --create-namespace \
  --set existingSecret=portico-secrets
```

The chart mounts the config as a ConfigMap, keeps the admin Service internal by
default and makes ServiceMonitor/NetworkPolicy/HPA opt-in. See
[`deploy/helm/portico/values.yaml`](deploy/helm/portico/values.yaml)
for every value and [`docs/RUNBOOK.md`](docs/RUNBOOK.md) for upgrade/rollback.

---

## Configuration

Config is YAML with `${ENV}` expansion and strict unknown-field rejection at the control plane. Provider keys may be empty (provider disabled); the process requires at least one enabled provider. A `${VAR}` left unresolved is treated as missing rather than as a literal secret.

| Key | Meaning |
|---|---|
| `server.port`, `server.read_timeout`, `server.write_timeout` | Listen port and HTTP timeouts (`8080`, `30s`, `60s`). `ReadHeaderTimeout` is 5 s, `IdleTimeout` 120 s. Bind/port require a restart to change. |
| `server.trusted_proxies` | CIDRs (or IPs) of ingress/load-balancer peers allowed to set the client IP from `X-Forwarded-For`. Untrusted peers are keyed by their TCP address, so a spoofed header cannot mint a rate-limit or auth-throttle bucket. Hot-reloadable |
| `server.metrics_token` | 16–512 characters, no whitespace (prefer `metrics_token: ${METRICS_TOKEN}`). When set, `GET /metrics` requires `Authorization: Bearer <token>`; `GET /admin/config` redacts it as `***`. Restart-only |
| `providers.<name>.api_key` | Expanded from `${ENV}` at load. Empty/unexpanded disables the provider. |
| `providers.<name>.base_url` | Upstream base URL. Strict mode requires `https` and rejects metadata/private/loopback hosts unless `allow_private: true` (for a trusted local Ollama/vLLM). |
| `providers.<name>.allow_private` | Opt-in for `http` and private addresses in strict mode. Metadata endpoints remain blocked. |
| `providers.<name>.timeout` | Per-provider HTTP client timeout (non-streaming, including the body). |
| `providers.<name>.stream_idle_timeout` | Gap between upstream SSE bytes before the stream is failed (90 s default, max 15 m). Independent from `timeout`, which cannot cover streams. |
| `providers.<name>.models` | Exact names, globs (`gpt-4*`), regex, or `[]` for auto-discovery. |
| `providers.<name>.capabilities` | Per-model capability overrides keyed by model name, glob, or `default`. Fields: `chat`, `stream`, `tools`, `parallel_tools`, `vision`, `audio`, `json_object`, `json_schema`, `embeddings`, `context_window`, `max_output`. Missing fields inherit provider-kind defaults. |
| `fallback_chain` | Ordered providers to try on retryable 429/5xx. |
| `model_aliases` | Model remap when falling back, e.g. `gpt-4o: [claude-sonnet-4-6]`. |
| `routing.weighted` | Canary/blue-green weights per model. |
| `resilience.retry/circuit/hedge` | `max_attempts`, `base_delay`, `max_delay`; `failure_threshold`, `open_timeout`; `hedge.enabled/delay/timeout` (`timeout` defaults to 60 s and bounds the whole hedged dispatch). |
| `rate_limit.*` | `enabled`, `requests_per_minute`, `burst`, `redis_url`, `token_aware`, `tokens_per_minute`, `token_burst`, `overrides`. Token limits are in **tokens**, not requests. |
| `rate_limit.overrides[]` | `tenant`, `model_pattern`, `rpm`, `burst`; most specific rule wins and each matched override gets an isolated bucket. |
| `rate_limit.budget.*` | `enabled`, `monthly_tokens`, `monthly_usd`, `cost_per_token_usd`, `require_shared_store`, `reservation_ttl`, `pricing.catalog`. |
| `rate_limit.budget.pricing.catalog[]` | Rates **per 1M tokens**: input, output, embedding, optional `cache_read_*`/`cache_write_*`. Wildcards allowed. |
| `cache.*` | `enabled`, `ttl`, `max_size`, `max_bytes`, `max_ttl`, `semantic_enabled`, `semantic_threshold`, `semantic_embedding_model`, `semantic_top_k`, `semantic_max_entries`. |
| `idempotency.*` | `enabled`, `ttl`, `max_entries`, `max_bytes`, `entry_max_bytes`, `wait_timeout`, `lock_ttl`. Stores successful non-streaming chat/embeddings responses by `Idempotency-Key`; Redis shares them across replicas when configured. |
| `ledger.*` | `enabled`, `postgres_url`, `queue_size`, `batch_size`, `flush_interval`, `write_timeout`, `max_attempts`, `retry_delay`, `reconcile_interval`, `reconcile_threshold`, `disable_reconciliation`. Append-only usage ledger; startup runs embedded migrations. Unwritable events are dead-lettered and counted, not silently discarded. Ingestion is idempotent by `event_id` only (no dedupe by `Idempotency-Key` since migration 0003). Reconciliation compares the current UTC month against budget counters and exports drift metrics. Changing this section requires a restart. |
| `control_plane.*` | `enabled`, `postgres_url`, `reload_interval` (250ms–5m, default 5s). Postgres tenants/API keys with admin CRUD and revision-based propagation. Requires `auth.enabled: true`; static `auth.keys` still work for bootstrap/break-glass. Changing this section requires a restart. |
| `health.*` | `readiness_cache_ttl`, `check_timeout`, `provider_timeout`, `skip_expensive_checks`. |
| `auth.enabled/keys` | Static keys with `tenant`, mandatory `scopes`, `expires_at`. |
| `auth.require_scopes` | Defaults to `true`. Set `false` only for a deliberate deny-all key. |
| `auth.key_pepper` | HMAC-SHA256 pepper for stored key hashes. Prefer `AUTH_KEY_PEPPER`. Changing it invalidates old hashes (keys are re-hashed on reload). |
| `admin.port`, `admin.bind_address`, `admin.api_key`, `admin.allow_insecure`, `admin.pprof_enabled` | Admin listener. Defaults: `8081`, `127.0.0.1`, fail closed, pprof off. The key rotates on reload; bind/port/pprof need a restart. |
| `cors.allowed_origins` | CORS allowlist; empty disables CORS. Reloadable. |
| `logging.level`, `logging.format` | `debug/info/warn/error`, `json/text`. Level is reloadable; format requires a restart. |

Environment variables:

| Variable | Required | Purpose |
|---|---|---|
| `OPENAI_API_KEY` | one provider | OpenAI key |
| `ANTHROPIC_API_KEY` | one provider | Anthropic key |
| `GEMINI_API_KEY` | one provider | Gemini key |
| `GATEWAY_API_KEY` | if `auth.enabled` | Tenant key in the production profile |
| `ADMIN_API_KEY` | production | Admin auth; empty + `allow_insecure: false` refuses to start |
| `AUTH_KEY_PEPPER` | recommended | HMAC pepper for tenant-key hashes (equivalent to `auth.key_pepper`) |
| `METRICS_TOKEN` | optional | Bearer token for `/metrics` when referenced as `server.metrics_token: ${METRICS_TOKEN}` |
| `REDIS_URL` | optional / strict with limits | Distributed rate limit, budget, cache |
| `LEDGER_POSTGRES_URL` | optional | Append-only usage ledger database (Postgres 15+) |
| `CONTROL_PLANE_POSTGRES_URL` | optional | Tenant/API-key control plane database (can be the same Postgres) |
| `GATEWAY_ENV` | optional | `prod` enables the same strict validation as `--strict` |
| `GATEWAY_REPLICAS` | optional | Replica count used only to warn when a budget runs without a shared store |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | optional | OTLP/gRPC collector (`host:port`, `http://`, `https://`) |
| `OTEL_TRACES_EXPORTER` | optional | `none` disables export but keeps local trace IDs |

Two profiles ship in the repo: `config.dev.yaml` (no auth, debug logs, loopback admin) and `config.prod.yaml` (auth, budget, `0.0.0.0` admin bind, pprof off). Kubernetes uses `deploy/k8s/configmap.yaml`.

Capability metadata is optional but recommended when you rely on fallback:

```yaml
providers:
  openai:
    capabilities:
      default: {vision: true, tools: true, json_schema: true}
      "gpt-4o-mini": {vision: false}
      "o1-*": {tools: false, json_schema: false}
      "text-embedding-*": {chat: false, embeddings: true}
  anthropic:
    capabilities:
      default: {json_schema: false, json_object: false}
  gemini:
    capabilities:
      "gemini-2.5-flash": {json_schema: false}
```

Built-in defaults already mark embedding and audio-only models as non-chat and reflect adapter behaviour (Anthropic has no JSON mode, Gemini supports `json_object` but not arbitrary JSON Schema). Overrides win; exact keys and longer globs are applied after broader ones. `GET /admin/providers` returns the effective set per model.

### Strict mode

`--strict` or `GATEWAY_ENV=prod` adds a second validation pass at startup **and on every hot reload**:

- `auth.enabled` must be true and every key must be ≥ 32 characters with at least one scope.
- `admin.api_key` must be set, `admin.allow_insecure` must be false and `admin.pprof_enabled` must be false.
- CORS must not contain `*`.
- Placeholder provider keys are not allowed for providers in `fallback_chain`.
- Provider `base_url` must be `https`, must not point at `/localhost`, private, loopback, link-local or cloud metadata addresses; `allow_private: true` relaxes the scheme/private-address rule for a trusted local backend. At dial time every DNS answer is validated and a pinned literal IP is used, redirects are refused, and metadata addresses stay blocked even with `allow_private: true`.
- Rate limiting and budgets require `REDIS_URL`; a budget also requires `rate_limit.budget.require_shared_store: true`.

---

## Operations

| Endpoint | Behavior |
|---|---|
| `GET /health`, `/livez` | 200 while the process is alive; `ready` flips false during drain |
| `GET /readyz` | 503 when draining or zero healthy providers; provider result cached |
| `GET /health/providers` | 200 + per-provider map; `overall: degraded` when any status is not `healthy` (including `skipped`) |
| `GET /metrics` | Prometheus exposition; public unless `server.metrics_token` is set, in which case a Bearer token is required |
| `GET /admin/config` | Redacted config + `ETag` |
| `POST /admin/reload` | Re-read the config file; validation failure → 400 with old config active |
| `PATCH /admin/config` | Hot knobs exposed by the admin API (rate limit, cache, health, resilience, routing, logging); send `If-Match` to get 409 instead of overwriting a concurrent change. Changes are **in-memory only**; edit the YAML file and reload to persist them (this avoids writing resolved secrets to disk and works with a read-only ConfigMap). auth/CORS/providers are changed by editing the file and reloading. |
| `GET /admin/providers` | Provider list with effective per-model capabilities |
| `GET/POST /admin/tenants`, `GET/PATCH /admin/tenants/{slug}` | Tenant CRUD when `control_plane.enabled`; the slug is the tenant identity used by keys, budget and ledger |
| `GET/POST /admin/tenants/{slug}/keys`, `DELETE .../keys/{id}`, `POST .../keys/{id}/rotate?overlap=5m` | API-key lifecycle. Plaintext is returned only on create/rotate; the DB stores a SHA-256 hash and prefix. Rotation accepts an optional overlap (≤24h) during which the old key remains valid. Changes bump the revision and propagate to replicas |
| `GET /debug/pprof/*` | Only when `admin.pprof_enabled: true`, under the admin mux and admin auth |

The Postgres control plane is opt-in with `control_plane.enabled` and requires `auth.enabled: true`. It adds `/admin/tenants` and `/admin/tenants/{slug}/keys`; the data plane loads the active key snapshot at startup and polls `control_plane_state.revision`. A mutation refreshes the local snapshot immediately and other replicas converge within `control_plane.reload_interval`. If Postgres is unreachable at startup the process fails closed; if it fails later, the last snapshot keeps working and the poll logs warnings. Postgres is never queried in the request path.

The usage ledger is opt-in with `ledger.enabled`. It is not on the request path: `gateway_ledger_events_total{result}` and `gateway_ledger_queue_depth` expose queue health, and a full queue dead-letters the event to the log instead of blocking a completion. When the budget is enabled, a periodic reconciliation compares the ledger with budget counters for the UTC month and exports `gateway_ledger_reconciliation_drift_ratio{tenant}`; `LedgerBudgetDrift` alerts above 0.5%. `LedgerDeadLetters` fires on any dead-letter in 5 minutes; the replay procedure is in RUNBOOK §4.13. Migration 0003 removed the global `(tenant, Idempotency-Key)` unique, so ingestion idempotency is `event_id` only and two requests reusing an Idempotency-Key produce two rows. Run its migrations by starting the gateway against the database; `usage_events` is append-only. Ledger settings require a restart.

With `server.metrics_token` set, `GET /metrics` requires `Authorization: Bearer <token>` (compared as SHA-256 in constant time); `/livez`, `/readyz` and `/health*` stay public for probes. The token is redacted in `/admin/config`.

Hot reload covers providers, fallback, aliases, weights, capability overrides, limits, token limits, overrides, budget, pricing, cache, idempotency policy, auth (including `auth.enabled` and the pepper), CORS, `logging.level`, `server.trusted_proxies`, the admin API key, health options and resilience. `PATCH /admin/config` exposes the subset listed above; auth, CORS and providers require a file reload (`SIGHUP`/`POST /admin/reload`). It does **not** cover `server.port`, `server.read_timeout`/`write_timeout`, `server.metrics_token`, `admin.port`, `admin.bind_address`, `admin.pprof_enabled`, `ledger.*`, `control_plane.*` or `logging.format`; those require a restart and a reload that tries to change them is applied partially and reported as deferred warnings (format only logs a warning and keeps the current handler). The file watcher retries a failed apply with backoff; a Redis outage does not block the rest of the reload.

Runbooks for Redis outage, usage-ledger lag/dead-letters, provider 429/5xx, open circuits, exhausted budget, truncated streams, strict mode, admin key rotation, ETag conflicts, scopes and profiling: [`docs/RUNBOOK.md`](docs/RUNBOOK.md). The alert rules shipped in [`deploy/prometheus/rules/portico.yaml`](deploy/prometheus/rules/portico.yaml) are documented there; SLOs are still proposed and not measured yet.

---

## Benchmarks

Microbenchmarks exist for the limiter, the in-memory cache and the cache-key builder. They measure those components, **not gateway throughput**, and the repository still has no committed end-to-end load test.

Last measured locally on **2026-11-13**, commit `f8663d0`, inside `golang:1.24-alpine` (Go 1.24) on an **AMD Ryzen 5 3600X (12 threads)**, `go test ./tests -run '^$' -bench=. -benchmem -count=3`:

| Benchmark | Range over 3 runs | Allocations |
|---|---|---|
| `BenchmarkLimiter_Allow` | 254–424 ns/op | 3 allocs/op |
| `BenchmarkLimiter_Allow_Sharded` | 334–353 ns/op | 3 allocs/op |
| `BenchmarkLimiter_AllowN_Token` | 232–306 ns/op | 3 allocs/op |
| `BenchmarkBuildKey` | 2.15–2.61 µs/op | 7 allocs/op |
| `BenchmarkCache_Get_Hit` | 98–113 ns/op | 1 alloc/op |
| `BenchmarkCache_Get_Miss` | 16.4–17.1 ns/op | 0 allocs/op |

Treat these as a local reference, not a capacity claim. The exact command, hardware fields and caveats are in [`BENCH.md`](BENCH.md).

```bash
go test ./tests -run '^$' -bench=. -benchmem -count=3
go test ./tests -run '^$' -bench='Benchmark(Limiter|Cache|BuildKey)' -benchmem -count=5 -benchtime=2s
```

---

## Tests

```bash
go test ./... -race -cover
go test ./tests/contract -run TestContract -v
REDIS_URL=redis://127.0.0.1:6379/0 REQUIRE_REDIS=1 \
  LEDGER_POSTGRES_URL='postgres://gateway:gateway@127.0.0.1:5432/gateway?sslmode=disable' \
  REQUIRE_POSTGRES=1 go test -tags=integration ./... -count=1
go vet ./...
make deploy-validate
make bench
make vulncheck
```

The contract suite runs against `httptest`-backed providers with no external network: response shape, SSE `[DONE]` and truncated-stream errors, the 400/404/413/429/502/503/504 mapping, unknown-model 404, tolerant unknown fields, validation and `Retry-After`. The integration suite is opt-in with `-tags=integration`; `REQUIRE_REDIS=1`/`REQUIRE_POSTGRES=1` turn an unreachable datastore into a failure instead of a skip (0 SKIPs in this round).

CI runs tests with `-race`, measures module coverage with `-coverpkg=<module>/...`, enforces a **65 % floor**, runs golangci-lint v2, govulncheck and the Redis+Postgres integration job (`REQUIRE_REDIS=1`, `REQUIRE_POSTGRES=1`), validates deployment assets with `make deploy-validate`, checks `go.mod`/`go.sum` are tidy and builds the image. This round measured **67.8 %** (`go test ./... -race -coverpkg=github.com/Francisco-cor/portico/...`, 2026-12-01, `main` @ `e469ffb`, Go 1.26 in Docker). The pattern is module-qualified because a relative `./...` also instruments the standard library on current Go. Coverage is a floor, not a quality claim.

---

## Comparison (honest)

| | Portico `v1.4.0` | LiteLLM Proxy | Portkey / hosted gateways |
|---|---|---|---|
| Language / deploy | Go single binary + Redis | Python; Postgres/Redis; container | Hosted/self-hosted hybrid |
| OpenAI compatibility | Chat, embeddings, models, SSE, tools, `json_schema` passthrough | Broad, many endpoints | Broad |
| Providers | 3 native + any OpenAI-compatible endpoint (presets included) | Many | Many |
| Control plane | YAML for providers/routing + Postgres tenant/key CRUD, audit, ledger and ledger↔budget reconciliation; **no provider/route config CRUD or UI** | DB-backed virtual keys, budgets, UI | Managed control plane, guardrails, analytics |
| Multi-tenant billing | Monthly counters + append-only usage ledger + reconciliation; **no invoicing** | Yes | Yes |
| Cache | Exact + opt-in semantic, single-flight | Exact + semantic + Redis | Yes |
| Resilience | Retry, circuit, hedge (non-stream, 60 s budget), fallback, first-chunk fallback | Retry/fallback/routing | Retry/fallback/routing |
| Observability | Prometheus (23 families) + OTLP + structured logs + dashboards/alerts | Prometheus/OTEL + integrations | Hosted analytics |
| Ops packaging | Docker + Helm chart + Compose (dashboards/alerts included, `make deploy-validate`) | Helm/compose | SaaS or Helm |
| Best fit | Go teams that want a small, inspectable data plane and can keep providers/routing in YAML | Teams that want batteries-included tenancy today | Teams that want a vendor-managed platform |

Choose this if you value a small Go codebase you can read end to end, want to own the routing/resilience logic, and can keep provider/route configuration in YAML while the remaining quotas, config CRUD and UI work lands (roadmap). Do not choose it if you need provider/route CRUD, an operator UI, SSO, invoicing, 20+ native providers or compliance features this week.

### When this is not for you

- You need **an operator UI, invoices or SSO** — tenant/key CRUD is API-only, the ledger records events and reconciles against budget counters, but there is no billing UI or invoicing.
- You handle **regulated PII** — no classification/redaction, cache stores response bodies unencrypted.
- You need **native Bedrock/Vertex** — not implemented; any OpenAI-compatible endpoint (including Azure) works today.
- You need **active-active multi-region** — state is local + optional Redis; no global control plane.
- You cannot run Redis but need **global** rate limits across replicas — the local fallback multiplies limits. Strict mode refuses this configuration.
- You need **provider/route config CRUD or config versioning** — those still live in YAML; tenant/key CRUD, audit and revocation propagation are shipped.

The plan to close these gaps, with acceptance criteria and effort, is in **[`docs/ROADMAP.md`](docs/ROADMAP.md)**.

---

## Providers

The gateway ships native OpenAI, Anthropic and Gemini adapters, plus a generic
OpenAI-compatible adapter for everything else. Adding a provider is configuration:

```yaml
providers:
  groq:
    preset: groq
    api_key: ${GROQ_API_KEY}
    models: [llama-3.3-70b-versatile]

  ollama:
    preset: ollama
    models: [qwen2.5-coder:7b]
```

Use `type: openai-compatible` with `base_url`, `auth`, `headers`, `query` and
`paths` for a custom endpoint; `preset: azure` handles deployment paths,
`api-key` auth and `api-version`. Full field reference, presets and limitations:
[`docs/PROVIDERS.md`](docs/PROVIDERS.md).

---

## Contributing, security, license

- Setup, make targets, PR criteria and how to add a provider: [`CONTRIBUTING.md`](CONTRIBUTING.md).
- How decisions are made: [`GOVERNANCE.md`](GOVERNANCE.md); support: [`SUPPORT.md`](SUPPORT.md).
- Community standards: [`CODE_OF_CONDUCT.md`](CODE_OF_CONDUCT.md).
- Report vulnerabilities via **GitHub private security advisory**; details and threat model: [`SECURITY.md`](SECURITY.md).
- Changelog: [`CHANGELOG.md`](CHANGELOG.md). Version: `VERSION`.
- MIT — see [`LICENSE`](LICENSE).
