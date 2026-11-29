# Plan de implementación — LLM-API-Gateway v1.1.1 → v1.2.0 (generalista, open source)

**Base:** `main` @ `db9adcb` · **Fecha:** 2026-11-28 · **Autor:** lead + 9 subagentes de auditoría
**Objetivo del usuario:** analizar a fondo, encontrar fallos y mejoras, **hacer el proyecto generalista y útil para cualquiera**, implementar los arreglos en fases con ramas/worktrees, y mergear todo a `main` en decenas de commits atómicos.

Este documento es el contrato de ejecución. Los informes completos de auditoría están en `.audit/` (ignorado por git); aquí queda el resumen accionable y el reparto de trabajo.

---

## 0. Resumen ejecutivo

El data plane ya es sólido, pero el proyecto está **cerrado a tres proveedores** y tiene tres clases de fallos que impiden presentarlo como gateway generalista:

1. **Construcción de proveedores hardcodeada** (`cmd/gateway/main.go:661-684`), configuración incapaz de expresar `type/preset/base_url/paths/auth/headers/query`, proveedores locales sin API key imposibles, defaults de capacidad indexados por el nombre del mapa y no por el tipo.
2. **Bugs de correctitud/dinero**: la clave de caché omite `top_k`; el commit de budget Redis no es idempotente y se reintenta (2–3× cobro); el lease de idempotencia no se renueva; `PATCH /admin/config` reescribe secretos resueltos en el YAML y falla en el mount read-only de K8s; el throttle 401 por `RemoteAddr` permite bloquear a todos los tenants tras el ingress.
3. **Fricción open source**: rutas de módulo/identidad inconsistentes, docs de operación solo en español, sin Helm/dashboards/alertas, sin CODE_OF_CONDUCT/GOVERNANCE/SUPPORT, release sin versión inyectada y gates de CI que fallan abiertos (integración Redis se salta).

La solución no es reescribir: es **una capa de configuración + un adaptador OpenAI-compatible genérico + tolerancia de decodificación de respuestas + correcciones puntuales + empaquetado**. Estimación: ~400–600 LOC para el núcleo genérico y ~40–55 commits.

**Resultado esperado:** añadir Groq, DeepSeek, OpenRouter, Together, Fireworks, Mistral, xAI, Ollama, vLLM, LM Studio, llama.cpp o Azure debe ser **solo YAML**; los fallos P1 quedan cubiertos por tests de regresión; el repo se instala con Helm/Compose/Docker y tiene los archivos de comunidad que GitHub espera.

---

## 1. Línea base verificada (antes de tocar nada)

Ejecutado en Docker (`golang:1.26`, `-buildvcs=false`, `GOTOOLCHAIN=local`) el 2026-11-28:

| Gate | Resultado |
|---|---|
| `go vet ./...` | limpio |
| `go test ./... -race -count=1` | 24 paquetes verdes |
| `golangci-lint v2.15.0 run ./...` | 0 issues |
| Cobertura agregada (`-coverpkg=./...`) | 66.5 % (el gate de CI es 55 %) |
| Árbol git | limpio; `bin/`, `coverage.out`, `HANDOFF.md`, `AUDITORIA_Y_PLAN.md` ignorados/untracked |
| CI (según HANDOFF) | 7/7 verde en `db9adcb` |

Brechas de cobertura relevantes: `internal/proxy` 2.6 % in-package, `internal/admin` 0 %, `internal/config` 0 %, `internal/resilience` 0 %, `internal/metrics` 0 %. La suite de integración Redis **se salta y aun así pasa** si Redis está mal configurado.

Comandos de validación final (repetir en cada merge):

```bash
docker run --rm -v "$PWD":/src -w /src -v llmgw-gomod:/go/pkg/mod -v llmgw-gocache:/root/.cache/go-build \
  -e GOFLAGS=-buildvcs=false -e GOTOOLCHAIN=local golang:1.26 \
  sh -c 'go vet ./... && go test ./... -race -count=1 -shuffle=on'
docker run --rm -v "$PWD":/src -w /src golangci/golangci-lint:v2.15.0 golangci-lint run --timeout 5m ./...
make openapi-lint openapi-breaking
./tests/conformance/run.sh
```

Redis de integración (no usar el 6379 del host, que pide auth):

```bash
docker run -d --rm --name llmgw-redis -p 127.0.0.1:6380:6379 redis:7-alpine
REQUIRE_REDIS=1 REDIS_URL=redis://127.0.0.1:6380/0 \
  go test -tags=integration ./tests/integration/... -race -count=1 -v
```

---

## 2. Auditoría: hallazgos que justifican el plan

### 2.1 Resumen por área

| # | Área | Informe | P1 | P2 | P3 | Hallazgo principal |
|---|---|---|---|---|---|---|
| 01 | Data plane / SSE / routing | `.audit/01-proxy.md` | 1 | 6 | 8 | Clave de caché omite `top_k`; single-flight usa el ctx del líder; breaker no ve fallos mid-stream; sin timeout de primer chunk/idle |
| 02 | Providers / translate | `.audit/02-providers.md` | 2 | 10 | 4 | `ChatMessage.UnmarshalJSON` rechaza campos desconocidos y convierte 200 válidos en 502; Gemini acepta `n>1` pero solo devuelve un candidate; SSE se traga frames gigantes tras `event:` |
| 03 | Cache / idempotencia / rate limit / budget | `.audit/03-state.md` | 3 | 10 | 4 | Commit Redis de budget no idempotente (doble cobro); lease de idempotencia sin renovación ni recheck; identidad de rate limit fabricable |
| 04 | Config / auth / admin / lifecycle | `.audit/04-control.md` | 3 | 11 | 8 | PATCH persiste secretos resueltos y falla en K8s read-only; throttle 401 por `RemoteAddr` bloquea a todos; reload puede aplicar config vieja |
| 05 | Contrato / docs | `.audit/05-contract.md` | — | — | — | Deriva OpenAPI↔handlers y claims de README; ver §2.3 |
| 06 | Tests / CI / release | `.audit/06-quality.md` | 1 | 7 | 4 | Integración Redis falla abierta; floor 55 %; `-X main.version` muerto; bases Docker sin pin |
| 07 | Generalización OSS | `.audit/07-generalist.md` | 8 P0/P1 | — | — | 18 seams hardcodeados; identidad `fcordero` vs `Francisco-cor`; docs español-only; sin COC/GOVERNANCE/SUPPORT |
| 08 | Seguridad | `.audit/08-security.md` | — | — | — | Ver §2.4 |
| 09 | Deploy / ops | `.audit/09-ops.md` | — | — | — | Sin Helm/dashboards/alertas; probes/grace/NetworkPolicy con supuestos; release naming personal |

### 2.2 Top 12 riesgos a cerrar (prioridad de ejecución)

1. **Caché sirve respuestas de otra petición** al omitir `top_k` (exacta, semántica y single-flight). → `fix/state`.
2. **Doble cobro de budget** cuando Redis aplica el script y se pierde la respuesta; `CommitWithRetry` lo repite. → `fix/state`.
3. **Doble llamada al proveedor** con la misma `Idempotency-Key` si el request supera `lock_ttl` (2 min) o hay carrera lookup→SETNX. → `fix/state`.
4. **200 válidos convertidos en 502** por `DisallowUnknownFields` en mensajes de respuesta; bloquea cualquier backend OpenAI-compatible que emita `reasoning_content`/`annotations`. → `feat/generic-providers`.
5. **PATCH /admin/config escribe secretos resueltos** en `config.yaml` y **devuelve 500** con ConfigMap read-only. → `fix/control`.
6. **Bloqueo global del data plane** gastando 20 fallos de auth/min tras ingress-nginx (todos comparten `RemoteAddr`). → `fix/control`.
7. **SSE sin timeout de primer chunk/idle** y **breaker ciego a fallos post-header**: un proveedor colgado inmoviliza goroutines y uno que falla tras el primer chunk nunca abre el circuito. → `fix/core-proxy` + `fix/providers`.
8. **Fallback de embeddings roto**: reenvía el modelo del primario a otro vendor, puede devolver 404 al cliente y rompe `encoding_format=base64`. → `fix/core-proxy`.
9. **Rate limit/budget evadibles con auth off**: `Authorization`/`X-Tenant-ID` fabricables crean buckets/tenants nuevos. → `fix/state` + `fix/control`.
10. **Integración Redis falla abierta** y el floor de cobertura (55 %) está 11 puntos por debajo de la realidad. → `test/hardening` + `feat/deploy`.
11. **Solo tres proveedores construibles**, locales sin API key imposibles, capacidades indexadas por nombre de mapa. → `feat/generic-providers`.
12. **Open source incompleto**: módulo/repo divergentes, docs español-only, sin Helm/dashboards/COC/GOVERNANCE/SUPPORT, release sin versión. → `docs/contract` + `feat/deploy` + `chore/community`.

### 2.3 Contrato y documentación

- El spec OpenAPI no se contrasta con los handlers: nada detecta una ruta documentada que ya no existe o un header omitido. Plan: test que parsee `api/openapi.yaml` y compare paths/errores/headers contra el mux real, más Redocly/oasdiff ya existentes.
- Derivas concretas: `/health/providers` documentado siempre-200 pero el código devuelve 503; `PATCH /admin/config` devuelve 409/429/500 y `ETag`/`If-Match` no documentados; códigos de error reales (`request_timeout`, `request_too_large`, `provider_auth_error`, 499) no coinciden con los ejemplos; `EmbeddingRequest.additionalProperties:false` contradice el decoder tolerante; `top_k` se acepta pero no está en el schema; `X-RateLimit-Limit: 0` en el bucket global.
- `README.md` sobreafirma compatibilidad: `seed`, `logprobs`, `n>1`, audio, `json_schema` y timeout por proveedor no aplican igual en Anthropic/Gemini/streaming. Plan: matriz por adaptador y texto explícito de campos ignorados.
- `VERSION`/`CHANGELOG` dicen v1.1.1 pero no hay tag; `-X main.version` no tiene variable destino. Plan: `var version/commit` + `-version`, chequeo `VERSION == tag` en release.
- Ejemplos: hay que añadir configs de Groq/OpenRouter/Ollama/Azure y un test de conformance que use un provider genérico; vendorizar `api/baseline/openapi.yaml` para que `make openapi-breaking` sea reproducible.

### 2.4 Seguridad (resumen; informe 08)

- **S1 P1:** `admin.allow_insecure: true` no fuerza loopback; con `bind_address: 0.0.0.0` el control plane y pprof quedan sin auth. Validar en `Validate`, no solo loguear.
- **S2 P1:** throttle 401/admin por `RemoteAddr`; tras ingress-nginx todos comparten IP y 20 fallos/min bloquean a todos los tenants. Añadir `server.trusted_proxies` (CIDR, hop derecho-no-confiable) y aplicar a auth y admin.
- **S3 P1:** SSRF de proveedor: la validación de `base_url` es por host literal, el cliente sigue redirects y el DNS se resuelve al dial. Añadir `CheckRedirect` cerrado + resolución/pinning al dial para proveedores (o allowlist de IPs), y ampliar egress de NetworkPolicy.
- **S4 P2:** PATCH persiste secretos resueltos (ver C1); **S5 P2:** idempotencia/budget confían en `X-Tenant-ID` con auth off; **S6 P2:** body de 8 MiB se bufferiza antes del rate limit; **S7 P2:** `/metrics` sin auth; **S8 P2:** imágenes mutables; **S9 P3:** `X-Request-ID` sin validar y CORS refleja orígenes.
- El adaptador genérico añade `base_url`, headers y query arbitrarios: **toda** cabecera debe validarse contra CRLF, `Host`/`Content-Length`/`Transfer-Encoding` denegados, auth header gana, query URL-encoded, y admin debe redactar cabeceras/query sensibles. Sin eso, la generalización empeora la seguridad.
- Positivos: auth fail-closed, scopes, pepper, admin auth/ETag, redacción actual, límites 8 MiB, non-root/read-only, acciones SHA-pinned, gosec/trivy/govulncheck bloqueantes.

### 2.5 Generalización open source

- 18 seams documentados; los P0 son: construcción de proveedores, config sin `type/preset/paths/auth/headers/query`, clave requerida, defaults de capacidad por nombre, endpoints/auth hardcodeados, `*provider.OpenAI` en el proxy, redacción incompleta, identidad del repo, docs español-only, perfiles Compose/K8s que exigen los tres vendors, release sin versión.
- **No** se hará un ABI de plugins ni 20 adaptadores nativos. La decisión es **config-only** con presets y un adaptador genérico; los nativos OpenAI/Anthropic/Gemini se mantienen para traducción nativa.

---

## 3. Decisiones rectoras de esta ronda

1. **Generalidad por configuración, no por plugins.** `type: openai-compatible` + presets; sin registro dinámico ni `init()`.
2. **Compatibilidad hacia atrás.** `config.yaml`, `config.dev.yaml` y `config.prod.yaml` deben cargar sin cambios; los nombres `openai`/`anthropic`/`gemini` siguen infiriendo su tipo.
3. **Respuesta tolerante, petición estricta donde importa.** Se elimina `DisallowUnknownFields` del mensaje de respuesta; la validación de config/admin sigue estricta.
4. **Secretos fuera del data plane.** El PATCH deja de persistir por defecto; la persistencia es opt-in y nunca serializa secretos resueltos.
5. **Fail-closed donde hay dinero o control.** Budget/rate-limit/auth mantienen fail-closed; las mejoras no introducen fallbacks silenciosos nuevos.
6. **Módulo alineado con el repositorio.** Se renombra `github.com/fcordero/llm-api-gateway` → `github.com/Francisco-cor/LLM-API-Gateway` en un commit mecánico inicial (pre-2.0), antes de las ramas, para evitar conflictos.
7. **Un commit = un cambio coherente + test.** Nada de “varios fixes” en un commit; los mensajes siguen Conventional Commits.
8. **Nada se declara medido sin reproducirlo.** Los benchmarks/docs se actualizan solo con comandos ejecutados.

---

## 4. Fase 1 — Núcleo generalista (secuencial, bloquea al resto)

**Rama:** `feat/generic-providers` · **Worktree:** `.worktrees/generic-providers` · **Base:** `main` tras el commit de módulo.
**Depende de:** nada. **Bloquea:** fases 2 y 3 (tocan config/provider/cmd/capability).

### Tareas

- [ ] **F1.0** Renombrar el módulo y todos los imports a `github.com/Francisco-cor/LLM-API-Gateway`; `go mod tidy`; actualizar docs/badges/comentarios. Commit `chore(module): align import path with the public repository`.
- [ ] **F1.1 Config de proveedor**: `type`, `preset`, `auth{type,header,scheme}`, `headers`, `query`, `paths{chat,embeddings,models,health}`, `discover`; defaults y resolución en `setDefaults`; validación (tipos/presets desconocidos, headers CRLF, paths, plantilla `{model}`, auth colisión, `base_url` sin resolver, keyless).
- [ ] **F1.2 Presets** en `internal/config/presets.go`: openai, anthropic, gemini, groq, deepseek, openrouter, together, fireworks, mistral, xai, ollama, vllm, lmstudio, llamacpp, azure. Solo defaults; nunca modelos, claves ni precios.
- [ ] **F1.3 Adaptador genérico**: generalizar `internal/provider/openai.go` a `OpenAICompatible` con nombre/config, auth bearer/header/none, paths con `{model}`, query, headers extra, health/discovery opcionales, `SupportsEncodingFormat`, y URL building seguro (`url.Parse`, sin concatenar query).
- [ ] **F1.4 Factory** en `cmd/gateway/main.go`: loop determinista sobre `cfg.Providers`; `provider.New(spec)`; error de arranque que liste el tipo desconocido; descubrimiento y embedder por interfaz; capacidades con `(type, preset)`, no con el nombre; warning claro para proveedores deshabilitados.
- [ ] **F1.5 Respuesta tolerante**: quitar `DisallowUnknownFields` de `ChatMessage.UnmarshalJSON`; conservar `reasoning_content`/`annotations` como campos opcionales o descartarlos sin fallar; actualizar `internal/types/types_test.go`; test de 200 con campos extra y de chunk SSE con `reasoning_content`.
- [ ] **F1.6 Admin**: redactar `auth`, `headers` y `query` sensibles; exponer `type`/`preset` en `/admin/providers`; test de no fuga.
- [ ] **F1.7 Tests**: config (presets, validación, keyless, Azure, env), provider (fake upstream por preset: path, auth, query, header, body, discovery, health), capabilities, redacción.
- [ ] **F1.8 Docs/ejemplos**: `docs/PROVIDERS.md`, tabla de presets, `examples/configs/{groq,openrouter,ollama,azure}.yaml`, README “add any OpenAI-compatible endpoint”, CHANGELOG.

### Commits objetivo (≈9)

```
chore(module): align import path with the public repository
feat(config): add provider type, presets, auth, paths, headers and query
feat(provider): make the OpenAI adapter configurable per endpoint
feat(provider): add built-in presets for OpenAI-compatible vendors
feat(gateway): build every configured provider and resolve capabilities by kind
fix(types): tolerate unknown fields in provider responses
fix(admin): redact custom provider headers and query credentials
test(provider): cover presets, wire formats and keyless local providers
docs(providers): document generic providers, presets and local models
```

### Aceptación

- Un YAML con `type: openai-compatible`, `base_url`, `api_key` y `models` funciona sin tocar Go.
- `providers.ollama: {preset: ollama, models: [qwen2.5]}` arranca sin API key y sin `allow_private` en loopback.
- Azure: `base_url` + `query.api-version` + `paths.chat` con `{model}` + `auth.header: api-key` funcionan.
- `config.yaml`, `config.dev.yaml`, `config.prod.yaml` cargan idénticos; tests de compatibilidad lo prueban.
- Respuesta de un backend que añade `reasoning_content`/`annotations` no produce 502 ni corta el stream.
- `go test ./... -race` y lint verdes; `GET /admin/config` no muestra cabeceras/query sensibles.

---

## 5. Fase 2 — Correcciones críticas (4 ramas en paralelo)

Todas parten de `main` **después** del merge de Fase 1. Las ramas no comparten archivos (ver ownership). Se ejecutan en 4 worktrees simultáneos; al terminar, merge secuencial y validación por rama.

### A. `fix/core-proxy` — data plane, SSE, fallbacks

**Archivos:** `internal/proxy/*.go`, `tests/handler_test.go`, `tests/health_test.go`, `tests/contract/*`, `tests/observability_test.go` (no `cmd/`, no `config`, no `provider` salvo interfaces).

- [ ] Single-flight: el proveedor corre con un contexto independiente del líder (`context.WithoutCancel` + timeout explícito); cancelar el líder no debe 499 a los seguidores.
- [ ] Breaker: settlement al final del stream (éxito/fallo/truncamiento/cancel), no tras el primer chunk; liberar permiso half-open en fallback con `!capable`.
- [ ] SSE: timeout de primer chunk (60 s) e idle entre chunks (120 s) configurables por constantes documentadas; emitir `event: error` sin `[DONE]`; no dejar 200 vacío si falla `SetWriteDeadline`; añadir `X-Accel-Buffering: no` y heartbeats.
- [ ] Embeddings fallback: elegir modelo de embeddings en el fallback con `capability.Table`; revalidar `encoding_format` contra el fallback; conservar el error primario (no convertir 503 en 404); test de matriz.
- [ ] Streaming billing: inyectar `stream_options.include_usage` cuando hay budget; si el proveedor no lo soporta, estimar deltas; test de commit real.
- [ ] Headers: `X-RateLimit-Limit/Remaining/Reset` correctos en éxito y 429 global; `X-Cache: HIT|MISS|COALESCED`; readiness 503 con cero providers y snapshot atómico.
- [ ] Tests: `httptest.NewServer` SSE (headers-then-stall, disconnect), breaker post-header, single-flight cancel, embeddings fallback, retry-after real, readiness drain.

**Commits (≈8):** `fix(proxy): ...` ×6, `fix(embeddings): ...`, `test(proxy): ...`.

### B. `fix/state` — cache, idempotencia, rate limit, budget, pricing

**Archivos:** `internal/cache/*`, `internal/idempotency/*`, `internal/ratelimit/*`, `internal/budget/*`, `internal/resilience/*`, `internal/redisstore/*`, `internal/pricing/*`, `tests/{cache,budget,ratelimit*,resilience}_test.go`, `tests/integration/*`.

- [ ] `top_k` en `cacheKeyPayload` + test de completitud de todos los campos que cambian respuesta.
- [ ] Commit de budget Redis idempotente: guard `SETNX budget:settled:<id>` dentro del Lua; reintentar solo errores pre-ejecución; test de timeout sintético tras ejecución.
- [ ] Idempotencia: heartbeat del lease + recheck del data key tras SETNX; distinguir fallos ambiguos; test con dos managers y `LockTTL` corto.
- [ ] Tenant binding: budget/idempotencia/rate limit solo desde `auth.TenantFromContext`; auth off ⇒ un bucket `anonymous`; nunca `X-Tenant-ID` del wire.
- [ ] `EntryMaxBytes`: limitar por tamaño codificado real o almacenar sin base64; métrica de rechazo; test de 7 MiB.
- [ ] Rate limit: identidad no fabricable con auth off; límite de buckets; métricas; test de 100 requests con Authorization único y burst 1.
- [ ] Integración: `REQUIRE_REDIS=1`/`INTEGRATION_STRICT=1` hace `t.Fatalf` si Redis está configurado y no responde; cero SKIPs permitidos.
- [ ] Pricing: propagar cache-creation tokens (si el alcance lo permite) y corregir el cobro de cache-write; si no, documentar y no tocar.
- [ ] Fixes menores: `PurgeExpired` desde métricas/ticker, cierre de clientes legacy, `monthKey` muerto.

**Commits (≈8):** `fix(cache): include top_k ...`, `fix(budget): make commit idempotent`, `fix(idempotency): renew ...`, `fix(ratelimit): ...`, `test(state): ...`.

### C. `fix/control-plane` — config, auth, admin, reload, seguridad de control

**Archivos:** `internal/config/*`, `internal/auth/*`, `internal/admin/*`, `internal/logger/*`, `internal/metrics/*`, `internal/tracing/*`, `cmd/gateway/{main,cors}.go`, `tests/{auth,admin,config}_test.go`.

- [ ] PATCH: persistencia **opt-in** (`admin.persist_patches: false` por defecto), overlay de claves PATCH-ables, nunca serializar secretos resueltos; respuesta `persisted: false`; test de `${ENV}` preservado y de directorio read-only.
- [ ] Throttle: `server.trusted_proxies`/`trust_forwarded_for` con CIDR; resolver IP derecha-no-confiable; aplicar a auth y admin; test de XFF spoofeado vs proxy confiable. (S2)
- [ ] Config: rechazar `base_url` sin resolver; rechazar `allow_insecure && (pprof || bind no-loopback)` **en Validate**, no solo log; validar admin key ≥32 y distinta de tenant keys; duplicados en fallback; aliases; CORS normalizado; `admin.enabled`. (S1/C6/C8/C22)
- [ ] `/metrics`: opción de auth/allowlist o listener interno; documentar el contrato de scrape. (S7)
- [ ] Body pre-limit: rechazar por `Content-Length`/`MaxBytesReader` antes de leer para overrides; `MaxHeaderBytes` y semáforo de concurrencia si es viable. (S6)
- [ ] Request-ID: validar `^[A-Za-z0-9._:-]{8,128}$` o generar; no reflejar basura; quitar `X-Admin-API-Key` del CORS de data plane; `Vary: Origin` siempre. (S9)
- [ ] Config: rechazar `base_url` sin resolver; rechazar `allow_insecure && (pprof || bind no-loopback)`; validar admin key ≥32 y distinta de tenant keys; duplicados en fallback; aliases; CORS normalizado; `admin.enabled`.
- [ ] Reload: reintentar Redis tras fallo; aplicar la config más nueva (mtime/versión); `logging.format` no se guarda si no se aplica; un cambio restart-only no bloquea el resto (aplicar subconjunto + warning); test.
- [ ] Auth: pepper + table bajo un solo lock/atomic snapshot; test de rotación concurrente.
- [ ] Admin: Bearer case-insensitive, If-Match lista, `Cache-Control: no-store`/security headers, duraciones simétricas GET/PATCH.
- [ ] CORS: una sola implementación con `Idempotency-Key`, `X-Cache-Skip`, `X-Cache-TTL`, `X-Tenant-ID`, `If-Match`; borrar `proxy.CORS` o delegar; test del middleware vivo.
- [ ] Observabilidad: sampler OTEL por env, resource attrs, buckets hasta 60/300 s, métricas de reload/auth/Redis; redacción de headers/query y de errores de config.
- [ ] Lifecycle: `net.JoinHostPort`, error fatal/health-report del admin, segundo SIGTERM forzado, espera final acotada.

**Commits (≈10):** `fix(admin): persist patches opt-in`, `fix(admin): ...`, `fix(auth): ...`, `fix(config): ...`, `fix(reload): ...`, `fix(cors): ...`, `fix(tracing): ...`, `test(control): ...`.

### D. `fix/providers` — traducción y adaptadores

**Archivos:** `internal/provider/{anthropic,gemini,sse,http,provider}.go` (no `openai.go` genérico ni `config`), `internal/translate/*`, `internal/capability/*`, `tests/{provider,translate,stream_usage}_test.go`, `tests/discovery_test.go`.

- [ ] Gemini `n>1`: rechazar con `unsupported_parameter` (decisión conservadora) o devolver todos los candidates; test que fije la decisión.
- [ ] SSE: comprobar `err` de `readLine` antes del early-return de blank line; test `event:` + frame >8 MiB.
- [x] Timeout de lectura de stream por proveedor (`providers.*.stream_idle_timeout`, default 90 s) y drenaje/cierre de health checks; límite en discovery.
- [ ] Gemini: `cachedContentTokenCount` → `prompt_tokens_details.cached_tokens`; `id` no vacío; `IMAGE_SAFETY` → `content_filter`; `promptFeedback.blockReason` → 200 `content_filter` o 400, no 502; audio output/URL images rechazados explícitamente (o capability `vision_url`).
- [ ] Anthropic: `tool_choice.disable_parallel_tool_use` cuando `parallel_tool_calls=false`; documentar/limitar thinking si no hay round-trip.
- [ ] `parseRetryAfter`: enteros, decimales y HTTP-date; rechazar basura; clamp a 0.
- [x] **SSRF (S3):** `CheckRedirect` deniega todo redirect; `DialContext` resuelve y valida todas las IPs, bloquea loopback/privadas/link-local/metadata y dialea la IP pinneada. Tests de redirect, rebinding, metadata y `allow_private`. Coordinado con C (validación de config) y F (egress NetworkPolicy).
- [ ] Anthropic stream: `index` de tool-call ordinal (no content-block index); ids sintéticos únicos por request (`chatcmpl-<requestID>`). (C7/C8)
- [ ] Capability defaults: no afirmar Vision/Audio/JSONSchema para todo OpenAI; defaults conservadores por tipo/preset + overrides; tests snapshot.
- [ ] Tests: matriz de traducción por campo, SSE, usage, finish reasons, discovery.

**Commits (≈8):** `fix(gemini): reject n>1 ...`, `fix(sse): ...`, `fix(provider): ...`, `fix(anthropic): ...`, `fix(capability): ...`, `test(providers): ...`.

### Reglas de las 4 ramas

- Un agente por worktree; **no** editar archivos de otra rama; si necesita un cambio compartido, lo deja anotado y el lead lo integra.
- Cada commit compila y pasa `go test ./... -race` de su ámbito (como mínimo el paquete tocado + `./tests`).
- No hacer merge, rebase ni push. Al terminar: lista de commits, tests ejecutados y cualquier conflicto previsible.
- Si un fix es demasiado grande, se recorta al caso P1/P2 y se deja el resto documentado; nunca se rompe la compilación.

---

## 6. Fase 3 — Open source, contrato y operación (4 ramas en paralelo)

Parte de `main` tras mergear Fase 2. Sin solape de archivos.

### E. `docs/contract` — OpenAPI, README, ejemplos, conformance

**Archivos:** `api/openapi.yaml`, `redocly.yaml`, `README.md`, `docs/{ARCHITECTURE,ROADMAP,PROVIDERS}.md`, `CHANGELOG.md`, `examples/**`, `tests/conformance/**`, `tests/contract/**` (solo tests de contrato).

- [ ] Sincronizar OpenAPI con handlers: paths, errores, headers, SSE, capabilities, idempotencia, provider genérico; añadir ejemplos.
- [ ] Contrato: `/health/providers` (200+degraded vs 503, documentar `?strict=1`), `PATCH /admin/config` (+409/429/500, `ETag`/`If-Match`), códigos `request_timeout`/`request_too_large`/`provider_auth_error`/499/405, `EmbeddingRequest.additionalProperties:true` + `encoding_format:base64` documentado, `top_k`, `X-RateLimit-*`, ids de stream y tool index. (C1–C8)
- [ ] Vendorizar `api/baseline/openapi.yaml`/tag para que `make openapi-breaking` sea reproducible localmente. (C9)
- [ ] Test que parsee el spec y compare paths/errores/headers con el mux real; permitir `/debug/pprof*`; validación de response con kin-openapi si es viable. (C10)
- [ ] README: matriz real por adaptador (campos ignorados/rechazados), sección “cualquier endpoint OpenAI-compatible”, límites honestos, enlaces a PROVIDERS.
- [ ] `docs/PROVIDERS.md`: presets, auth, paths, Azure, local, troubleshooting; `docs/ARCHITECTURE.md` actualizado.
- [ ] Ejemplos ejecutables: Groq, OpenRouter, Ollama, Azure, genérico; corregir modelos/headers/env obsoletos.
- [ ] Conformance: fake upstream con modos 429/500/stream truncado; un provider genérico en la config de conformance; casos SDK de retry/fallback.
- [ ] CHANGELOG v1.2.0.

**Commits (≈6).**

### F. `feat/deploy` — Helm, dashboards, K8s, Compose, release

**Archivos:** `Dockerfile`, `docker-compose*.yaml`, `deploy/**`, `.github/workflows/{ci,release}.yaml`, `.github/dependabot.yml`, `docs/RUNBOOK.md`, `BENCH.md`, `SECURITY.md` (solo sección deploy), `Makefile` (solo targets docker/deploy).

- [ ] **Release bloqueante:** GHCR debe ir en minúsculas (`ghcr.io/francisco-cor/llm-api-gateway`); `github.repository` conserva mayúsculas y el primer tag falla antes de build/syft/cosign. Añadir `workflow_dispatch` y smoke del binario.
- [ ] **Compose bloqueante:** Redis sin password y publicado en `prod` (permite borrar/resetear budget/rate-limit); añadir `--requirepass`, `redis://:${REDIS_PASSWORD}@...`, `profiles: [dev]` para el 6379 público, `cap_drop`, `read_only`, `no-new-privileges`; no exigir los tres vendors (`OPENAI/ANTHROPIC/GEMINI:?`); resolver el choque de 8080; Grafana/Jaeger en perfiles separados y bind loopback.
- [ ] **K8s bloqueante:** base no aplicable (imagen `llm-api-gateway:latest` + `IfNotPresent`, ServiceMonitor CRD obligatorio, namespaces/labels hardcodeados). Separar `base/` + `overlays/`, `images:` con GHCR/digest, ServiceMonitor en componente opcional, selectores configurables, `Namespace`, probes/grace coherentes, admin loopback o NetworkPolicy real.
- [ ] Helm chart `deploy/helm/llm-api-gateway` (values, probes, HPA, PDB, ServiceMonitor opcional, NetworkPolicy, SA, NOTES, upgrade/rollback).
- [ ] Grafana dashboard JSON + Prometheus alert rules con nombres de job reales (`gateway`, no `llm-api-gateway`), `rule_files`/`alerting`; scrape del service correcto; sin flags OTLP deprecados; provisioning de dashboards.
- [ ] Compose: perfiles `local`/`prod`/`obs`, Ollama opcional, fake upstream para demo, límites reales (`mem_limit`/`cpus`/`pids_limit`), no `deploy.resources` fuera de swarm.
- [ ] CI: kubeconform/helm lint/template, `docker compose config`, timeouts en todos los jobs, integración estricta, `docker` needs completo, OpenAPI↔handler test, dependabot docker, smoke arm64.
- [ ] Release: versión/commit inyectados (`internal/version` + `-version` + `/health`), `VERSION == tag`, multi-arch, `latest` o digest en el manifiesto, checksums y SBOM firmados/atestiguados, naming GHCR en minúsculas.
- [ ] Docker: bases digest-pinned, builder escaneado, labels OCI, healthcheck y shutdown correctos; no hornear `config.yaml` con auth off (usar perfil prod/`config.dev.yaml` montado).
- [ ] RUNBOOK: despliegue Helm, upgrade/rollback, ventana de shutdown (40 s peor caso, 45 s manifiesto), OOM/DNS/provider outage/hot-reload failure, Redis backup, air-gapped; corregir 35 s y queries de alertas inexistentes.

**Commits (≈8).**

### G. `chore/community` — gobernanza y experiencia de contribución

**Archivos:** `CODE_OF_CONDUCT.md`, `GOVERNANCE.md`, `SUPPORT.md`, `CONTRIBUTING.md`, `.editorconfig`, `.github/ISSUE_TEMPLATE/**`, `.github/PULL_REQUEST_TEMPLATE.md`, `.github/CODEOWNERS`, `.devcontainer/**`, `docs/adr/README.md`, `docs/README.md`.

- [ ] Contributor Covenant 2.1 + proceso de reporte.
- [ ] GOVERNANCE: maintainers, lazy consensus, releases, RFC/ADR.
- [ ] SUPPORT: dónde preguntar, qué incluir en un bug, límites de soporte.
- [ ] CONTRIBUTING: cómo añadir un provider (config-only), cómo añadir un adaptador nativo, tests/gates, DCO, versionado.
- [ ] `.editorconfig`, devcontainer, labels y good-first-issues documentados.
- [ ] ADR index + traducción/encabezado inglés de los docs operativos clave (SECURITY/RUNBOOK); mantener español donde aporte.

**Commits (≈5).**

### H. `test/hardening` — cobertura, fuzz, carga

**Archivos:** tests nuevos en `internal/{config,resilience,admin,metrics,proxy}`, `tests/load/**`, `Makefile` (solo targets test/fuzz/bench), `docs/BENCH.md` si se mide.

- [ ] Tests in-package para config (presets/validación), resilience (circuit/retry/hedge), admin (ETag/auth/persistencia), metrics, proxy básico.
- [ ] Readiness drain 503; OpenAPI↔handlers; `PropagateRetryAfter`; SSE oversize.
- [ ] Fuzz: `ChatMessage.UnmarshalJSON`, `sseReader.Next`, config loader (sin pánico, con límites).
- [ ] k6 runnable contra fake upstream con thresholds y resultados publicados (hardware/fecha/comando).
- [ ] Subir floor de cobertura a 65 % y reportar por paquete; `-shuffle=on -count=2` en CI (coordinar con F).
- [ ] Benchmarks actualizados solo si se ejecutan.

**Commits (≈5).**

---

## 7. Fase 4 — Integración, validación y cierre

1. **Merge ordenado:** Fase 1 → A/B/C/D (secuencial, `--no-ff`) → E/F/G/H. Resolver conflictos a mano; nunca aceptar “ours/theirs” a ciegas.
2. **Validación después de cada merge:** `go vet`, `go test -race`, lint, `make openapi-lint`, conformance; integración Redis real con `REQUIRE_REDIS=1` y **cero SKIPs**.
3. **Revisión final del diff:** buscar secretos, `TODO`, código muerto, cambios accidentales en `.gitignore`/artefactos, imports del módulo viejo.
4. **Versionado:** `VERSION` → `v1.2.0`; CHANGELOG con secciones Added/Changed/Fixed/Security; `gateway -version` imprime versión/commit.
5. **Higiene:** borrar worktrees y ramas mergeadas; `.audit/` no se commitea; `HANDOFF.md`/`AUDITORIA` siguen ignorados; árbol limpio.
6. **Informe final:** tabla de commits, gates ejecutados, hallazgos cerrados y pendientes con motivo.

### Criterios de éxito globales

- [ ] Añadir un proveedor OpenAI-compatible es solo YAML; probado con al menos 4 presets + Azure + local.
- [ ] Los 12 riesgos de §2.2 tienen test de regresión o decisión documentada.
- [ ] `go test ./... -race -shuffle=on` verde; lint 0; OpenAPI 0 problemas; conformance Python+Node verde.
- [ ] Integración Redis verde con `REQUIRE_REDIS=1` y 0 SKIPs.
- [ ] `helm template`/`kubeconform` limpios; compose local arranca sin claves de los tres vendors.
- [ ] Admin: PATCH no escribe secretos, funciona en config read-only (o reporta `persisted:false`), y no hay 500.
- [ ] Repo con COC/GOVERNANCE/SUPPORT; módulo alineado con el repo; release con versión real.
- [ ] ≥40 commits atómicos en `main`, todos con test o justificación.

---

## 8. Mapa de commits (objetivo, ~50)

| Fase | Rama | Commits |
|---|---|---|
| 1 | `feat/generic-providers` | 9 |
| 2A | `fix/core-proxy` | 8 |
| 2B | `fix/state` | 8 |
| 2C | `fix/control-plane` | 10 |
| 2D | `fix/providers` | 8 |
| 3E | `docs/contract` | 6 |
| 3F | `feat/deploy` | 8 |
| 3G | `chore/community` | 5 |
| 3H | `test/hardening` | 5 |
| 4 | `main` | merges + CHANGELOG/VERSION + fixes de integración (~5) |

**Total: ~72 commits** (mínimo aceptable 40; los commits de una rama pueden agruparse si un cambio no se separa limpiamente, nunca partir un cambio en commits que no compilan).

---

## 9. Riesgos y mitigaciones

| Riesgo | Probabilidad | Mitigación |
|---|---|---|
| El cambio de config rompe configs existentes | Media | Tests de carga de los 3 YAML del repo + `KnownFields`; defaults resueltos; no renombrar claves existentes. |
| Conflictos entre ramas paralelas | Media | Ownership de archivos por rama; Fase 1 primero; merges secuenciales; `git worktree` separados. |
| El renombrado de módulo genera ruido enorme | Alta | Commit mecánico aislado al inicio; `gofmt`/`goimports`; grep final del path viejo. |
| Los fixes de admin rompen tests existentes | Alta | Actualizar tests que codifican el comportamiento viejo (`tests/admin_test.go`); el PATCH debe seguir aplicando en memoria. |
| El agente de implementación se desvía | Media | Prompt con archivos permitidos, commits y tests; lead revisa diff y ejecuta gates. |
| Redis de integración no disponible | Media | Contenedor 6380 propio; `REQUIRE_REDIS=1`; el test falla si no hay Redis, no se salta. |
| Exceso de alcance | Alta | P1/P2 primero; lo demás se documenta como pendiente en ROADMAP/CHANGELOG, no se implementa a medias. |
| Seguridad del provider genérico | Media | Validación de headers/paths/query; auth header gana; redacción admin; SSRF estricto conservado; tests. |

---

## 10. Anexo A — Contrato de configuración del provider genérico

```yaml
providers:
  groq:
    preset: groq                 # opcional; rellena type/base_url/auth/paths
    api_key: ${GROQ_API_KEY}
    models: [llama-3.3-70b-versatile]
    capabilities:
      default: {tools: true, json_object: true}

  local:
    preset: ollama
    models: [qwen2.5-coder:7b]   # sin api_key ni allow_private en loopback

  corp:
    type: openai-compatible
    base_url: https://llm.corp.example/v1
    api_key: ${CORP_KEY}
    auth: {type: header, header: X-Api-Key, scheme: ""}
    headers: {X-Org: platform}
    query: {api-version: "2024-10-21"}
    paths:
      chat: /chat/completions
      embeddings: /embeddings
      models: /models
      health: /models
    timeout: 45s

  azure:
    preset: azure
    base_url: https://corp.openai.azure.com
    api_key: ${AZURE_OPENAI_KEY}
    models: [gpt-4o-deploy]
    query: {api-version: "2024-10-21"}
```

Reglas: `type` explícito > preset > nombre (`openai|anthropic|gemini`) > `openai-compatible`; `auth.type: none` permite keyless; `paths.models: ""` desactiva discovery; `{model}` se URL-escapa; `headers`/`query` se redactan en admin; los errores de validación listan los valores soportados.

## 11. Anexo B — Presets

| preset | tipo | base_url | auth |
|---|---|---|---|
| openai | openai | `https://api.openai.com/v1` | bearer |
| anthropic | anthropic | `https://api.anthropic.com` | x-api-key nativo |
| gemini | gemini | `https://generativelanguage.googleapis.com/v1beta` | x-goog-api-key nativo |
| groq | openai-compatible | `https://api.groq.com/openai/v1` | bearer |
| deepseek | openai-compatible | `https://api.deepseek.com/v1` | bearer |
| openrouter | openai-compatible | `https://openrouter.ai/api/v1` | bearer |
| together | openai-compatible | `https://api.together.xyz/v1` | bearer |
| fireworks | openai-compatible | `https://api.fireworks.ai/inference/v1` | bearer |
| mistral | openai-compatible | `https://api.mistral.ai/v1` | bearer |
| xai | openai-compatible | `https://api.x.ai/v1` | bearer |
| ollama | openai-compatible | `http://127.0.0.1:11434/v1` | none |
| vllm | openai-compatible | `http://127.0.0.1:8000/v1` | none |
| lmstudio | openai-compatible | `http://127.0.0.1:1234/v1` | none |
| llamacpp | openai-compatible | `http://127.0.0.1:8080/v1` | none |
| azure | openai-compatible | requiere `base_url` | header `api-key`, query `api-version`, paths `/openai/deployments/{model}/...` |

Los presets **no** incluyen modelos, precios ni claves. Los defaults de capacidad de un preset son conservadores y se pueden sobrescribir por modelo/glob.

---

**Estado:** plan aprobado para ejecución. Siguiente paso: crear worktrees y lanzar Fase 1.

---

## 12. Estado de ejecución (2026-11-29)

**Rondas de auditoría:** 9 áreas auditadas (data plane, providers, estado, control, contrato, calidad, generalización, seguridad, ops) con 6 informes completos y 3 pasadas cortas; los hallazgos se volcaron en §2 y en las fases.

**Implementación (59+ commits sobre `db9adcb`):**

- [x] Fase 1 — proveedor genérico, presets, config `type/auth/headers/query/paths`, keyless local, Azure, adaptador configurable, factory determinista, capacidades por tipo/preset, decodificación tolerante, redacción admin.
- [x] Fase 2A — single-flight independiente del líder, breaker al final del stream, timeouts SSE, fallback de embeddings, billing con usage, readiness/coalesced.
- [x] Fase 2B — `top_k` en caché, commit de budget idempotente, lease de idempotencia, tamaño base64, integración estricta, límites de buckets/anonymous.
- [x] Fase 2C — PATCH en memoria, `trusted_proxies`, pepper atómico, reload Redis/estado más nuevo, CORS, admin HTTP, sampler/buckets, validación insegura.
- [x] Fase 2D — Gemini `n>1`, SSE oversize, timeouts de lectura, cached tokens/IDs/finish/safety, Anthropic parallel_tool_calls+tool ordinals, Retry-After.
- [x] Fase 3F — Helm, dashboards, reglas Prometheus, compose Redis/observabilidad, release GHCR lowercase/firma, versión inyectada, CI más estricta.
- [x] Fase 3G — COC, GOVERNANCE, SUPPORT, editorconfig, ADR index, guía de providers, ejemplos.
- [x] Fase 3E — OpenAPI sincronizado (admin/health/embeddings/errores), README/proveedores, test de drift de rutas y conformance Python+Node verde con upstream falso.
- [x] Fase 3H (parcial) — fuzz de mensajes/SSE, tests de resiliencia, contrato, cobertura 69.9 % (>65 %).

**Validación ejecutada en `main`:**

| Gate | Resultado |
|---|---|
| `go vet ./...` + `go test ./... -race -shuffle=on` | verde (22 paquetes) |
| `golangci-lint v2.15.0` | 0 issues |
| `go test -tags=integration` con `REQUIRE_REDIS=1` (Redis propio, 0 SKIPs) | verde |
| Cobertura `-coverpkg=./...` | 69.9 % (floor 65) |
| Redocly `lint --max-problems 0` | válido |
| oasdiff breaking vs `origin/main` | sin cambios incompatibles |
| Smoke e2e de provider genérico (chat + embeddings) | 200 y `X-Gateway-Provider: conformance-generic` |
| `helm lint --strict` + `helm template` + kubeconform | verde |
| `docker compose config` | válido con envs de producción |
| actionlint | verde |
| Links Markdown | 0 roto |
| `gateway -version` con ldflags | `v1.2.0`/commit |
| Conformance SDK oficial Python + Node (fake upstream) | verde (chat, stream, tools, embeddings, models, 404, idempotencia) |

**Ronda 2026-11-29 — cierre de pendientes:** se implementaron el ledger append-only en Postgres (writer asíncrono, migraciones, idempotencia y métricas), la sanitización de JSON Schema para Gemini, `providers.*.stream_idle_timeout`, `X-RateLimit-Limit/Remaining/Reset` en respuestas 200 y 429, y SSRF con DNS pinning + redirects denegados. Tests: `internal/translate/schema_test.go`, `internal/provider/ssrf_test.go`, `internal/ledger/*_test.go`, `tests/integration/ledger_test.go` y aserciones de headers en `internal/proxy/middleware_test.go`.

**Ronda 2026-11-29 (segunda) — control plane:** Postgres opt-in con `tenants`, `api_keys`, `audit_log` y `control_plane_state.revision`; CRUD admin de tenants y keys (create/list/revoke/rotate), hashes SHA-256 y plaintext solo en la respuesta de alta; snapshot de credenciales en `auth.Store` y polling de revisión para propagación multi-réplica (≤ `control_plane.reload_interval`, 5 s por defecto). Tests: `tests/integration/controlplane_test.go`, `tests/admin_controlplane_test.go`, `internal/auth/store_test.go` y validación/reload en `internal/config/validation_test.go`.

**Ronda 2026-11-29 (tercera) — automatizables:** rotación de keys con `?overlap` (≤24 h, `previous_key_retires_at`) y reconciliación periódica ledger↔budget (`internal/ledger/reconcile.go`, `budget.UsageSnapshot`, `ledger.UsageByTenant`, métricas de drift y alerta `LedgerBudgetDrift`). Tests: `internal/ledger/reconcile_test.go`, `internal/budget/budget_test.go`, integración Redis/Postgres y admin.

**Pendiente / no incluido en esta ronda:** CRUD/versionado de proveedores, rutas y configuración; propagación de configuración (no solo claves) entre réplicas; cuotas por tenant/modelo contra el ledger; reparación automática de contadores (la reconciliación solo alerta); y una pasada de conformance en CI sobre un runner estándar (localmente pasa con una caché npm escribible).
