# Plan de implementación — LLM-API-Gateway v1.3.0 (ronda 2026-12-01)

**Base auditada:** `main` @ `e232acc` (v1.2.0) · **Objetivo:** cerrar los fallos de la segunda
auditoría, endurecer el camino de identidad/dinero y dejar los gates de despliegue verificables.
**Informes completos:** `.audit/round2/A-dataplane.md` (data plane, provider, translate, contrato) y
`.audit/round2/B-control.md` (estado, control, seguridad, operación). Ambos están gitignored.

Este documento es el contrato de ejecución: fases, ramas, propiedad de archivos, commits y criterios de
aceptación. Cada fase se ejecuta con **máximo dos subagentes en paralelo**, cada uno en su
`git worktree` y su rama local; el lead mergea a `main` en orden y valida cada merge.

---

## 0. Resumen ejecutivo

La ronda 1 (v1.1.1 → v1.2.0) cerró casi todo su backlog. Esta ronda encuentra **lo que el arreglo en
código no cubrió**, más tres defectos nuevos:

1. **P1 — crash de proceso:** el sanitizador de JSON Schema de Gemini muta el `ChatRequest` compartido;
   con `hedge` y dos proveedores Gemini concurrentes, Go aborta con `concurrent map iteration and map
   write`. Sin concurrencia corrompe el schema que después recibe un fallback OpenAI.
2. **P1 — pérdida de dinero/auditoría:** la unique global `(tenant, idempotency_key)` del ledger mata
   eventos facturables legítimos (reintento tras TTL, chat vs embeddings, cache-hit con coste 0).
3. **P1 — DoS de autenticación en despliegue:** el throttle 401 sigue bloqueando antes de validar la key
   y `server.trusted_proxies` no está en ningún perfil ni documento; detrás de ingress-nginx, 20 fallos
   anónimos/min bloquean a todos los tenants.

Además hay 9 P2 verificables: timeout de primer chunk liquidado como cancelación (sin fallback ni
breaker), errores de traducción del fallback que enmascaran el 5xx primario, presupuesto de hedge de 9 s,
facturación con el modelo pedido en vez del efectivo, cache-write tokens sin tarifar, CI sin Postgres,
alertas que nunca disparan en Helm, tracing desactivado con UID arbitrario y `docker compose` roto en
clon limpio.

**Resultado esperado:** los P1 quedan cubiertos por tests de regresión; los P2 se cierran o se documentan
con una decisión explícita; el repo gana un gate de despliegue en CI, un helper único de identidad y una
pasada de verdad documental. Estimación: **~45-55 commits atómicos** en 9 ramas.

---

## 1. Línea base verificada (2026-12-01, Docker `golang:1.26`)

| Gate | Resultado |
|---|---|
| `go vet ./...` | limpio |
| `go test ./... -count=1 -shuffle=on` | verde salvo `internal/tracing` y 2 tests de `tests` **solo** con un UID sin entrada en `/etc/passwd` (bug real H7, no artefacto del entorno) |
| `golangci-lint v2.15.0 run ./...` | 0 issues |
| Cobertura (`-coverpkg=<módulo>/...`) | 66.7 % (floor CI 65 %) |
| `helm lint --strict` + `helm template` + `kubeconform -strict` | verde (5/5 recursos) |
| `promtool check rules` | verde (22 reglas) |
| `actionlint` | verde |
| `docker compose config` | **falla** sin `.env` (H8) |
| Árbol git | limpio; `main` == `origin/main`; sólo tag `v1.0.0` (VERSION dice `v1.2.0`) |

Go no está instalado en el host. Todos los comandos se ejecutan en Docker con los cachés del repo:

```bash
cd /mnt/ssd1tb/GitHub/LLM-API-Gateway
docker run --rm -v "$PWD":/src -w /src -u "$(id -u):$(id -g)" \
  -e HOME=/src/.tools -e GOPATH=/src/.tools/gopath -e GOMODCACHE=/src/.tools/gomodcache \
  -e GOCACHE=/src/.tools/gocache -e GOFLAGS=-buildvcs=false -e GOTOOLCHAIN=local \
  golang:1.26 sh -c 'go vet ./... && go test ./... -race -count=1 -shuffle=on'
```

---

## 2. Hallazgos que justifican el plan

Severidad: **P0** para release, **P1** bug serio/dinero/seguridad, **P2** mejora importante,
**P3** nice-to-have. Detalle, evidencia reproducida y fixes en `.audit/round2/`.

| # | Sev | Área | Hallazgo | Archivo clave |
|---|---|---|---|---|
| A1 | **P1** | translate/concurrencia | El sanitizador Gemini muta el request compartido: crash del proceso con hedge + 2 Gemini; corrupción de schema en fallback/reintento | `internal/translate/schema.go` |
| H2 | **P1** | ledger/dinero | Unique global `(tenant, idempotency_key)` + `ON CONFLICT DO NOTHING` descarta eventos facturables | `migrations/0001_usage_events.sql`, `internal/ledger/postgres.go` |
| H1 | **P1** | auth/despliegue | Throttle 401 bloquea antes de validar la key; `trusted_proxies` no está desplegado ni documentado → lockout de todos los tenants tras ingress | `internal/auth/middleware.go`, perfiles |
| A2 | P2 | SSE/resiliencia | Timeout de primer chunk se liquida como `cancel`: ni fallback ni `RecordFailure`; 504 sin abrir circuito | `internal/proxy/handler.go` |
| A3 | P2 | fallback/compat | Un `translate.Error` del fallback enmascara el 5xx del primario con 400 | `internal/proxy/handler.go`, `errors.go` |
| A4 | P2 | hedge | Presupuesto del hedge = `retry.max_delay*2+5s` (9 s): mata completions normales | `internal/proxy/handler.go` |
| A5 | P2 | billing | El coste no-stream usa el modelo pedido, no el efectivo del fallback (el stream sí) | `internal/proxy/handler.go` |
| H4 | P2 | billing | `cache_creation_input_tokens` no existe en `Usage`; cache-write siempre se cobra como input | `types`, `translate/anthropic.go`, `pricing` |
| H3 | P2 | ledger/ops | Cola llena, fallo de batch o SIGTERM descartan eventos sin dead-letter reconstruible | `internal/ledger/ledger.go` |
| H5 | P2 | CI | CI solo levanta Redis: control plane y ledger Postgres se SKIPean | `.github/workflows/ci.yaml` |
| H6 | P2 | observabilidad | Reglas filtran `job=~"gateway(-prod)?"`; el chart no renderiza `PrometheusRule` ni fija `jobLabel` → alertas inexistentes | `deploy/prometheus`, `deploy/helm` |
| H7 | P2 | tracing | `resource.WithProcess()` aborta `Init` si el UID no está en `/etc/passwd`; tracing queda no-op | `internal/tracing/tracing.go` |
| H8 | P2 | operación | `docker compose config/up` falla en clon limpio por variables `:?` del perfil prod; RUNBOOK no copia `.env` | `docker-compose.yaml`, `docs/RUNBOOK.md` |
| H9 | P2 | seguridad | `/metrics` público en :8080 expone proveedores/modelos/costes | `cmd/gateway/main.go`, `internal/auth` |
| H10 | P2 | identidad | Con auth off, budget/ledger/idempotencia confían en `X-Tenant-ID`; rate limit cae a `Authorization` del cliente (buckets infinitos) | `proxy/*`, `idempotency` |
| A6 | P3 | CORS | `proxy.CORS` duplicado y divergente del desplegado | `internal/proxy/middleware.go` |
| A7 | P3 | idempotencia | El replay reescribe `X-Request-ID` con el de la petición original | `internal/idempotency/middleware.go` |
| A8 | P3 | caché | `SetCacheMaxTTL(0)` documenta "sin tope" pero aplica 24 h | `internal/proxy/handler.go` |
| A9 | P3 | contrato | OpenAPI no documenta 405/500 y los `type` de 404/provider difieren del código | `api/openapi.yaml`, `errors.go` |
| A10 | P3 | docs | README promete "fallback nunca pierde capacidad" y `seed/logprobs/n` universales | `README.md` |
| H11 | P3 | config/docs | La doc dice que los campos restart-only "se rechazan"; el código los revierte en silencio | `config.yaml`, `RUNBOOK.md` |
| H12 | P3 | docs | README/SECURITY/ROADMAP aún dicen "no hay control plane/ledger/reconciliación" | varios |
| H13 | P3 | deploy/seguridad | Admin escucha en `0.0.0.0` en K8s/Helm; NetworkPolicy depende de una etiqueta que no se crea | `deploy/k8s`, `deploy/helm` |
| H14 | P3 | control plane | `RotateKey` puede heredar un `expires_at` ya vencido y emitir una key muerta | `internal/controlplane/controlplane.go` |
| H15 | P3 | observabilidad | La etiqueta `model` de `gateway_cost_usd_total` usa el string del cliente; con globs no está acotada | `internal/proxy/handler.go`, `metrics` |
| H16 | P3 | hardening | `X-Request-ID` se refleja y se registra sin validar (1 MB, caracteres raros) | `internal/proxy/middleware.go` |
| H17 | P3 | contrato/build | `info.version` de OpenAPI sigue en 1.1.1; VERSION sin tag; Dockerfile sin digests; Dependabot sin ecosistema docker | `api/openapi.yaml`, `VERSION`, `Dockerfile` |
| H18 | P3 | release/docs | RUNBOOK propone alertas con nombres de job/métricas inexistentes; CHANGELOG dice "8 direct modules" (son 10) | `docs/RUNBOOK.md`, `CHANGELOG.md` |

---

## 3. Decisiones rectoras de esta ronda

1. **Primero el crash y el dinero.** A1, H2 y H1 se mergean antes que cualquier mejora.
2. **Una sola fuente de identidad.** Nuevo paquete `internal/tenant`: el tenant autenticado vive en el
   contexto; sin auth es `anonymous`. `X-Tenant-ID` deja de ser autoridad. Rate limit sin auth se ancla
   al peer (`RemoteAddr`), no a credenciales del cliente.
3. **Errores honestos.** Un fallo del primario nunca se convierte en 4xx por culpa de la traducción de un
   fallback; un timeout de primer chunk es fallo de proveedor (abre breaker e intenta fallback) y solo es
   504 si todos los candidatos expiran.
4. **Dinero con el modelo efectivo.** `dispatch` devuelve el modelo remapeado; pricing, métricas y ledger
   usan ese modelo y, cuando exista, el split de cache read/write de Anthropic.
5. **Sin fallbacks silenciosos nuevos.** Ledger: dead-letter observable + métrica; tracing: nunca abortar
   por un detector de recurso; alertas: renderizadas por Helm y validadas con `promtool`.
6. **Gates reproducibles.** `make deploy-validate` (helm/kubeconform/promtool/compose/actionlint) y job de
   CI; integración Postgres real con `REQUIRE_POSTGRES=1`; el fallo de un gate no puede ser un SKIP.
7. **Compatibilidad hacia atrás.** `config.yaml`, `config.dev.yaml` y `config.prod.yaml` siguen cargando;
   los campos nuevos son opcionales. `X-Tenant-ID` sigue aceptándose en CORS pero se ignora.
8. **Un commit = un cambio coherente + test.** Conventional Commits en inglés; docs en español donde ya
   lo están.
9. **Nada se declara medido sin ejecutarlo.** La cobertura, el número de módulos y las alertas se
   actualizan al final con la medición de esta ronda.

---

## 4. Fases, ramas y reparto

Cada rama parte de `main` **después** de mergear la fase anterior. Los worktrees viven en
`.worktrees/` (ignored). Ningún agente hace merge ni push: el lead integra.

### Fase 0 — Preparación (lead)

- Commit del plan (`docs(plan): add the v1.3 hardening implementation plan`).
- Crear worktrees/ramas de la fase 1.
- Criterio: `git status` limpio en `main`; el plan es el único cambio.

### Fase 1 — Crítico (2 ramas en paralelo)

#### 1A. `fix/gemini-schema` — A1 (crash)

**Worktree:** `.worktrees/w1-schema` · **Archivos:** `internal/translate/schema.go`,
`internal/translate/schema_test.go` (o `strict_test.go`), y nada más.

- Copia profunda del schema antes de sanitizar (`json.Marshal`/`Unmarshal` a un mapa nuevo, o clonador
  recursivo) y devolver siempre un mapa nuevo. `node` no debe mutar la entrada.
- Tests: no mutación con `$schema`, `additionalProperties:false`, `$defs/$ref`, `oneOf`, `examples`;
  concurrencia (8 goroutines × 100) bajo `-race`; schema equivalente post-sanitizado.
- **Commits (2):**
  - `fix(gemini): sanitize a deep copy of tool schemas`
  - `test(translate): prove gemini schema sanitizing is immutable and race-free`
- **Aceptación:** `go test -race ./internal/translate/... ./internal/proxy/... ./tests -run 'Gemini|Schema|Audit'`
  verde; el test de reproducción `TestAudit_ToGeminiStrictSharedRequestRace` deja de fallar cuando se
  añade a la rama (o se replica su escenario).

#### 1B. `fix/identity` — H10 + H16

**Worktree:** `.worktrees/w1-identity` · **Archivos:** `internal/tenant/` (nuevo),
`internal/auth/middleware.go`, `internal/proxy/{handler,embeddings,ledger,middleware}.go`,
`internal/idempotency/middleware.go`, `internal/proxy/middleware_test.go`,
`internal/idempotency/middleware_test.go`, `tests/{handler,auth,observability}_test.go`.

- `internal/tenant`: `Anonymous`, `WithContext`, `FromContext`, `OrAnonymous`; clave de contexto privada.
- Auth: guarda el tenant con `tenant.WithContext`; `TenantFromContext` delega (compatibilidad).
  Con auth desactivada no hay tenant en contexto.
- Proxy: budget de chat/embeddings, `ledger.Event.Tenant` y `ResolveScoped` usan
  `tenant.OrAnonymous(r.Context())`. `Logging` toma el tenant del contexto.
- Rate limit: identidad = tenant autenticado; si no hay, `remoteHost(r.RemoteAddr)`. Nunca
  `Authorization` del cliente.
- Idempotencia: `tenant.OrAnonymous`; el header deja de ganar.
- H16: validar `X-Request-ID` con `^[A-Za-z0-9._:-]{8,128}$`; si no, generar uno nuevo y devolverlo.
- Tests: spoof de `X-Tenant-ID` con auth off no crea budget/ledger/idempotencia de la víctima; 100
  `Authorization` distintos con burst 1 ⇒ 1 admitido; request-id inválido reemplazado.
- **Commits (5-6):**
  - `feat(tenant): add authenticated tenant context`
  - `fix(proxy): resolve budget and ledger identity from auth context`
  - `fix(ratelimit): key unauthenticated traffic by peer, not by client credentials`
  - `fix(idempotency): scope replay keys to the authenticated tenant`
  - `fix(proxy): validate X-Request-ID before echoing it`
  - `test(identity): cover spoofing, anonymous accounting and request-id handling`
- **Aceptación:** `go test -race ./internal/{tenant,auth,proxy,idempotency}/... ./tests -count=1` verde;
  los comentarios de `budget.go`/`token_bucket.go` sobre deuda de identidad se actualizan o eliminan.

### Fase 2 — Data plane y ledger (2 ramas en paralelo)

#### 2A. `fix/dataplane` — A2, A3, A4, A5, A6, A7, A8, A9

**Worktree:** `.worktrees/w2-dataplane` · **Archivos:** `internal/proxy/{handler,errors,middleware}.go`,
`internal/idempotency/middleware.go`, `internal/config/config.go` (+ tests de config),
`internal/resilience/{hedge,retry}.go` si hace falta, `cmd/gateway/{cors,main}.go`,
`api/openapi.yaml`, `tests/{handler,stream_usage,observability,config}_test.go`, `tests/contract/*`.

- **A2:** distinguir cancelación del cliente (`ctx.Err() != nil`) de `firstCtx` vencido; convertir el
  timeout en `ProviderError` retryable ⇒ `RecordFailure` + fallback; conservar 504 cuando **todos** los
  candidatos expiran (`streamFirstChunkTimeout`, test existente).
- **A3:** guardar el primer error retryable del primario; si ninguna rama tuvo éxito y el error final es
  de traducción/capacidad, devolver el error primario (502/429), nunca 400. Igual en hedge.
- **A4:** `resilience.hedge.timeout` (YAML, default 60 s, validado >0 y ≤ `server.write_timeout` o
  documentado), usado en `dispatchHedge` en lugar de `max_delay*2+5s`; tests de 1 s ⇒ 504 y 20 s ⇒ 200.
- **A5:** `dispatch` devuelve `effectiveModel`; usarlo en `chatCostUSD`, `ObserveCost` y
  `ledger.Event.Model` (stream y no-stream coherentes). Log `model.effective`.
- **A6:** una sola allowlist exportada `proxy.AllowedCORSHeaders`; `cmd/gateway/cors.go` la consume;
  eliminar `proxy.CORS` (código muerto) y mover sus tests al CORS real en `cmd/gateway/main_test.go`.
- **A7:** excluir `X-Request-ID` de `skipHeader`; test de replay con IDs distintos.
- **A8:** `SetCacheMaxTTL(0)` = sin tope (coherente con `cache.ClampTTL` y el comentario); el default se
  fija en el constructor. Test con `X-Cache-TTL: 100h`.
- **A9:** documentar 405/500 en chat/embeddings y alinear los `type` de los ejemplos 404/provider con
  `mapDispatchError` (o cambiar el código si se prefiere el `type` documentado).
- **Commits (8-10):** un `fix(...)` por hallazgo + `test(proxy)`.
- **Aceptación:** `go test -race ./internal/proxy/... ./internal/idempotency/... ./cmd/... ./tests -count=1`
  verde; los cuatro repros de `.audit/round2/A-dataplane.md` se añaden como tests permanentes.

#### 2B. `fix/ledger` — H2 + H3

**Worktree:** `.worktrees/w2-ledger` · **Archivos:** `migrations/` (nueva migración),
`internal/ledger/*`, `internal/ledger/*_test.go`, `tests/integration/ledger_test.go`,
`internal/metrics/metrics.go` (solo si hace falta una etiqueta), `deploy/prometheus/rules/gateway.yaml`,
`docs/RUNBOOK.md` §4.12/§4.14.

- **H2:** nueva migración que elimina `usage_events_idempotency_idx`; la idempotencia de escritura queda
  en `event_id`. Si se quiere dedupe por petición, columna con índice parcial temporal y métrica de
  deduplicados; nunca `ON CONFLICT DO NOTHING` silencioso. Añadir contador de conflictos absorbidos.
- **H3:** al descartar un evento (cola llena, batch agotado, shutdown), registrar el evento completo
  (JSON acotado) como dead-letter y métrica `gateway_ledger_events_total{result="deadletter"}`; alerta
  nueva en las reglas; procedimiento de replay en RUNBOOK.
- Tests de integración: misma `(tenant, idempotency_key)` en chat y embeddings ⇒ 2 filas; mismo
  `event_id` ⇒ 1 fila; sink que falla ⇒ dead-letter observable.
- **Commits (3-4):**
  - `fix(ledger): stop dropping billable events on the idempotency index`
  - `feat(ledger): write a bounded dead-letter record before dropping an event`
  - `ops(alerts): alert on ledger dead letters`
  - `test(ledger): cover duplicate idempotency keys and dead letters`
- **Aceptación:** integración Postgres real (`LEDGER_POSTGRES_URL`, `REQUIRE_POSTGRES=1`) verde; la
  migración aplica sobre una base ya migrada con datos.

### Fase 3 — Facturación y operación (2 ramas en paralelo)

#### 3A. `fix/billing` — H4 + H15

**Worktree:** `.worktrees/w3-billing` · **Archivos:** `internal/types/types.go`,
`internal/translate/anthropic.go`, `internal/provider/{anthropic,openai,gemini}.go`,
`internal/proxy/{handler,router}.go`, `internal/pricing/*`, `internal/metrics/metrics.go`,
tests de translate/provider/pricing/handler.

- **H4:** `CacheCreationTokens` en `PromptTokensDetails`/`Usage`; mapear
  `cache_creation_input_tokens` en Anthropic (stream y no-stream); pasar el split a
  `pricing.ChatWithCacheTokens`; no restar dos veces; tests de tabla por adaptador y USD esperado.
- **H15:** etiquetar `gateway_cost_usd_total` con el modelo configurado que casó (o el patrón), no con el
  string libre del cliente cuando hay glob/regex; test de cardinalidad acotada; documentar el label.
- **Commits (4):**
  - `feat(usage): carry anthropic cache-write tokens`
  - `fix(pricing): price cache writes at the cache-write rate`
  - `fix(metrics): bound the model label for glob-routed models`
  - `test(billing): cover cache write splits and model label cardinality`
- **Aceptación:** `go test -race ./internal/{types,translate,provider,pricing,proxy}/... ./tests` verde.

#### 3B. `chore/ops-ci` — H5, H6, H7, H8, deploy validation, digests, dependabot

**Worktree:** `.worktrees/w3-ops` · **Archivos:** `.github/workflows/ci.yaml`, `Makefile`,
`deploy/helm/**`, `deploy/k8s/**` (solo manifests de observabilidad), `deploy/prometheus/**`,
`docker-compose*.yaml`, `Dockerfile`, `.github/dependabot.yml`, `internal/tracing/*`,
`internal/tracing/tracing_test.go`, `docs/RUNBOOK.md` (solo quickstart/observabilidad).

- **H5:** servicio `postgres:16-alpine` en el job de integración + `LEDGER_POSTGRES_URL`/`POSTGRES_URL` +
  `REQUIRE_POSTGRES=1`; `make test-integration` documenta/levanta Postgres o falla claro.
- **H6:** `jobLabel`/relabeling en el `ServiceMonitor` para fijar `job="gateway"`; template
  `prometheusrule.yaml` que renderice las reglas con `prometheusRule.enabled`; alinear la regex de las
  reglas; validar con `promtool`.
- **H7:** construir el resource sin `WithProcess()` completo (detectores PID/ejecutable/host) y, si un
  detector falla, instalar igualmente el `TracerProvider`; test con proveedor de owner que falla.
- **H8:** separar `docker-compose.prod.yaml` (o `${VAR:-}` + validación al arrancar el perfil) para que
  `docker compose config -q` pase en clon limpio; RUNBOOK §2 con `cp .env.example .env`.
- **Gate de despliegue:** job `deploy-validate` con `helm lint --strict`, `helm template` +
  `kubeconform -strict`, `promtool check rules`, `docker compose config -q`, `actionlint` y `shellcheck`;
  target `make deploy-validate`.
- **Digests/dependabot:** pin de `golang:1.26-alpine` y `alpine:3.21` por digest (resueltos, no
  inventados); ecosistema `docker` en Dependabot; `.dockerignore` revisado.
- **Commits (7-9):** `ci(postgres)`, `feat(helm): render prometheus rules`, `fix(observability): align
  service monitor job`, `fix(tracing): tolerate uid-less resource detection`, `fix(compose)`,
  `ci(deploy): validate helm/kubeconform/promtool/compose`, `build(docker): pin base images by digest`,
  `chore(deps): track docker base images`.
- **Aceptación:** los gates nuevos pasan en local con los binarios de `.tools/bin` y con Docker;
  `helm template --set serviceMonitor.enabled=true --set prometheusRule.enabled=true` valida con
  kubeconform.

### Fase 4 — Auth, admin y control plane (2 ramas en paralelo)

#### 4A. `fix/auth-throttle` — H1 + H11 + H13

**Worktree:** `.worktrees/w4-auth` · **Archivos:** `internal/auth/middleware.go`,
`internal/admin/server.go`, `config.yaml`, `config.prod.yaml`, `config.dev.yaml` (comentarios),
`deploy/k8s/{configmap,networkpolicy}.yaml`, `deploy/helm/llm-api-gateway/{values.yaml,NOTES.txt}`,
`docs/{RUNBOOK,SECURITY,ARCHITECTURE}.md`, `tests/auth_test.go`, `tests/admin_test.go`.

- **H1:** mover la comprobación de bloqueo **después** de validar la credencial: una key válida nunca
  recibe 429 por fallos ajenos; los fallos inválidos siguen contando y bloqueándose. Mismo criterio en el
  admin. Añadir `server.trusted_proxies` a los tres perfiles (comentado con ejemplo de CIDR de ingress),
  ConfigMap de K8s y values del chart; documentar en RUNBOOK/SECURITY.
- **H11:** corregir la doc de reload ("se aplica el resto y se reportan campos diferidos") en
  `config.yaml`, RUNBOOK y ARCHITECTURE; exponer los warnings ya existentes sin prometer errores.
- **H13:** admin en `127.0.0.1` por defecto en K8s/Helm (Service admin opcional, documentado con
  `kubectl port-forward`); NetworkPolicy con selector de namespace del release o ejemplo etiquetado.
- Tests: 20 fallos del cliente A no bloquean la key válida del cliente B (con proxy de confianza);
  XFF spoofeado se ignora sin `trusted_proxies`; admin igual.
- **Commits (4-5):** `fix(auth): never throttle a valid credential for another client's failures`,
  `feat(config): ship and document trusted_proxies`, `fix(admin): bind the control plane to loopback by
  default`, `docs(runbook): correct reload and auth-throttle semantics`.
- **Aceptación:** `go test -race ./internal/auth/... ./internal/admin/... ./tests -count=1` verde;
  `helm template` no renderiza `0.0.0.0` para el admin sin opt-in.

#### 4B. `fix/control-security` — H9 + H14

**Worktree:** `.worktrees/w4-control` · **Archivos:** `internal/config/config.go` (+tests),
`cmd/gateway/main.go` (+tests), `internal/proxy/` (middleware de auth de métricas),
`internal/controlplane/controlplane.go`, `tests/integration/controlplane_test.go`,
`deploy/helm/**` (values/servicemonitor/config), `deploy/k8s/configmap.yaml`,
`docs/{RUNBOOK,SECURITY}.md`.

- **H9:** token opcional de scrape (`server.metrics_token` / `METRICS_TOKEN`); si está definido, `/metrics`
  exige `Authorization: Bearer <token>` en tiempo constante (401 si no); si no, comportamiento actual
  documentado. Chart: `metrics.auth` + `ServiceMonitor.authorization` desde Secret; K8s: ejemplo
  comentado; RUNBOOK/SECURITY con el contrato de scrape.
- **H14:** `RotateKey` rechaza con `ErrInvalid` si la key origen ya expiró (o exige un `expires_at`
  nuevo); test de integración: no inserta key muerta; key válida rota y autentica.
- **Commits (4-5):** `feat(metrics): require a bearer token when configured`,
  `deploy(helm): wire metrics scrape auth`, `fix(controlplane): refuse to rotate an expired key`,
  `test(controlplane): cover expired-key rotation`.
- **Aceptación:** test HTTP `/metrics` sin token ⇒ 401 con token configurado; `/livez` sigue 200;
  integración de control plane verde.

### Fase 5 — Verdad documental y release (1 rama)

#### 5A. `docs/release-v1.3` — A10, H12, H17, H18, cierre

**Worktree:** `.worktrees/w5-docs` · **Archivos:** `README.md`, `SECURITY.md`, `docs/{ROADMAP,RUNBOOK,
ARCHITECTURE,PROVIDERS}.md`, `api/openapi.yaml` (versión), `CHANGELOG.md`, `VERSION`,
`examples/configs/*` (si aplica), `BENCH.md` (solo si se mide).

- Corregir afirmaciones falsas: control plane/ledger/reconciliación ya existen; matriz de compatibilidad
  por adaptador (`seed/logprobs/n` no son universales); "fallback never drops a capability" acotado;
  `10 métricas` → recuento real; "8 direct modules" → real; sección "not implemented" del README.
- ROADMAP: matriz de madurez al día (control plane, ledger, dashboards/alertas, cobertura 66.7 %,
  métricas, Helm) y ronda marcada; mover a "cerrado" lo cerrado.
- RUNBOOK: alertas reales de `deploy/prometheus/rules/gateway.yaml` (job/expr/nombres), métricas de
  ledger/dead-letter, trusted proxies, metrics token, admin loopback, compose quickstart.
- SECURITY: modelo de amenazas actualizado (control plane Postgres, audit, rotación, metrics token,
  trusted proxies, identidad anónima).
- OpenAPI `info.version: 1.3.0`; `VERSION: v1.3.0`; CHANGELOG `[v1.3.0]` con Added/Changed/Fixed/Security
  y `[Unreleased]` vacío; enlaces de comparación correctos.
- **Commits (6-7):** `docs(readme): align the feature matrix with v1.3`,
  `docs(roadmap): refresh the maturity matrix`, `docs(runbook): document the real alerts and operators`,
  `docs(security): cover the control plane and identity boundary`, `docs(openapi): bump to 1.3.0`,
  `chore(release): v1.3.0`.
- **Aceptación:** ningún enlace roto; `VERSION` == `info.version` == heading del CHANGELOG; Redocly 0;
  los comandos del README/RUNBOOK que se puedan ejecutar sin claves funcionan.

---

## 5. Orden de merge y validación

```
main
 └─ fix/gemini-schema ─┐
 └─ fix/identity ──────┤  (merge secuencial, --no-ff)
 └─ fix/dataplane ─────┤
 └─ fix/ledger ────────┤
 └─ fix/billing ───────┤
 └─ chore/ops-ci ──────┤
 └─ fix/auth-throttle ─┤
 └─ fix/control-security
 └─ docs/release-v1.3 ─┘  → main → push
```

Después de **cada** merge:

```bash
docker run ... golang:1.26 sh -c 'go vet ./... && go test ./... -race -count=1 -shuffle=on'
```

Antes del push final:

| Gate | Comando |
|---|---|
| vet + race + shuffle | `go vet ./... && go test ./... -race -count=1 -shuffle=on` |
| lint | `golangci-lint run --timeout 5m ./...` |
| cobertura | `go test ./... -coverpkg=<módulo>/... -coverprofile=... && go tool cover -func ...` |
| integración Redis + Postgres | `REQUIRE_REDIS=1 REQUIRE_POSTGRES=1 go test -tags=integration ./tests/integration/... -race -v` (0 SKIPs) |
| contrato | `make openapi-lint`, `make openapi-breaking` (o oasdiff contra `origin/main`) |
| deploy | `make deploy-validate` (helm, kubeconform, promtool, compose, actionlint, shellcheck) |
| conformance | `make conformance` si el entorno tiene Python/Node; si no, se documenta y lo cubre CI |

**Limpieza final:** `git worktree remove` de todos los worktrees, `git branch -d` de las ramas
mergeadas, borrar `.audit/round2/repro` (ignored), comprobar que no hay artefactos versionables
(`bin/`, `coverage.out`, `tmp/`, `gateway`) y que `git status` está limpio. Push de `main` a `origin`.

---

## 6. Riesgos y mitigaciones

| Riesgo | Prob. | Mitigación |
|---|---|---|
| A1 se arregla solo en un camino (sync) y sigue mutando en stream | Media | Test de inmutabilidad + concurrencia sobre ambas rutas; el sanitizador siempre devuelve copia |
| Un cambio de identidad rompe tests que usaban `X-Tenant-ID` | Alta | Helper de contexto exportado; actualizar tests de idempotencia/handler; conservar el header en CORS |
| A5 cambia firmas internas y rompe tests | Media | Cambio mecánico `dispatch` → 4 valores; compilar antes de commitear cada paso |
| Migración H2 sobre bases existentes | Media | Nueva migración versionada, checksum, `DROP INDEX IF EXISTS`; probar sobre base migrada con datos |
| Conflictos entre ramas por `handler.go`/`values.yaml` | Media | Oleadas secuenciales con ownership; merges `--no-ff` y resolución manual; nada de ours/theirs |
| H9 (metrics auth) crece de más | Media | Token opcional, una sola comprobación; si el chart se complica, se documenta el Secret y el ServiceMonitor |
| Postgres/Redis no disponibles en local | Baja | Contenedores efímeros en 6380/5433; `REQUIRE_*` para que un fallo no pase por SKIP |
| Subagente se sale del alcance | Media | Prompt con archivos permitidos, commits esperados y prohibición de merge/push; el lead revisa el diff |
| Exceso de alcance | Alta | P1 primero, P2 después, P3 recortable; lo no hecho se documenta en ROADMAP/CHANGELOG, no a medias |

---

## 7. Fuera de alcance (se documenta, no se implementa)

- CRUD/versionado de proveedores y rutas, UI de operador, cuotas por tenant/modelo, facturación.
- `/v1/responses`, audio transcription, batches, Realtime, Bedrock/Vertex nativos.
- Secret manager externo, mTLS, PII, multi-región, chaos/load test continuo.
- Cambio de contrato incompatible: todo lo de esta ronda es compatible hacia atrás.

---

## 8. Mapa de commits (objetivo ~50)

| Fase | Rama | Commits |
|---|---|---|
| 0 | `main` | 1 (plan) |
| 1A | `fix/gemini-schema` | 2 |
| 1B | `fix/identity` | 5-6 |
| 2A | `fix/dataplane` | 8-10 |
| 2B | `fix/ledger` | 3-4 |
| 3A | `fix/billing` | 4 |
| 3B | `chore/ops-ci` | 7-9 |
| 4A | `fix/auth-throttle` | 4-5 |
| 4B | `fix/control-security` | 4-5 |
| 5A | `docs/release-v1.3` | 6-7 |
| 6 | `main` | merges + fixes de integración (~5) |

**Total:** ~50-58 commits, mínimo aceptable 40. Un commit de rama puede agrupar dos hallazgos solo si no
se separan limpiamente; nunca se parte un cambio en commits que no compilan.

---

## 9. Criterios de éxito globales

- [ ] A1 reproducido y cerrado con test de no-mutación + concurrencia; `-race` verde.
- [ ] H2/H3: dos eventos con la misma `(tenant, key)` persisten; ningún descarte silencioso; alerta y
      procedimiento de replay documentados.
- [ ] H1: una key válida nunca recibe 429 por fallos de otro cliente; `trusted_proxies` desplegado y
      documentado; admin loopback por defecto.
- [ ] H10: con auth off, `X-Tenant-ID`/`Authorization` no eligen tenant ni crean buckets.
- [ ] A2-A5: fallback/breaker/coste funcionan con el modelo efectivo y errores honestos.
- [ ] H4: cache-write de Anthropic tarifado con su propia tarifa.
- [ ] H5: CI ejecuta Postgres real y falla si falta (`REQUIRE_POSTGRES=1`, 0 SKIPs).
- [ ] H6: el chart renderiza `PrometheusRule`, el `ServiceMonitor` fija `job="gateway"` y `promtool`
      valida las reglas.
- [ ] H7: tracing funciona con cualquier UID (resource tolerante).
- [ ] H8: `docker compose config -q` pasa en clon limpio.
- [ ] H9: `/metrics` protegido cuando se configura token; documentado.
- [ ] H17/H18: VERSION/OpenAPI/CHANGELOG alineados en v1.3.0; recuentos de métricas/módulos reales.
- [ ] `go vet`, `go test -race -shuffle=on`, lint 0, cobertura ≥ 66 %, integración 0 SKIPs, deploy-validate
      y `openapi-lint` verdes.
- [ ] ~50 commits atómicos en `main`, ramas/worktrees limpios y push a `origin/main`.

---

## 10. Estado de ejecución (2026-12-01)

**Ramas de código mergeadas en `main` (8), más esta rama de documentación:**

| Rama | Merge | Alcance |
|---|---|---|
| `fix/gemini-schema` | `fc5b254` | A1: sanitizador Gemini sobre copia, test de no mutación y concurrencia. |
| `fix/identity` | `76dd635` | H10/H16: `internal/tenant`, identidad anónima, rate limit por peer, `X-Request-ID` validado. |
| `fix/ledger` | `2c7b9b8` | H2/H3: migración 0003, dead-letter, métrica y alerta. |
| `fix/dataplane` | `e2e95de` | A2–A9: primer chunk/breaker, error primario, hedge timeout, modelo efectivo, CORS, replay, TTL, OpenAPI. |
| `fix/billing` | `0db433d` | H4/H15: cache-write de Anthropic y label `model` acotado. |
| `chore/ops-ci` | `eaa8ca5` | H5–H8: Postgres en CI, `deploy-validate`, PrometheusRule/job, tracing, compose, digests, Dependabot. |
| `fix/auth-throttle` | `2691240` | H1/H11/H13: throttle válido, `trusted_proxies`, admin loopback, reload documentado. |
| `fix/control-security` | `e469ffb` | H9/H14: metrics token y rotación de keys caducadas rechazada. |
| `docs/release-v1.3` | esta rama | A10/H12/H17/H18 y release v1.3.0. |

**Commits:** 53 desde `e232acc` hasta `e469ffb` (45 sin merge + 8 merges), más 7 commits de esta rama de docs = **60**. El plan estimaba ~50–58; se cumple el mínimo de 40.

**Gates medidos (2026-12-01, Go 1.26 en Docker):**

| Gate | Resultado |
|---|---|
| `go vet ./...` | Limpio. |
| `go test ./... -race -count=1 -shuffle=on` | Verde. |
| Cobertura (`-coverpkg=<módulo>/...`) | **67.8 %**, floor de CI 65 %. |
| `golangci-lint v2.15.0` | 0 issues. |
| `make deploy-validate` | helm lint OK; kubeconform 5/5 chart + 10/10 K8s; promtool 23 reglas; compose dev/prod OK; actionlint y shellcheck OK. |
| Integración Redis+Postgres | **28 PASS, 0 SKIP** (`REQUIRE_REDIS=1`, `REQUIRE_POSTGRES=1`). |
| `go.mod` | **10 módulos directos**. |
| Métricas | **23 familias** `gateway_*` en `internal/metrics/metrics.go`. |

**Pendientes reales:** cuotas por tenant/modelo contra el ledger (R-11/R-14), CRUD/versionado de configuración de proveedores/rutas/budgets (R-08), UI de operador (R-30), SLOs medidos y load/backpressure (R-28/R-27), secret manager/PII/mTLS (R-24/R-25) y Terraform/e2e kind (R-29). No quedan P1/P2 de la auditoría de esta ronda sin cerrar o documentar.

**Desviaciones:** esta rama es solo documentación/configuración de release y no modifica código Go. Los gates de código y la integración se midieron en las ramas de implementación y en `main` @ `e469ffb`; no se re-ejecutaron `go test` desde esta rama de docs.
