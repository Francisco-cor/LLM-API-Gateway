# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [v1.4.0] - 2026-12-01

### Changed

- **Project renamed to Portico.** The repository is now
  `github.com/Francisco-cor/portico`, the Go module is
  `github.com/Francisco-cor/portico`, the binary and entrypoint are `portico`
  (`cmd/portico`), the container image is
  `ghcr.io/francisco-cor/portico`, and the Helm chart lives in
  `deploy/helm/portico`. The old GitHub URL redirects; the module path change is
  a pre-2.0 breaking import path.
- **Deployment identifiers follow the product name:** Compose services
  `portico`/`portico-prod`, Kubernetes namespace `portico`, resource names
  `portico-*`, namespace label `portico.io/role`, Grafana dashboard
  `portico.json`, Prometheus rules file `deploy/prometheus/rules/portico.yaml`
  and job labels `portico`/`portico-prod`. The rules still accept legacy
  `gateway`/`gateway-prod`/`llm-api-gateway` job labels so an existing install
  keeps alerting during migration.
- **Compatibility kept on purpose:** `GATEWAY_*` environment variables,
  `gateway_*` Prometheus metrics, `gateway:*` recording rules, `X-Gateway-*`
  headers, the `gateway` job label in older installs, the config schema, HTTP
  routes and error codes are unchanged. They describe the data-plane role, not
  the product name, and renaming them would break running deployments and
  dashboards. The chart value `gatewayEnv` is now `porticoEnv`; the environment
  variable it sets is still `GATEWAY_ENV`.
- **Version:** `v1.4.0`; OpenAPI `1.4.0`.

## [v1.3.0] - 2026-12-01

### Added

- **Postgres control plane (opt-in):** tenants and API keys with admin CRUD
  (`/admin/tenants`, `/admin/tenants/{slug}/keys`), SHA-256 key hashes,
  plaintext returned only on create/rotate, a persistent `audit_log`, and a
  `control_plane_state.revision` counter that every replica polls. A mutation
  refreshes the local auth snapshot immediately; other replicas converge within
  `control_plane.reload_interval` (default 5s), so revocation no longer needs a
  restart. Static YAML keys still merge for bootstrap/break-glass.
- **API-key rotation overlap:** `POST /admin/tenants/{slug}/keys/{id}/rotate?overlap=5m`
  keeps the old key valid until `now + overlap` (max 24h) while the replacement
  is issued; without `overlap` the old key is revoked immediately. The
  `previous_key_retires_at` field exposes the cutoff. Rotating an already
  expired source key is rejected with `400` instead of issuing a dead key.
- **Usage ledger (opt-in):** append-only `usage_events` in Postgres 15+ with a
  bounded asynchronous writer, idempotent inserts by `event_id`, embedded
  migrations applied at startup under an advisory lock, and queue/write metrics.
  It records provider-billed chat, stream and embeddings calls plus zero-cost
  cache hits, never blocks a request, and is never read in the hot path. A
  periodic reconciliation compares the current UTC month with budget counters
  and exports drift USD/token/ratio metrics; the chart rules alert on sustained
  drift. Configure with `ledger.*`; see `docs/RUNBOOK.md` §4.13, §4.14 and §4.15.
- **Ledger dead-letter and replay:** events that cannot be written (queue full,
  exhausted batch retries or shutdown) produce one bounded
  `usage ledger event dead-lettered` line with `event_id`, tenant, provider,
  model, tokens, cost and status, increment
  `gateway_ledger_events_total{result="deadletter"}` and trigger the new
  `LedgerDeadLetters` alert. The line never contains prompts; RUNBOOK §4.13
  documents the idempotent replay.
- **Authenticated tenant context (`internal/tenant`):** the tenant comes from
  the validated credential, `X-Tenant-ID` is only a log mirror, and with auth
  off every request uses the single `anonymous` identity. Budget, ledger,
  idempotency, cache scoping and logs all read the context instead of trusting
  client headers.
- **`server.trusted_proxies`:** CIDR/IP allowlist for ingress and load
  balancers; only trusted peers can set the client IP from `X-Forwarded-For`,
  and the credential throttle/admin limiter use the same rule.
- **`resilience.hedge.timeout`:** a request-scale budget for the whole hedged
  dispatch (60s default, validated), replacing the old
  `retry.max_delay*2+5s` derivation that killed normal completions.
- **`X-RateLimit-Limit`, `X-RateLimit-Remaining` and `X-RateLimit-Reset`** are
  emitted on successful and rejected responses that pass through the request
  limiter. The limit now reports the configured global RPM instead of `0`, and
  `Retry-After` is rounded up consistently.
- **Gemini tool-schema sanitizer:** projects OpenAI JSON Schema onto Gemini's
  supported subset (`$ref`/`$defs` inlining, `oneOf`→`anyOf`, `const`→`enum`,
  array types with `null`→`nullable`, `allOf` merge, unsupported keywords
  dropped, required fields filtered) and returns an actionable 400 for external
  or recursive refs and invalid function names. It always returns a deep copy,
  so the shared request is never mutated.
- **Configurable stream idle timeout:** `providers.*.stream_idle_timeout`
  (default 90s, max 15m) bounds the gap between upstream SSE bytes per provider.
- **SSRF hardening:** provider DNS is resolved and validated at dial time, a
  pinned literal IP is dialed, metadata addresses are always blocked, and
  upstream redirects are refused instead of replaying the request.
- **Postgres integration test:** covers migrations, ledger writes and
  idempotency; opt-in with `LEDGER_POSTGRES_URL`/`REQUIRE_POSTGRES=1` and run in
  CI against a real `postgres:16` service.
- **Optional `/metrics` authentication:** `server.metrics_token` (16–512 chars,
  redacted in admin) requires `Authorization: Bearer` and compares SHA-256 in
  constant time. Health probes stay public; Prometheus `bearer_token_file` and
  the chart's ServiceMonitor `authorization` are documented.
- **Deployment gates:** `make deploy-validate` (helm lint/template,
  kubeconform, promtool, compose dev+prod, actionlint, shellcheck) and a CI job
  that runs it; a real `postgres:16` service for integration tests with
  `REQUIRE_POSTGRES=1`; a `go mod tidy` gate.
- **Helm observability:** the chart renders the Prometheus rules as a
  `PrometheusRule` (`prometheusRule.enabled`) and pins `job="gateway"` on the
  ServiceMonitor via `jobLabel`/relabeling, so the shipped alerts actually fire.
- **Supply chain:** Docker base images pinned by digest and a Dependabot
  `docker` ecosystem entry.

### Changed

- `auth.enabled` may now have zero `auth.keys` when `control_plane.enabled` is
  true; the database is the key source. Strict mode still requires auth and a
  control-plane URL valid for Postgres.
- Rate limiting keys unauthenticated traffic by peer address instead of a
  client-controlled `Authorization` or `X-Tenant-ID` header, and `X-Request-ID`
  is validated (`^[A-Za-z0-9._:-]{8,128}$`) before it is echoed or logged.
- A first-chunk timeout is settled as a retryable provider failure: it opens the
  breaker and triggers fallback, and `504` is returned only when every candidate
  expires before its first chunk.
- When no candidate succeeds, a translation/capability error from a fallback no
  longer masks the primary provider error; the primary 429/502/503 is preserved.
- Cost, `gateway_cost_usd_total`, the ledger event and the `model.effective` log
  use the model that actually served the request (including fallback remaps).
  The `model` metric label is bounded to configured models/patterns.
- Anthropic `cache_creation_input_tokens` is carried as
  `PromptTokensDetails.CacheCreationTokens` and priced at the catalog cache-write
  rate instead of the input rate.
- `SetCacheMaxTTL(0)`/`cache.max_ttl: 0` now means no cap, matching the
  documentation; the default is set in the constructor.
- Idempotent replay keeps the current request's `X-Request-ID` instead of
  restoring the original one.
- The CORS header allowlist has a single implementation; the duplicate
  `proxy.CORS` code was removed.
- Ledger ingestion idempotency is `event_id` only: migration `0003` drops the
  global `(tenant, Idempotency-Key)` unique index, so two legitimately billable
  requests can share a request key without one being discarded.
- Provider HTTP transports are per provider, so dial policy and stream idle
  timeouts do not leak between providers. Egress proxies are not used for
  provider calls because they would bypass the dial-time SSRF guard.
- The usage ledger section is restart-only; a reload keeps the running value and
  reports `ledger` in the deferred-restart warnings.
- K8s/Helm bind the admin to `127.0.0.1` by default (the admin Service is off;
  operators use `kubectl port-forward`) and label the `portico` namespace so
  the operations NetworkPolicy applies.
- The compose prod profile renders on a clean clone (no `:?` required
  variables); the RUNBOOK quickstart copies `.env.example`.

### Fixed

- **Gemini schema sanitizer crash:** it no longer mutates the shared
  `ChatRequest`; with hedge and two Gemini providers concurrent map iteration
  and writes aborted the process, and sequential fallback could receive a
  corrupted schema.
- **Billable ledger events dropped:** the global unique index absorbed retries
  after the idempotency TTL, the same key on chat and embeddings, and zero-cost
  cache hits. The schema now keeps one row per `event_id` and dead-letters
  writes it cannot complete.
- **Valid credentials throttled:** auth and admin validate the credential before
  consulting the failure throttle; a valid key is never rejected because another
  client behind the same IP failed 20 times, and a success resets the counter.
- **Expired key rotation:** rotating a key whose `expires_at` was already past
  no longer inserts a credential the data plane never serves.
- Gemini function declarations no longer forward `additionalProperties`,
  `$schema`, `$defs`, `patternProperties` and other keywords the upstream
  rejects, which turned valid OpenAI tool requests into Gemini 400s.
- Provider transport failures preserve the underlying error, so blocked
  endpoints and refused redirects are classified as non-retryable.
- The OpenAPI contract documents `405`/`500` and aligns the `404`/provider error
  types with the handler.
- Tracing no longer aborts initialization when a resource detector needs a
  `/etc/passwd` entry for an arbitrary UID; it installs the tracer provider and
  degrades the missing detector.
- `docker compose config`/`up` work on a clean clone with no `.env`.

### Security

- The failure throttle validates the credential first: a valid tenant key can
  no longer be locked out by anonymous failures sharing an ingress IP.
  `server.trusted_proxies` is shipped in the profiles, ConfigMap and chart so
  the client IP is resolved from `X-Forwarded-For` only for trusted peers.
- With auth disabled, `X-Tenant-ID` and `Authorization` no longer choose the
  tenant or mint rate-limit buckets: all requests are `anonymous` and limits are
  keyed by peer address. `X-Request-ID` is bounded and validated.
- `/metrics` can require a bearer token; the token is redacted in
  `/admin/config`, compared in constant time, and health probes remain public.
- Ledger dead-letter lines contain tenant, provider, model, tokens and cost but
  never prompts; the replay command keeps `event_id` for idempotency.
- Admin listeners default to loopback in K8s/Helm, and the operations namespace
  is labeled for the NetworkPolicy.
- Docker base images are pinned by digest, and integration tests run against a
  real Postgres in CI.

Known remaining work at v1.3.0: provider/route config CRUD and versioning,
tenant/model quotas against the ledger, operator UI, invoicing, secret manager,
PII redaction, mTLS/SSO and measured SLOs/load tests.

## [v1.2.0] - 2026-11-29

### Added

- **Generic OpenAI-compatible providers:** `type: openai-compatible` accepts
  any endpoint that speaks the OpenAI Chat Completions format. Per-provider
  `preset`, `base_url`, `auth` (bearer/header/none), `headers`, `query` and
  `paths` (with `{model}` templates) make Groq, DeepSeek, OpenRouter, Together,
  Fireworks, Mistral, xAI, Ollama, vLLM, LM Studio, llama.cpp, Azure and custom
  gateways configuration-only. Keyless local backends use `auth.type: none`.
  See `docs/PROVIDERS.md`.
- **Provider presets and examples:** 15 built-in presets, `examples/configs/`
  for Groq/OpenRouter/Ollama/Azure, and a capability model keyed by provider
  type/preset instead of the config map name.
- **Tolerant upstream decoding:** provider responses may contain extra message
  fields (`annotations`, `reasoning_content`, vendor-specific attributes)
  without turning a valid 200 into a 502 or aborting an SSE stream.
- **Build metadata:** `cmd/portico -version` and the startup log expose the
  version/commit injected with `-ldflags`; CI verifies `VERSION` against the tag.
- **Deployment:** production-ready Helm chart (`deploy/helm/portico`),
  Grafana dashboard, Prometheus recording/alerting rules, kubeconform/helm
  validation, lowercase GHCR release references, signed checksums and SBOM
  attestation.
- **Community:** `CODE_OF_CONDUCT.md`, `GOVERNANCE.md`, `SUPPORT.md`,
  `.editorconfig`, ADR index, config-only provider guide and contributor docs.
- **Tests:** fuzz seeds for message decoding and SSE parsing, cache-key
  completeness, budget settlement-once, idempotency lease, admin security,
  trusted-proxy throttling and real-server SSE tests.

- **Capability registry and capability-aware fallback (R-15/R-16/R-17):**
  `internal/capability` defines per-model `chat`, `stream`, `tools`,
  `parallel_tools`, `vision`, `audio`, `json_object`, `json_schema` and
  `embeddings`, with provider-kind defaults refined by
  `providers.<name>.capabilities` (model name, glob or `default`).
  `Registry.ResolveForChat` rejects an incompatible model with
  `400 model_capability_mismatch` and an actionable `param` **before** any
  provider call. Normal fallback, hedge and streaming fallback skip models that
  would drop a required capability instead of degrading silently; skips are
  logged and counted in `gateway_capability_mismatches_total`. Weighted routing
  filters incompatible providers, and `GET /admin/providers` exposes the
  effective set per model.
- **Idempotency-Key (R-03):** non-streaming chat and embeddings requests can
  carry `Idempotency-Key`. A successful response is stored for
  `idempotency.ttl` (bounded LRU, optional Redis for replicas) and replayed
  with `Idempotent-Replayed: true`; reusing the key with a different body
  returns `409 idempotency_key_reuse`, and a duplicate that cannot wait for the
  in-flight leader returns `409 idempotency_in_progress` with `Retry-After: 1`.
  Concurrent duplicates are coalesced with a local lock plus a Redis `SET NX`
  lock; Redis failures degrade to per-process dedupe. Streaming bypasses the
  store. New metric: `gateway_idempotency_requests_total`.
- **Official SDK conformance (R-02):** a new CI job builds the real gateway
  and drives it with pinned `openai==3.51.0` (Python) and `openai@7.57.0`
  (Node) against a stdlib fake upstream. It covers chat, streaming with usage,
  tools, embeddings, `/v1/models`, 404 mapping and idempotency replay. Local
  entry point: `make conformance`.
- **OpenAPI contract gate in CI:** Redocly lints `api/openapi.yaml` with zero
  warnings allowed, and `oasdiff breaking --fail-on ERR` compares the spec with
  the PR base branch (or `HEAD^` on direct pushes). Breaking changes require the
  explicit `[openapi-breaking-approved]` marker. Local equivalents:
  `make openapi-lint` and `make openapi-breaking`.
- **Spec fixes for the stricter lint:** health probes declare `security: []`,
  tags have descriptions, the SSE schema references `StreamChunk`, and
  `unsupported_parameter` is documented as a `BadRequest` example instead of an
  unused response component.


### Changed

- **Module path** is now `github.com/Francisco-cor/portico`, matching the
  public repository (pre-2.0 breaking import path).
- **`PATCH /admin/config` is in-memory only.** It no longer rewrites the config
  file, so it cannot leak env-expanded secrets and works with a read-only
  ConfigMap mount. Edit the YAML and reload to persist changes.
- **Redis integration tests fail closed.** When `REDIS_URL` is set or
  `REQUIRE_REDIS=1`, an unreachable/misconfigured Redis fails the suite instead
  of skipping 11 tests; the CI coverage floor is now 65 %.
- **`admin.allow_insecure`** requires a loopback bind and forbids pprof.
- **Compose** requires a Redis password, keeps datastore/UIs on loopback, accepts
  any subset of provider keys and mounts the shipped dashboards/rules.
- **Tracing** honors `OTEL_TRACES_SAMPLER` (default 10 % parent-based) and
  resource attributes; request-duration buckets extend to 300 s.

### Fixed

- **Cache correctness:** `top_k` is part of exact and semantic cache keys; the
  single-flight provider call is detached from the leader's request context.
- **Budget correctness:** the Redis settlement script is idempotent under retried
  or timed-out commits; empty/unauthenticated tenants share one explicit
  anonymous bucket instead of bypassing the quota.
- **Idempotency correctness:** the Redis lease is renewed and rechecked after
  `SETNX`; stored-entry limits account for base64 encoding; SETNX ambiguity is
  probed instead of stranding a lock.
- **Streaming:** first-chunk (60 s) and inter-chunk (120 s) timeouts emit
  `event: error` without `[DONE]`; mid-stream failures settle the circuit
  breaker; SSE sets `X-Accel-Buffering: no`; no implicit empty 200 on deadline
  setup failures.
- **Fallback:** embeddings choose a compatible fallback model, preserve the
  primary retryable error (no more 503→404), and never send `encoding_format:
  base64` to a float-only fallback. Stream billing injects usage when budgets
  are enabled.
- **Providers:** Gemini rejects `n>1` instead of silently dropping candidates;
  Anthropic honors `disable_parallel_tool_use`; streamed tool indexes are
  ordinals; Gemini maps cached tokens, IDs, finish reasons and safety blocks;
  oversized SSE events after an `event:` line are rejected; discovery/health
  bodies are bounded; `Retry-After` parsing handles decimals/dates.
- **Control plane:** trusted-proxy-aware 401 throttles, atomic auth snapshot on
  pepper rotation, stale-reload rejection, Redis-URL retry, restart-only reload
  subset, case-insensitive admin Bearer and RFC 9110 `If-Match` lists, live CORS
  allowlist for idempotency/cache headers.
- **Readiness** is 503 when no provider is configured; coalesced single-flight
  responses report `X-Cache: COALESCED`.

### Security

- Admin secrets are never persisted by PATCH; custom provider `headers`/`query`
  credentials are redacted in `/admin/config`; admin responses set
  `Cache-Control: no-store` and `nosniff`.
- Trusted proxy CIDRs prevent one unauthenticated client from locking out every
  tenant behind ingress-nginx; untrusted `X-Forwarded-For` is ignored.
- Compose no longer exposes an unauthenticated Redis or observability UIs on the
  LAN; Redis requires a password; release artifacts are signed/attested.
- Known remaining work at v1.2.0: full PII redaction and provider/route config
  CRUD. Dial-time DNS pinning with redirect refusal, global `X-RateLimit-*`
  headers and the Postgres control plane landed in the next unreleased round.

## [v1.1.1] - 2026-11-13

### Added

- **Strict production profile:** `--strict` or `GATEWAY_ENV=prod` applies a
  second validation pass at startup and on every reload. It requires auth, an
  admin key, pprof off, no wildcard CORS, https provider URLs (unless
  `allow_private: true`) and a shared Redis store for limits/budgets.
- **Provider `base_url` validation:** strict mode rejects `http`, localhost,
  private/loopback/link-local addresses and cloud metadata endpoints
  (`169.254.169.254`, `100.100.100.200`, `fd00:ec2::254`). `allow_private`
  is the explicit opt-in for local Ollama/vLLM backends.
- **Admin hardening:** the admin key rotates live on reload; `GET
  /admin/config` returns an `ETag` and `PATCH` honours `If-Match` with `409` on
  conflict. Every authenticated admin operation emits an `admin_audit` record.
- **Auth hardening:** mandatory scopes with an allowlist, fail-closed route →
  scope map, keys ≥ 32 characters in production, optional HMAC-SHA256 pepper
  (`auth.key_pepper` / `AUTH_KEY_PEPPER`) and a per-IP 401 throttle
  (20 failures/minute → 429 with `Retry-After`).
- **Token bucket in real units:** `rate_limit.tokens_per_minute` and
  `token_burst` size a bucket measured in tokens, independent from the request
  bucket. Overrides get isolated per-model buckets, and authenticated tenant
  identity is authoritative for the limiter key.
- **Honest streaming:** a truncated upstream or a mid-stream provider failure
  emits `event: error` and **no `data: [DONE]`**; a silent close reports
  `code: stream_truncated`. Real provider usage is preserved in the terminal
  chunk, `choices[].index` and `tool_calls[].index` are stable, and the SSE
  write deadline is rolling (60 s).
- **OpenAI error mapping:** upstream 400/422 → 400, 404 → 404, 413 → 413,
  429 → 429, 401/403 → 502, 503/504 → 503, other 5xx → 502. `Retry-After` is
  rounded up and floored at 1; `invalid_request_error` /
  `unsupported_parameter` errors include `param`.
- **Tolerant data-plane contract:** unknown request/message fields are ignored,
  `response_format.json_schema` is passed through verbatim, and the request
  cap is 8 MiB for vision/audio. Config and admin remain strict.
- **Budget correctness:** prices are per million tokens with the per-token
  fallback converted once; reservations are leases with `reservation_ttl` and
  a per-minute reconciler; months are UTC; cached prompt tokens are priced at
  the catalog cache rate; `require_shared_store` fails closed instead of
  silently multiplying the quota per replica.
- **Cache correctness:** byte budget (`cache.max_bytes`), TTL cap
  (`cache.max_ttl`), single-flight coalescing for chat misses (the leader
  bills once), semantic lookup reusing its embedding when storing the miss, and
  real Redis stats (SCAN count cached for 30 s).
- **Hot reload, actually:** `auth.enabled`, CORS, `logging.level`, the admin
  key and the pepper are reloadable. Bind/port/pprof and `logging.format`
  require a restart with a clear error. The watcher retries with backoff and a
  Redis outage no longer aborts the rest of the reload.
- **CI and release:** golangci-lint v2 config, coverage measured with
  `-coverpkg=./...` and enforced at 55 %, a Redis service plus an opt-in
  `-tags=integration` job, multi-arch images, SPDX SBOM and keyless cosign
  signing.
- **Deployment:** NetworkPolicy, ServiceAccount without a mounted token,
  hostname topology spread, `GATEWAY_ENV=prod` and `GATEWAY_REPLICAS` in the
  manifests/config, `redis_url` in the ConfigMap, and a read-only `prod`
  Compose profile.
- **OpenAPI 1.1.1:** `param` on errors, `index` on tool calls, prompt/completion
  token details, `json_schema`, tolerant request schemas, 8 MiB 413 and the
  400/404/413/429/502/503/504 mapping.

### Changed

- Benchmark documentation now publishes a measured local run with hardware,
  date, commit and command instead of old unverified figures.
- README, RUNBOOK, ARCHITECTURE, SECURITY, CONTRIBUTING and ROADMAP were
  reconciled with the code: pprof is only in the admin mux, auth is not
  optional in production, the admin key rotates live, and the data plane no
  longer rejects unknown fields.

### Fixed

- Price unit bug: a `cost_per_token_usd` fallback was interpreted as USD per
  million tokens, under-pricing unknown models by 1,000,000×.
- `Retry-After` no longer becomes `0` for sub-second upstream hints.
- Retry/hedge losers settle circuit breakers honestly; readiness survives
  client disconnects.
- Cache stats no longer report a fake `-1` size for Redis, and a single large
  response cannot flush the whole memory cache.
- Rate-limit overrides no longer share a bucket with the global limit.

### Security

- Fail-closed scopes and route allowlist; unknown scopes are a startup error.
- HMAC-SHA256 key pepper, 32-character key floor in production, 401 throttling.
- Strict mode blocks SSRF-shaped provider URLs by configuration (literal
  scheme/host/IP); DNS rebinding and redirect allowlists remain future work.
- Admin ETag/If-Match, audit trail, live key rotation and userinfo/query
  redaction in `base_url`.

### Tests

- `go test ./... -coverpkg=./...` measured **66.0 %** on 2026-11-13 at commit
  `f8663d0` (Go 1.24 in Docker). CI enforces a 55 % floor, not the measured
  number.
- Redis integration tests are opt-in with `-tags=integration` and require
  `REDIS_URL`; CI provides a Redis 7 service and skips the job cleanly when no
  tagged files exist.

## [v1.1.0] - 2026-11-13

### Added

- `api/openapi.yaml`: OpenAPI 3.1 contract for chat, embeddings, models, health,
  readiness, metrics and the admin API, including SSE, tools and
  `response_format.type`.
- `docs/ROADMAP.md`: maturity matrix, phases with measurable acceptance
  criteria, a 30-item backlog and the minimum Postgres schema for a persistent
  control plane and usage ledger.
- `docs/RUNBOOK.md`: startup, health semantics, reload/rollback, Redis outage,
  provider 429/5xx, circuit breaker, exhausted budget, cut streams, key
  rotation, opt-in pprof, proposed SLOs and alert rules.
- `SECURITY.md`: private advisory reporting, scope, threat model and the
  current-versus-pending control matrix.
- `docs/adr/ADR-004-professionalization.md`: Postgres control plane, DB-less
  data plane, asynchronous ledger, capability registry and fail-closed policy.
- Provider/model pricing catalogs with input, output and embedding rates, a
  versioned currency/policy and an unknown-price policy (`fallback`/`reject`).
- Exact embedding-response caching and an opt-in embedding-backed semantic
  cache with identity and response-shape namespaces.
- Configurable readiness/provider health cache and timeouts, hot-reloadable,
  with an explicit `skipped` state for credit-bearing Anthropic checks.
- Shared, replaceable Redis connection manager across rate limit, budget and
  cache; reload pings and swaps safely and keeps the previous backend on
  failure.
- Admin config fields for `bind_address`, `allow_insecure` and
  `pprof_enabled`; pprof routes are registered inside the admin mux only when
  opted in.
- Idempotent budget reservations with Redis Lua or in-process mutex semantics,
  actual-token cost adjustment and retry/circuit/budget integration for
  embeddings.
- `CostsUSDTotal`, pricing provenance (`known`/`fallback`) and bounded
  Prometheus path cardinality.

### Changed

- Admin control plane is fail-closed: with `admin.allow_insecure: false`, an
  empty or unresolved `${ADMIN_API_KEY}` stops startup. Admin binds to
  `127.0.0.1` by default. The comparison uses constant time.
- Token-aware limiting uses a bucket measured in **tokens**, independent from
  the request bucket measured in requests. `token_burst` has a floor of 1024
  when token-aware limiting is enabled.
- Streaming preserves provider usage metadata in the final SSE chunk when
  `stream_options.include_usage` is requested, including Anthropic message
  events and Gemini usage-only terminal events.
- OpenAI tools, tool choices, tool results and tool-call responses/deltas are
  translated to Anthropic `tool_use/tool_result` and Gemini
  `functionCall/functionResponse`.
- The OpenAI-compatible chat contract covers multimodal content, tools, audio,
  logprobs, parallel tool calls and modern completion controls; those fields
  are preserved in cache namespaces, with a safe text projection for narrower
  providers.
- Rate-limit enablement is hot-reloadable; overlapping weighted patterns are
  deterministic; Redis URL updates go through the shared reconnect manager
  instead of an ineffective runtime patch.
- Provider error messages are bounded; API-key scopes and expiry are enforced;
  cache keys are isolated by client identity; trailing JSON and unknown YAML
  fields are rejected.
- Gemini API keys are sent in `x-goog-api-key`, not in the query string.
- pprof no longer has a `:6060` listener. It is opt-in under `/debug/pprof/*`
  in the admin mux, with the same admin authentication.

### Fixed

- Rate-limit token budgets no longer share the request burst capacity; a
  normal prompt can no longer be rejected forever by an undersized bucket.
- Streams no longer hang after the first chunk due to the server write
  deadline; the deadline is cleared once the stream is active.
- Readiness collapses concurrent Kubernetes probes into one provider fan-out
  and clears stale snapshots when health options change.
- Limiter cleanup goroutines are closed on shutdown.
- Provider `Retry-After` is preserved and propagated; error codes such as
  `model_not_found` are correct.

### Security

- Fail-closed admin control plane, constant-time admin-key comparison,
  loopback-by-default bind and opt-in pprof reduce the exposure of a process
  that can rewrite configuration and hold provider keys.
- Request bodies are capped at 1 MiB, upstream responses at 8 MiB, and admin
  patches at 1 MiB. Unknown JSON/YAML fields are rejected.
- `Authorization`, provider keys, admin keys and Redis URLs are redacted from
  logs and from `GET /admin/config`.
- CI runs `golangci-lint` (including `gosec`) and `govulncheck` pinned to a
  reproducible tool version. The workflows do not assert a zero-issue count;
  results depend on the linters and advisory database at build time.

### Documentation

- README rewritten around the real quickstart, a verified feature table, real
  metric and flag names, honest limitations, benchmarks with caveats and an
  explicit comparison with LiteLLM/Portkey-class gateways.
- `BENCH.md` no longer lists benchmarks that do not exist
  (`BenchmarkLimiter_Concurrent`, `BenchmarkMarshalJSON_Pooled`,
  `BenchmarkHandler_Dispatch_Mock`) and labels unverified figures as local
  reference.
- `docs/ARCHITECTURE.md` corrected: `budget/budget.go`, current admin/pprof
  topology, no upstream `Cache-Control` claim, streaming/retry/hedge limits.
- `examples/curl/*.sh` are executable and use the real admin JSON field
  (`Admin.APIKey`); the contract test command is `-run TestContract`.
- Added `CONTRIBUTING.md`, Dependabot, CODEOWNERS, issue templates and a PR
  template.

### Corrected claims from earlier documentation

- **Anthropic health check:** it is not free. It sends a 1-token Messages
  request and may incur a minimal charge. Set
  `health.skip_expensive_checks: true` to skip it; `skipped` counts as healthy
  for `/readyz` but makes `/health/providers` report `overall: degraded`.
- **Lint/vulnerability counts:** previous text claimed “0 issues” and “0 vulns”
  as permanent facts. CI runs the tools; it does not guarantee zero findings.
- **Coverage:** the 85% badge was unverified. The README no longer claims a
  coverage number or gate. A prior `-coverpkg` measurement was around 53% and
  has not been re-run for this release.
- **Mock mode:** there is no mock provider mode. Tests use `httptest`; the
  `k6` script requires a real upstream.
- **Image size/dependency count:** no `<20MB` or “5 deps” claim is made. See
  `go.mod` (10 direct modules).
- **Metrics:** only the metric names in `internal/metrics/metrics.go` are
  documented; `cache_hits` without the `_total` suffix does not exist.

## [v1.0.0] - 2026-09-01

### Added

- **Unified OpenAI-compatible API** — `POST /v1/chat/completions` +
  `POST /v1/embeddings` + `GET /v1/models` behind the `Provider` interface
  (`Name/Send/SendStream/Embed/Models/HealthCheck/DiscoverModels`).
- **Providers** — OpenAI, Anthropic (`anthropic-version: 2023-06-01`) and Gemini
  (`generateContent`/`streamGenerateContent`/`embedContent`).
- **Translate layer** — OpenAI pivot ↔ Anthropic/Gemini (ADR-001).
- **Streaming SSE** — `stream:true` with `data: {...}` + `data: [DONE]`, flush
  per chunk, Anthropic/Gemini → OpenAI translation.
- **Intelligent routing** — exact models, glob/regex patterns, weighted canary,
  auto-discovery via `GET /models` and `model_aliases` on fallback.
- **Resilience** — retry with exponential jitter, circuit breaker with half-open
  probe, hedge race and `Retry-After` propagation; `X-Gateway-Provider` header.
- **Observability** — Prometheus metrics, OTEL trace context, `slog` with
  request/tenant/provider/latency fields, optional Jaeger/Prometheus/Grafana
  compose services.
- **Health** — `/health`, `/health/providers`, `/livez`, `/readyz` with drain
  semantics.
- **Traffic control** — sharded token bucket with TTL cleanup, token-aware
  limiting, per-tenant/model overrides, monthly budget and Redis Lua buckets
  with an in-process limiter fallback.
- **Cache** — exact LRU or Redis cache, `X-Cache`/`X-Cache-TTL`/`X-Cache-Skip`,
  cache only for 200 non-streaming responses (ADR-003).
- **Security** — Bearer tenant keys with scopes/expiry, CORS allowlist, baseline
  security headers, secret redaction.
- **Control plane** — admin API with redacted config, validated reload,
  provider list and hot knobs; 1 s file watcher and `SIGHUP`.
- **Perf & ops** — hardened HTTP server timeouts, shared transport, JSON buffer
  pool, K8s Deployment/HPA/PDB/ServiceMonitor, non-root/read-only container
  posture.
- **DX & release** — examples for curl/Python/Node/LangChain/Postman, C4
  architecture and ADR-001..003, `BENCH.md`, `VERSION`, contract tests and CI.

### Changed

- Go `1.22 → 1.24`; Alpine `3.19 → 3.21` builder/runtime.
- Strict config validation (ports, fallback references, model lists, bursts).
- Handler body limit, unknown-field rejection and per-handler timeouts.
- Error mapping: no provider → `404 model_not_found`; validation → `400`;
  retryable failures → `502 provider_error`.
- Provider health fan-out runs in parallel with per-provider timeouts.

### Fixed

- `stream:true` is actually proxied instead of being accepted and ignored.
- Gemini API key is not logged or placed in URLs.
- Limiter buckets expire instead of leaking.
- Auth no longer uses the raw `Authorization` header as the rate-limit key.

### Security

- CI runs `govulncheck`, `golangci-lint` and `go vet`; see “Corrected claims”
  above for the limits of those statements.

## [v0.9.0] - 2026-08-31 (pre-release, Fases 5-10)

- Fase 5 Observability, Fase 6 RateLimit v2, Fase 7 Cache, Fase 8 Routing,
  Fase 9 Control Plane, Fase 10 Perf/Hardening.

## [v0.3.0] - 2026-08-15 (Fases 1-4)

- Fase 1 Hardening base, Fase 2 Auth, Fase 3 Streaming, Fase 4 Resilience.

## [v0.1.0] - 2026-08-01 (scaffold)

- Initial scaffold: `Provider` interface, 3 providers, naive fallback,
  in-memory limiter, `slog`, Docker multi-stage.

[Unreleased]: https://github.com/Francisco-cor/portico/compare/v1.4.0...HEAD
[v1.4.0]: https://github.com/Francisco-cor/portico/releases/tag/v1.4.0
[v1.3.0]: https://github.com/Francisco-cor/portico/releases/tag/v1.3.0
[v1.2.0]: https://github.com/Francisco-cor/portico/releases/tag/v1.2.0
[v1.1.1]: https://github.com/Francisco-cor/portico/releases/tag/v1.1.1
[v1.1.0]: https://github.com/Francisco-cor/portico/releases/tag/v1.1.0
[v1.0.0]: https://github.com/Francisco-cor/portico/releases/tag/v1.0.0
