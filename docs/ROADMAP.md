# ROADMAP — de proyecto de entrevista a producto operable

> **Estado:** documento vivo · **Última revisión:** 2026-12-01 · **Rama:** `docs/release-v1.3`
> **Alcance:** qué es hoy el gateway, qué le falta para operar como producto y en qué orden hacerlo.
> Este documento es la fuente de verdad del plan. El README resume y enlaza aquí; no dupliques el backlog en otros sitios.

---

## 1. Veredicto honesto

El repositorio es un **data plane de gateway LLM muy por encima de la media de un proyecto de entrevista**. La parte difícil —traducir tres APIs a un contrato OpenAI, streaming SSE, fallback con reintentos, circuit breaker, rate limit token-aware, budget, caché exacta y semántica, recarga en caliente y observabilidad— está implementada y cubierta por tests de contrato y de integración con `httptest`. Desde v1.2.0 también existen un **control plane Postgres opt-in** (tenants/API keys, auditoría persistente, propagación por revisión y rotación con solape) y un **ledger de uso append-only** con dead-letter y reconciliación ledger↔budget.

No es todavía un **producto SaaS multi-tenant**. Lo que falta no es más proxy, sino producto y operación medida:

- no hay **cuotas por tenant/modelo** calculadas contra el ledger (solo budget mensual por tenant);
- la **configuración de proveedores/rutas/budgets** sigue en YAML: no hay CRUD, versionado ni propagación de esa configuración entre réplicas (las claves sí se propagan);
- no hay **UI de operador, facturación ni informes**; el ledger registra eventos pero no hay exportación ni conciliación contable;
- el routing conoce capacidades por modelo y las respeta en fallback, pero no enruta por coste, latencia ni tenant;
- no hay **secret manager, PII, mTLS, SLOs medidos, load/chaos testing ni Terraform**; la entrega es Helm + manifiestos.

**Para enseñar en una entrevista:** excelente. Enseña decisiones reales de ingeniería y sus trade-offs, y los fallos de la ronda v1.3 (crash del sanitizador, pérdida de eventos, lockout de auth) están cerrados con tests de regresión.
**Para vender como producto:** beta alto en el data plane y en el control plane de claves; el negocio (cuotas, configuración, UI y facturación) sigue pendiente. Lo primero no es más código de proxy: es cuotas, CRUD de configuración, UI y confianza operativa medida.

### Lo que un evaluador puede verificar en 15 minutos

| Señal | Dónde mirar | Comentario |
|---|---|---|
| Contrato OpenAI real | `internal/types/types.go`, `tests/contract/openai_compat_test.go` | Chat, tools, streaming, embeddings, errores, 405/500 documentados. |
| Traducción a Anthropic/Gemini | `internal/translate/`, `internal/provider/` | Herramientas nativas preservadas; proyección de texto para lo no soportado; el fallback no enmascara el error primario. |
| Resiliencia | `internal/resilience/`, `internal/proxy/handler.go` | Retry con jitter, circuit breaker, hedge solo en no-stream con presupuesto propio, timeout de primer chunk abre breaker y hace fallback. |
| Identidad y dinero | `internal/tenant/`, `internal/controlplane/`, `internal/ledger/`, `migrations/` | Tenant derivado de la credencial; ledger append-only, dead-letter y reconciliación; migración 0003. |
| Límites y coste | `internal/ratelimit/`, `internal/budget/`, `internal/pricing/` | Buckets por shard, Redis Lua, reserva/commit atómica, cache read/write tarifados. |
| Operación | `internal/admin/server.go`, `deploy/`, `Makefile` | Admin fail-closed, pprof opt-in, recarga validada, `make deploy-validate`, alertas Prometheus reales. |
| Honestidad | este documento, `BENCH.md`, `SECURITY.md` | Los números no medidos están marcados como tales. |

---

## 2. Matriz de madurez

Niveles: **prototipo** (funciona en local, sin garantías), **beta** (usable con supervisión, faltan garantías de producto), **profesional** (contrato, persistencia, SLOs, seguridad y soporte).

| Dimensión | Nivel | Evidencia verificable | Qué falta para profesional |
|---|---|---|---|
| Contrato HTTP OpenAI | **beta** | `POST /v1/chat/completions`, `/v1/embeddings`, `GET /v1/models`; contrato tolerante a campos desconocidos; `api/openapi.yaml` 1.3.0 con 405/500, `param`, `index`, usage details, `json_schema` e idempotencia; conformance con `openai` Python 3.51 y Node 7.57 en CI | Versionado de contrato; `/v1/responses`, audio, batches fuera de alcance |
| Proveedores | **beta** | 3 adaptadores nativos, `type: openai-compatible`, 15 presets, Azure vía preset, backends locales sin key, capacidades por tipo/preset; salud por proveedor | Bedrock/Vertex nativos, fixtures de contrato por proveedor |
| Routing | **beta** | exacto, glob/regex, `routing.weighted`, aliases, auto-discovery, capability registry con fallback restringido | Routing por coste, latencia y tenant; canary por cabecera; presupuesto de contexto |
| Resiliencia | **beta alto** | retry 3× con jitter, circuit 5→30 s, hedge 300 ms (no-stream) con `resilience.hedge.timeout` (60 s por defecto), fallback antes del primer chunk SSE, timeout de primer chunk abre breaker y hace fallback (504 solo si todos expiran), error primario preservado frente a errores de traducción del fallback, streaming truncado honesto | Backpressure, bulkheads, timeouts por ruta, presupuesto de reintentos global, hedge en streaming |
| Control plane | **beta alto** | YAML para proveedores/routing + Postgres opt-in para tenants/API keys con CRUD admin, hashes SHA-256, `audit_log` persistente, revisión que las réplicas sondean (revocación ≤ `reload_interval`), rotación con solape que rechaza keys caducadas, validación, rollback y ETag/If-Match | CRUD/versionado de proveedores/rutas/config, budgets y UI de operador |
| Ledger de uso | **beta alto** | `usage_events` append-only en Postgres 15+, writer asíncrono acotado, inserts idempotentes solo por `event_id` (migración 0003 elimina el unique global `(tenant, Idempotency-Key)`), migraciones al arrancar, métricas de cola/errores, dead-letter con replay documentado y reconciliación ledger↔budget con alerta | Cuotas por tenant/modelo, exportación, FK al control plane, spool durable ante caída de Postgres |
| Multi-tenancy | **beta alto** | API keys con scopes obligatorios/allowlist, expiración, pepper y throttle 401 que valida antes de bloquear; tenants/keys en Postgres con CRUD admin, auditoría, revocación ≤ `reload_interval` y rotación atómica con solape; `internal/tenant` deriva la identidad del contexto, con auth off todo es `anonymous`, rate limit por peer y `X-Request-ID` validado; `server.trusted_proxies` desplegado | Cuotas por tenant/modelo, aislamiento e2e por HTTP, límites de modelo por tenant |
| Uso y coste | **beta alto** | budget mensual UTC con reservas-lease; ledger append-only con reconciliación periódica ledger↔budget (ratio/USD/tokens), métrica y alerta `LedgerBudgetDrift`; dead-letter `LedgerDeadLetters`; catálogo por millón; cache read/write de Anthropic tarifados; coste/ledger con modelo efectivo; `gateway_cost_usd_total` con label `model` acotado | Cuotas por tenant/modelo contra ledger, facturación, exportación, precio efectivo por fecha |
| Caché | **beta** | exacta en memoria/Redis, `max_bytes`/`max_ttl` (`0` = sin tope), single-flight, namespace por identidad y forma, semántica opt-in con un solo embedding, stats Redis reales | Índice semántico compartido entre réplicas, invalidación, TTL por tenant, métricas de ahorro |
| Observabilidad | **beta alto** | Prometheus con **23 familias** `gateway_*` (incl. TTFT/duración de stream, ledger y control plane), OTLP/gRPC, `slog` con `request_id`; `/metrics` con token bearer opcional (`server.metrics_token`); dashboards Grafana, 23 reglas Prometheus (10 recording + 13 alertas) versionadas, `PrometheusRule` en Helm y `job=gateway` fijado por relabel | SLOs medidos, latencia de upstream separada, presupuesto restante, alertmanager/e2e |
| Seguridad | **beta alto** | auth Bearer con scopes fail-closed, admin fail-closed/ETag/audit/rotación, pprof opt-in, admin en loopback por defecto en K8s/Helm, pepper, throttle 401 que nunca bloquea una credencial válida, trusted proxies, strict mode, SSRF con validación DNS en dial, IP pinneada, redirects denegados y metadata siempre bloqueada, `/metrics` con token opcional, bases Docker pinneadas por digest | Secret manager, PII, mTLS, identidad de operador (SSO), cuotas/aislamiento e2e |
| Despliegue | **beta** | Dockerfile multi-stage con digests, Helm chart de producción con PrometheusRule, manifiestos K8s con namespace `llm-gateway` etiquetado, SBOM+cosign, perfiles Compose, migraciones embebidas y `make deploy-validate` (helm/kubeconform/promtool/compose/actionlint/shellcheck) | Terraform, e2e en kind, rollback probado |
| Calidad | **beta alto** | tests unitarios/contrato, `-race` en CI, gate de cobertura 65 % (**67.8 %**), govulncheck, golangci-lint v2 (0 issues), integración Redis+Postgres reales (`REQUIRE_REDIS=1`/`REQUIRE_POSTGRES=1`, 28 PASS/0 SKIP), e2e con upstream falso y conformance con SDKs oficiales Python/Node, `go mod tidy` gate | Pruebas de carga versionadas, caos de Redis/proveedor |
| Rendimiento | **prototipo** | microbenchmarks medidos (2026-11-13, hardware/comando publicados); sin load test e2e | Arnés de carga con upstream falso, presupuesto de latencia y resultados publicados |
| Documentación | **beta** | README, arquitectura, ADRs 001–005, runbook, seguridad, OpenAPI 1.3.0, roadmap y plan v1.3 | Guías de migración, troubleshooting probado, doc de API generada desde el contrato |

**Lectura:** el data plane, el control plane de claves y el ledger están en beta alto; el negocio (cuotas, configuración CRUD, UI y facturación) sigue pendiente. No tiene sentido añadir proveedores antes de resolver cuotas y configuración: se multiplicaría la superficie sin poder cobrar ni auditar.

---

## 3. Decisiones rectoras

1. **Data plane sin base de datos en el hot path.** El gateway resuelve, limita, enruta y proxya con estado en memoria + Redis. Postgres es del control plane. El ledger se escribe de forma asíncrona por lotes; si la cola se llena o un lote agota los reintentos, el evento se escribe como dead-letter observable (nunca se bloquea la respuesta al cliente).
2. **Fail-closed donde hay dinero o control.** Admin sin key no arranca; budget sin backend fiable devuelve 503; cuotas no se degradan a “ilimitado”. Caché y rate limit distribuido tienen políticas explícitas y alertables, no fallbacks silenciosos.
3. **Contrato primero.** `api/openapi.yaml` es la referencia pública. Un cambio incompatible exige nueva versión de contrato y test de conformidad.
4. **Capacidades, no nombres de modelo.** El routing debe razonar sobre `tools`, `vision`, `json_schema`, `streaming`, `context_window` y `embeddings`, no sobre prefijos hardcodeados.
5. **Aburrido y observable.** Postgres, Redis, Prometheus, OTLP, Helm. Sin operador de Kubernetes ni WASM hasta que el producto lo pida.
6. **Nada se declara medido si no se puede reproducir.** Hardware, fecha y comando junto a cada cifra; si no, se etiqueta como referencia local.

Estas decisiones se desarrollan en [`ADR-004-professionalization.md`](adr/ADR-004-professionalization.md).

---

## 4. Fases

Esfuerzo orientativo para una persona con dedicación parcial: **S** ≤ 3 días, **M** ≤ 2 semanas, **L** > 2 semanas. “Entrevista” significa que ya aporta una historia técnica defendible; “producto” significa que cierra una brecha de adopción real.

### Fase 0 — Verdad documental y guardrails (S, entrevista + producto)

**Por qué:** una demo pierde credibilidad en cuanto un número o un endpoint no coincide con el código.

**Entregables:** README reescrito y verificado; BENCH sin benchmarks inexistentes; CHANGELOG honesto; OpenAPI 3.1 validado; runbook y SECURITY; plantillas de contribución.

**Aceptación medible:**
- `python3 -c "import yaml; yaml.safe_load(open('api/openapi.yaml'))"` termina con código 0.
- Ningún enlace relativo de la documentación apunta a un archivo inexistente (script de comprobación en CI, pendiente de workflow).
- README no afirma cobertura, tamaño de imagen, número de dependencias ni “production-ready” sin evidencia reproducible.

**Riesgo:** se corrige la documentación pero no el producto; por eso la fase 1 no es opcional.

### Fase 1 — Contrato y conformidad (M, producto)

**Por qué:** “OpenAI-compatible” sin pruebas contra el SDK oficial es una promesa, no una garantía.

**Entregables:**
- OpenAPI como fuente de verdad y chequeo de cambios incompatibles.
- Suite de conformidad que arranque el gateway contra un upstream falso y ejecute `openai-python` y `openai-node` reales (chat, stream, tools, embeddings, errores).
- Idempotency-Key en `POST /v1/chat/completions` y `/v1/embeddings` (Redis/Postgres, TTL 24 h, misma respuesta para la misma clave y cuerpo).
- Tests de campos desconocidos (tolerados en data plane), cuerpos >8 MiB (413), JSON trailing y `stream_options.include_usage`.

**Aceptación medible:** 100 % de los casos de la matriz de conformidad pasan en CI; una petición repetida con la misma `Idempotency-Key` no genera doble cargo en el ledger (cuando exista, fase 3).

### Fase 2 — Control plane persistente (L, producto)

**Por qué:** sin CRUD ni persistencia no hay producto multi-tenant; cada cambio exige editar YAML y recargar procesos.

**Estado 2026-12-01:** implementado el subconjunto de tenants, API keys, `audit_log`, `control_plane_state.revision` y rotación con solape (migración 0002). Faltan `providers`, `models`, `prices`, `routes`, `budgets` y el versionado/CRUD de esa configuración; las claves ya se propagan sin reinicio.

**Entregables:**
- Postgres 15+ con migraciones versionadas (herramienta única: goose o atlas; decidir en el PR).
- Tablas `tenants`, `api_keys`, `providers`, `models`, `prices`, `routes`, `budgets`, `usage_events`, `audit_log` (esquema en §6).
- Admin API para crear/rotar/revocar tenants y keys, y para publicar rutas/proveedores. La config YAML queda como bootstrap/importación, no como estado autoritativo.
- Sincronización de estado a réplicas: polling con ETag/versión o LISTEN/NOTIFY; objetivo de propagación ≤ 5 s.
- Auditoría de cada cambio con actor, antes/después e IP.

**Aceptación medible:**
- Crear tenant + key por API y usarla contra `/v1/chat/completions` sin reiniciar.
- Revocar una key: 401 en todas las réplicas en ≤ 5 s.
- Reiniciar el proceso: tenants, keys y rutas persisten.
- Migración desde el YAML actual documentada y probada en una base vacía.

### Fase 3 — Ledger de uso y cuotas (L, producto)

**Por qué:** el budget actual es un contador; no permite auditar, reconciliar ni cobrar.

**Estado 2026-12-01:** `usage_events`, writer asíncrono, reconciliación ledger↔budget, alerta de desvío y dead-letter con replay están implementados. Faltan cuotas por tenant/modelo contra el ledger, exportación y un spool durable si Postgres cae después del arranque.

**Entregables:**
- `usage_events` append-only con `request_id`, tenant, key, proveedor, modelo, tokens, coste, estado y latencia.
- Escritura asíncrona por lotes desde el data plane (buffer acotado + backpressure; ver ADR-004).
- Cuotas por tenant y por modelo (tokens y USD) calculadas contra el ledger/rollup, no solo contra un contador mensual.
- Reconciliación diaria: suma del ledger vs contadores de budget; alerta si el desvío > 0,5 %.
- Exportación CSV/parquet o endpoint de consulta para finanzas.

**Aceptación medible:** desvío de reconciliación < 0,5 % durante 7 días; una cuota agotada devuelve 429 `insufficient_quota` y no llega al proveedor; el ledger conserva el 100 % de las peticiones aceptadas (medido con muestreo de `request_id`).

### Fase 4 — Capability registry y fallback por capacidad (M, producto)

**Por qué:** fallback por nombre de modelo funciona en demo; en producción un modelo sin tools o sin visión rompe al cliente.

**Entregables:**
- Metadatos por modelo: `chat`, `stream`, `tools`, `parallel_tools`, `vision`, `audio`, `json_schema`, `embeddings`, `context_window`, `max_output`.
- Validación temprana: si la petición usa tools/visión y el modelo resuelto no lo soporta, 400 accionable antes de gastar una llamada.
- Fallback solo a modelos que conserven las capacidades requeridas; si no hay candidato, error explícito (no degradación silenciosa).
- Tests de matriz capacidades × proveedor.

**Aceptación medible:** 0 peticiones con `tools` enrutadas a un modelo sin tools en la suite de conformidad; todo fallback registra la capacidad que lo motivó.

### Fase 5 — Amplitud de proveedores (L, producto)

**Por qué:** tres proveedores no justifican un gateway; el valor está en cambiar de proveedor sin cambiar de SDK.

**Estado 2026-12-01:** adaptador OpenAI-compatible, presets, Azure y backends locales implementados. Bedrock/Vertex nativos y fixtures por proveedor siguen pendientes.

**Entregables:**
- Adaptador **OpenAI-compatible genérico**: `base_url`, `api_key`, cabecera de auth configurable, path de chat/embeddings/models, timeouts. Presets para Groq, DeepSeek, OpenRouter, Ollama y vLLM.
- Azure OpenAI (deployment name, `api-version`), AWS Bedrock (SigV4, modelos con prefijo de proveedor), Google Vertex (OAuth/service account).
- Fixtures de contrato por proveedor y un test que garantice que un adaptador nuevo no rompe el contrato común.
- Documentar qué campos OpenAI se ignoran en cada adaptador (p. ej. `logprobs`, `n`, `seed`).

**Aceptación medible:** añadir un proveedor OpenAI-compatible requiere solo configuración, sin tocar `cmd/gateway/main.go`; la suite de contrato pasa para al menos 3 backends simulados.

### Fase 6 — Seguridad de producto (M, producto)

**Por qué:** el admin puede reescribir configuración y el gateway guarda claves de proveedor; el riesgo no es teórico.

**Estado 2026-12-01:** SSRF con DNS pinneado y redirects denegados, auditoría persistente de mutaciones de control plane, rotación de admin key en caliente, admin loopback por defecto y `/metrics` con token opcional están implementados. Faltan secret manager, PII, mTLS e identidad de operador.

**Entregables:**
- **SSRF:** validar `base_url` (https por defecto, allowlist de hosts, bloqueo de IP privadas/loopback/link-local, no seguir redirects a hosts no permitidos, timeout de DNS). *Implementado: https/privadas/metadata, resolución y pinning en dial, redirects denegados; falta allowlist de hosts por nombre.*
- **Secretos:** interfaz `SecretProvider` (env, archivo, Vault/AWS Secrets Manager); nunca secretos en el YAML versionado; rotación sin reinicio cuando el backend lo permita.
- **PII:** hooks de redacción antes de logs y de caché; por defecto no registrar prompts ni respuestas.
- **Admin:** auditoría de accesos y mutaciones (`audit_log` persistente para tenants/keys y `admin_audit` en logs), mTLS o NetworkPolicy (NetworkPolicy existe; mTLS pendiente), rotación de `ADMIN_API_KEY` sin reinicio (hecha), `/metrics` con token bearer opcional (hecho). Falta identidad de operador real (SSO).
- **Multi-tenant:** pruebas de que un tenant no puede leer caché, contadores ni budget de otro; límites de modelo y de tokens por tenant.

**Aceptación medible:** suite de abuso (SSRF a `127.0.0.1`, `169.254.169.254`, redirect a interno) bloqueada; grep de logs de una suite de 1 000 peticiones no contiene claves ni prompts; rotación de admin key probada en caliente.

### Fase 7 — SLOs y backpressure (M, producto)

**Por qué:** sin límites de concurrencia, una subida de latencia del proveedor se convierte en OOM o en timeouts en cascada.

**Estado 2026-12-01:** alertas y dashboards versionados (incluido `PrometheusRule` en Helm). Faltan SLOs publicados, límite de concurrencia, cola acotada y ensayo de carga.

**Entregables:**
- SLOs publicados (disponibilidad, error rate, latencia de overhead, frescura de configuración).
- Límite de concurrencia por proveedor/ruta, cola acotada y shedding con 429/503 + `Retry-After`.
- Timeouts diferenciados: cliente, gateway, proveedor; presupuesto de reintentos.
- Alertas como código (Prometheus rules) y dashboards versionados.

**Aceptación medible:** con el upstream al 200 % de latencia nominal, el gateway mantiene memoria y goroutines acotadas y devuelve 503 con `Retry-After` en lugar de agotar el proceso; se publica el resultado del ensayo con hardware, fecha y comando.

### Fase 8 — Empaquetado y entrega (M, producto)

**Por qué:** los manifiestos K8s actuales son un ejemplo, no un producto instalable.

**Estado 2026-12-01:** Helm chart de producción con PrometheusRule y `make deploy-validate` implementados. Faltan Terraform y e2e en kind.

**Entregables:** Helm chart (values, probes, HPA, PDB, ServiceMonitor, NetworkPolicy), módulo Terraform para el despliegue gestionado, e2e en kind con upstream falso, guía de upgrade/rollback y migraciones.

**Aceptación medible:** `helm install` en un cluster kind desde cero sirve `/health` y `/v1/models`; `helm upgrade` y `helm rollback` conservan el servicio; `terraform plan` es reproducible y no contiene secretos.

### Fase 9 — UI mínima (M, opcional/producto)

**Por qué:** operar tenants y ver consumo por `curl` no escala a un equipo.

**Entregables:** login con el mismo admin auth, lista/creación/revocación de keys, uso y coste por tenant, salud de proveedores, editor de rutas con validación. Sin diseño de producto ambicioso: una consola interna.

**Aceptación medible:** un operador sin acceso al YAML crea un tenant, emite una key y ve su consumo del día.

---

## 5. Backlog priorizado (30 items)

Prioridad: **P0** bloquea adopción; **P1** necesaria para operar; **P2** mejora competitiva. “Entrevista” = ya demuestra criterio; “Producto” = cierra una brecha real.

| ID | Item | Fase | Prioridad | Impacto | Esfuerzo | Valor |
|---|---|---|---|---|---|---|
| R-01 | OpenAPI validado en CI y detección de cambios incompatibles | 0–1 | P0 | Alto | S | Entrevista + Producto |
| R-02 | Conformance con SDKs oficiales (Python/Node) contra upstream falso | 1 | P0 | Alto | M | Entrevista + Producto |
| R-03 | Idempotency-Key en chat y embeddings | 1 | P0 | Alto | M | Producto |
| R-04 | Gate de cobertura y e2e con upstream falso en CI | 0–1 | P0 | Medio | S | Entrevista |
| R-05 | Postgres + migraciones versionadas | 2 | P0 | Muy alto | L | Producto |
| R-06 | CRUD de tenants y API keys por admin API | 2 | P0 | Muy alto | M | Producto |
| R-07 | Rotación de keys con solape y revocación ≤ 5 s | 2 | P0 | Alto | M | Producto |
| R-08 | Propagación de configuración entre réplicas (versión/ETag/notify) | 2 | P0 | Alto | M | Producto |
| R-09 | Auditoría de cambios de control plane | 2 | P1 | Alto | S | Producto |
| R-10 | Ledger de uso asíncrono y append-only | 3 | P0 | Muy alto | L | Producto |
| R-11 | Cuotas por tenant y modelo contra ledger | 3 | P0 | Muy alto | M | Producto |
| R-12 | Reconciliación diaria y alerta de desvío | 3 | P1 | Alto | S | Producto |
| R-13 | Catálogo de precios versionado por fecha efectiva | 3 | P1 | Alto | S | Producto |
| R-14 | Métrica de budget restante y burn rate por tenant | 3 | P1 | Alto | S | Producto |
| R-15 | Capability registry por modelo | 4 | P0 | Alto | M | Producto |
| R-16 | Fallback restringido por capacidades requeridas | 4 | P0 | Alto | M | Producto |
| R-17 | Validación temprana de tools/visión/JSON schema | 4 | P1 | Medio | S | Producto |
| R-18 | Adaptador OpenAI-compatible genérico | 5 | P0 | Muy alto | M | Entrevista + Producto |
| R-19 | Presets Groq, DeepSeek, OpenRouter, Ollama, vLLM | 5 | P1 | Alto | S | Producto |
| R-20 | Azure OpenAI (deployment/api-version) | 5 | P1 | Alto | M | Producto |
| R-21 | AWS Bedrock (SigV4) y Google Vertex (OAuth) | 5 | P2 | Medio | L | Producto |
| R-22 | Fixtures de contrato por proveedor | 5 | P1 | Alto | M | Producto |
| R-23 | SSRF guard para `base_url` (allowlist, IP privadas, redirects) | 6 | P0 | Alto | M | Producto |
| R-24 | Secret manager y rotación sin secretos en YAML | 6 | P0 | Alto | M | Producto |
| R-25 | Redacción de PII y prompts fuera de logs por defecto | 6 | P1 | Alto | M | Producto |
| R-26 | `/metrics` autenticado y admin key rotable sin reinicio | 6 | P1 | Medio | S | Producto |
| R-27 | Límite de concurrencia, cola y shedding con Retry-After | 7 | P0 | Alto | M | Producto |
| R-28 | SLOs, dashboards y alertas como código | 7 | P1 | Alto | M | Producto |
| R-29 | Helm + Terraform + e2e kind | 8 | P1 | Alto | M | Producto |
| R-30 | UI mínima de tenants/keys/consumo | 9 | P2 | Medio | M | Producto |

**Estado del backlog a 2026-12-01.** Se marcan como cerrados o parciales los items tocados hasta esta ronda; los no tocados siguen pendientes.

**Actualización 2026-11-29 (control plane y reconciliación):** R-06 cerrado (CRUD de tenants/keys con auditoría persistente), R-07 cerrado (rotación con solape configurable), R-08 parcial (claves propagadas por revisión; la configuración sigue en YAML) y R-12 cerrado (reconciliación periódica con métricas y alerta). R-05 se cerró en la ronda siguiente con el runner de migraciones y las migraciones 0001–0003.

| ID | Estado | Evidencia / qué falta |
|---|---|---|
| R-01 | **Cerrado** | `redocly lint --max-problems 0` (OpenAPI 3.1, zero warnings) y `oasdiff breaking --fail-on ERR` contra la rama base del PR o el tip remoto anterior (`github.event.before`) en push directo, en el job `openapi` de CI. Los cambios incompatibles intencionados requieren el marcador `[openapi-breaking-approved]`. Local: `make openapi-lint` / `make openapi-breaking`. |
| R-03 | **Cerrado** | `internal/idempotency`: `Idempotency-Key` por tenant+ruta, fingerprint del body, replay de 2xx con `Idempotent-Replayed`, 409 `idempotency_key_reuse`/`in_progress`, single-flight local + lock Redis `SET NX`; store LRU acotado + Redis. Tests unitarios, de middleware y de integración cross-réplica. |
| R-02 | **Cerrado** | Job `conformance` de CI: gateway real + upstream falso stdlib, `openai==3.51.0` (Python) y `openai@7.57.0` (Node) cubriendo chat, streaming con usage, tools, embeddings, `/v1/models`, 404 e idempotencia. `make conformance` en local. |
| R-04 | **Cerrado** | Gate de cobertura 65 % con `-coverpkg=<módulo>/...` (actual **67.8 %**, 2026-12-01; `./...` instrumenta también la stdlib en Go 1.26), job de integración con Redis y Postgres reales que falla si faltan (`REQUIRE_REDIS=1`/`REQUIRE_POSTGRES=1`, cero SKIPs) y conformance SDK. |
| R-05 | **Cerrado** | Runner de migraciones embebidas con checksum y advisory lock; migraciones `0001` (usage_events), `0002` (tenants/api_keys/audit_log/control_plane_state) y `0003` (elimina el unique global de idempotencia). Las tablas de configuración de proveedores/rutas/budgets son alcance de R-08/R-11, no una migración pendiente. |
| R-06 | **Cerrado** | Admin CRUD de tenants (`GET/POST /admin/tenants`, `GET/PATCH /admin/tenants/{slug}`) y API keys (list/create/revoke/rotate) sobre Postgres, con auditoría persistente y validación de scopes/slug. |
| R-08 | **Parcial** | Propagación de claves entre réplicas por `control_plane_state.revision` (poll ≤ `control_plane.reload_interval`, 5s por defecto) y refresco inmediato en la réplica que atiende la mutación. La configuración de proveedores/routing sigue siendo YAML. |
| R-10 | **Cerrado** | `internal/ledger` + migraciones `0001`/`0003`: writer asíncrono acotado, inserts idempotentes por `event_id`, dead-letter acotado con replay documentado, métricas de cola/errores y test de integración Postgres. Sin spool durable si Postgres cae tras el arranque (gap conocido). |
| R-12 | **Cerrado** | `internal/ledger/reconcile.go` compara el mes UTC en curso contra `budget.UsageSnapshot` cada `ledger.reconcile_interval` (1h por defecto), exporta `gateway_ledger_reconciliation_drift_{usd,tokens,ratio}` y la alerta `LedgerBudgetDrift`; no repara contadores. |
| R-07 | **Cerrado** | Revocación y rotación atómicas en Postgres, propagadas por revisión (≤ 5 s por defecto) y refresco inmediato local. `?overlap=` conserva la key vieja hasta 24 h para desplegar la nueva; `previous_key_retires_at` expone el corte. |
| R-09 | **Parcial** | `audit_log` persistente para mutaciones de tenants/keys (actor fingerprint, acción, before/after redactado) y `admin_audit` en slog para el resto; `PATCH /admin/config` aún no escribe en la tabla y no hay identidad de operador real (SSO). |
| R-13 | **Parcial** | Catálogo versionado y tarifas por millón con cache read/write; falta precio efectivo por fecha. |
| R-15 | **Cerrado** | `internal/capability` define `Set`/`Overrides`/`Table` con defaults por proveedor y overrides por modelo/glob; `providers.<name>.capabilities` en YAML; `GET /admin/providers` expone el set efectivo. |
| R-16 | **Cerrado** | `Registry.ResolveForChat` y `RemapForFallbackWithCapabilities` filtran weighted/patrón/fallback por capacidades; hedge y streaming también. Fallback sin candidato compatible registra `gateway_capability_mismatches_total` y no degrada tools/visión/JSON. |
| R-17 | **Cerrado** | Validación temprana antes de llamar al proveedor: 400 `model_capability_mismatch` con `param` (`tools`, `messages`, `response_format`, `stream`) para tools/visión/audio/JSON. |
| R-18 | **Cerrado** | `type: openai-compatible` con `base_url`, auth bearer/header/none, headers, query y paths con `{model}`; constructor/fábrica por configuración; Azure incluido. `docs/PROVIDERS.md`. |
| R-19 | **Cerrado** | Presets Groq, DeepSeek, OpenRouter, Together, Fireworks, Mistral, xAI, Ollama, vLLM, LM Studio, llama.cpp y Azure; backends locales sin API key. |
| R-20 | **Parcial** | Azure OpenAI funciona vía preset (deployment + api-version + api-key); no hay cliente nativo ni auto-discovery de deployments. |
| R-23 | **Cerrado** | Strict valida https y hosts literales; en dial se resuelven y validan todas las IPs, se marca metadata siempre, se dialea la IP pinneada y `CheckRedirect` rechaza cualquier redirección. Tests de rebinding, redirect y metadata en `internal/provider/ssrf_test.go`. |
| R-26 | **Cerrado** | Admin key rota sin reiniciar; `/metrics` exige `Authorization: Bearer` cuando se define `server.metrics_token` (16–512, SHA-256 en tiempo constante, redactado en admin), con `bearer_token_file`/ServiceMonitor `authorization` documentados. |
| R-28 | **Parcial** | Dashboard Grafana y 23 reglas Prometheus (10 recording + 13 alertas) versionadas, `PrometheusRule` renderizado por Helm y validado con `promtool`; SLOs medidos, Alertmanager y e2e de alertas siguen pendientes. |
| R-29 | **Parcial** | Helm chart de producción (`deploy/helm/llm-api-gateway`); faltan Terraform y e2e en kind. |

**Ronda 2026-12-01 (hardening v1.3.0).** Cerrados en esta ronda: R-05 (migraciones), R-10 (ledger + dead-letter), R-26 (`/metrics` autenticable) y las brechas que no tenían fila propia: sanitizador Gemini sin mutar el schema, eventos del ledger sin unique global, throttle que no bloquea una credencial válida, identidad `internal/tenant`, `trusted_proxies`, `resilience.hedge.timeout`, timeout de primer chunk con breaker/fallback, error primario preservado, modelo efectivo en coste/ledger, cache-write de Anthropic, label `model` acotado, `PrometheusRule`/job en Helm, tracing con UID sin passwd, compose en clon limpio, digests Docker y gates de deploy/Postgres en CI.

**Pendiente real tras la ronda:** R-08 (config CRUD/versionado), R-09 (identidad de operador), R-11 (cuotas por tenant/modelo), R-13 (precio efectivo por fecha), R-14 (budget restante/burn rate), R-20 (Azure nativo), R-21 (Bedrock/Vertex), R-22 (fixtures), R-24 (secret manager), R-25 (PII), R-27 (backpressure), R-28 (SLOs/Alertmanager), R-29 (Terraform/kind) y R-30 (UI).

Quedan pendientes R-11, R-14, R-21, R-22, R-24, R-25, R-27 y R-30; R-08, R-09, R-13, R-20, R-28 y R-29 son parciales.

**Fuera de alcance hasta que lo pidan clientes:** operador de Kubernetes, plugins WASM, facturación con Stripe, multi-región activo-activo, fine-tuning, batches, realtime API.

**Dependencias críticas:** R-05, R-06, R-07, R-10, R-12 y R-15–R-19 están cerrados. R-08 (configuración de proveedores/rutas) es lo que bloquea R-11/R-14, la UI (R-30) y la coherencia total entre réplicas; R-20 y R-29 son parciales. La secuencia original recomendaba R-05 antes que R-18; ambos están hechos, así que el siguiente bloque es cuotas + configuración + UI + SLOs, no más proveedores.

---

## 6. Esquema SQL mínimo (Postgres 15+)

Objetivo: control plane persistente y ledger. El data plane **no consulta estas tablas en el hot path**; recibe un snapshot de configuración y emite eventos de uso. Las claves de proveedor se referencian (`secret_ref`), nunca se guardan en claro.

**Estado 2026-12-01:** implementado el subconjunto `tenants`, `api_keys`, `audit_log`, `control_plane_state` y `usage_events` (migraciones `0001`–`0003`). Las tablas `providers`, `models`, `prices`, `routes` y `budgets` de este esquema siguen siendo el objetivo de R-08/R-11, no el estado actual.

```sql
-- Extensiones: gen_random_uuid() es nativo en PG13+; pgcrypto solo si se usa digest().
create extension if not exists pgcrypto;

create table tenants (
    id          uuid primary key default gen_random_uuid(),
    slug        text not null unique,
    name        text not null,
    status      text not null default 'active'
                check (status in ('active', 'suspended', 'closed')),
    created_at  timestamptz not null default now(),
    updated_at  timestamptz not null default now()
);

create table api_keys (
    id           uuid primary key default gen_random_uuid(),
    tenant_id    uuid not null references tenants(id) on delete restrict,
    name         text not null,
    key_hash     bytea not null unique,          -- HMAC-SHA256(pepper, key) o SHA-256; nunca la clave en claro
    key_prefix   text not null,                  -- primeros 8 chars para identificar en soporte
    scopes       text[] not null default '{}',
    expires_at   timestamptz,
    revoked_at   timestamptz,
    created_at   timestamptz not null default now(),
    last_used_at timestamptz
);
create index api_keys_tenant_idx on api_keys (tenant_id) where revoked_at is null;

create table providers (
    id          uuid primary key default gen_random_uuid(),
    name        text not null unique,            -- "openai", "groq", "azure-prod"
    kind        text not null,                   -- openai | anthropic | gemini | openai_compatible | azure | bedrock | vertex
    base_url    text not null,
    secret_ref  text not null,                   -- env:OPENAI_API_KEY | vault:path#field
    timeout_ms  integer not null default 30000 check (timeout_ms > 0),
    enabled     boolean not null default true,
    config      jsonb not null default '{}',     -- cabeceras, api-version, deployment, región
    created_at  timestamptz not null default now(),
    updated_at  timestamptz not null default now()
);

create table models (
    id             uuid primary key default gen_random_uuid(),
    provider_id    uuid not null references providers(id) on delete cascade,
    name           text not null,                -- nombre que ve el cliente
    upstream_name  text,                         -- nombre real si difiere
    capabilities   jsonb not null default '{}',  -- {"chat":true,"stream":true,"tools":true,"vision":false,
                                                 --  "json_schema":true,"embeddings":false,"context_window":128000}
    context_window integer check (context_window is null or context_window > 0),
    enabled        boolean not null default true,
    unique (provider_id, name)
);
create index models_name_idx on models (name);

create table prices (
    id                    uuid primary key default gen_random_uuid(),
    model_id              uuid not null references models(id) on delete cascade,
    currency              text not null default 'USD' check (currency = 'USD'),
    input_per_mtok        numeric(14, 6) not null default 0 check (input_per_mtok >= 0),
    output_per_mtok       numeric(14, 6) not null default 0 check (output_per_mtok >= 0),
    embedding_per_mtok    numeric(14, 6) not null default 0 check (embedding_per_mtok >= 0),
    effective_from        date not null,
    source                text,                  -- URL o "manual"; trazabilidad del precio
    created_at            timestamptz not null default now(),
    unique (model_id, effective_from),
    check (input_per_mtok + output_per_mtok + embedding_per_mtok > 0)
);

-- Rutas: patrón de modelo del cliente -> proveedor/modelo, con peso para canary.
create table routes (
    id          uuid primary key default gen_random_uuid(),
    pattern     text not null,                   -- "gpt-4o", "gpt-4*", "claude-*"
    provider_id uuid not null references providers(id) on delete cascade,
    model_id    uuid references models(id) on delete set null,
    weight      integer not null default 100 check (weight > 0),
    priority    integer not null default 0,
    enabled     boolean not null default true,
    created_at  timestamptz not null default now()
);
create index routes_pattern_idx on routes (pattern) where enabled;

create table budgets (
    id           uuid primary key default gen_random_uuid(),
    tenant_id    uuid not null references tenants(id) on delete cascade,
    period_start date not null,                  -- primer día del mes
    token_limit  bigint check (token_limit is null or token_limit >= 0),
    usd_limit    numeric(14, 6) check (usd_limit is null or usd_limit >= 0),
    created_at   timestamptz not null default now(),
    updated_at   timestamptz not null default now(),
    unique (tenant_id, period_start),
    check (token_limit is not null or usd_limit is not null)
);

-- Ledger append-only. No se actualiza ni se borra; retención por partición/exportación.
create table usage_events (
    id                bigserial primary key,
    event_id          uuid not null default gen_random_uuid() unique, -- idempotencia de ingesta
    request_id        text not null,
    idempotency_key   text,
    tenant_id         uuid not null references tenants(id) on delete restrict,
    api_key_id        uuid references api_keys(id) on delete set null,
    provider_name     text not null,             -- snapshot: sobrevive al borrado del proveedor
    model             text not null,             -- snapshot: nombre solicitado
    prompt_tokens     integer not null default 0 check (prompt_tokens >= 0),
    completion_tokens integer not null default 0 check (completion_tokens >= 0),
    cost_usd          numeric(14, 8) not null default 0 check (cost_usd >= 0),
    status_code       integer not null,
    latency_ms        integer check (latency_ms is null or latency_ms >= 0),
    created_at        timestamptz not null default now()
);
create index usage_events_tenant_time_idx on usage_events (tenant_id, created_at desc);
create index usage_events_request_idx on usage_events (request_id);
-- No unique (tenant_id, idempotency_key): dos peticiones facturables pueden
-- reutilizar la key. La idempotencia de ingesta es solo por event_id.
create unique index usage_events_event_id_idx on usage_events (event_id);

create table audit_log (
    id          bigserial primary key,
    actor       text not null,                   -- admin key id, usuario o "system"
    action      text not null,                   -- "tenant.create", "api_key.revoke", "config.patch"
    target_type text not null,
    target_id   text,
    before      jsonb,
    after       jsonb,
    ip          inet,
    created_at  timestamptz not null default now()
);
create index audit_log_created_idx on audit_log (created_at desc);
create index audit_log_target_idx on audit_log (target_type, target_id);
```

**Notas de diseño:**

- `usage_events` crece rápido: en producción, particionar por mes (`partition by range (created_at)`) y exportar antes de borrar. El `bigserial` por partición requiere planificación; alternativa: `uuid` + índice por fecha.
- El ledger no debe bloquear la respuesta. El data plane encola en memoria con límite; si la cola está llena o un lote agota los reintentos, se escribe un dead-letter acotado (event_id, tenant, modelo, tokens, coste; nunca prompts), se incrementa `gateway_ledger_events_total{result="deadletter"}` y se alerta con `LedgerDeadLetters`. Un proceso de ingesta idempotente usa `event_id` para evitar duplicados.
- `api_keys.key_hash` sin pepper es aceptable solo si las keys son aleatorias de alta entropía (≥ 128 bits). Si se permiten keys elegidas por el usuario, usar Argon2id.
- `audit_log` es append-only; los cambios de configuración deben escribir `before/after` redactados.
- Migraciones: una herramienta, un directorio `migrations/`, checksum y bloqueo; el arranque del control plane falla si el esquema no está al día.

---

## 7. Criterios de release

Un release se etiqueta solo si:

- [ ] `go test ./... -race` y `go vet ./...` pasan; el contrato OpenAPI valida.
- [ ] La suite de conformidad pasa contra el upstream falso y al menos un SDK oficial.
- [ ] No hay afirmaciones de rendimiento sin hardware, fecha y comando.
- [ ] El CHANGELOG describe cambios verificables; `VERSION` coincide con la etiqueta.
- [ ] El runbook cubre los incidentes de la release (nuevo proveedor, nueva tabla, nueva alerta).
- [ ] Cambios de seguridad tienen test de regresión (SSRF, scopes, admin fail-closed).
- [ ] La migración de esquema está probada desde la versión anterior.

---

## 8. Qué haría primero (orden de ejecución real)

1. **R-11 + R-14** (3–4 semanas): cuotas por tenant/modelo contra el ledger y métrica de budget restante/burn rate. R-05/R-06/R-07/R-10/R-12 ya están cerrados; esto convierte “gateway bonito” en “servicio facturable”.
2. **R-08** (2–3 semanas): CRUD/versionado de proveedores, rutas y budgets, y propagación de esa configuración entre réplicas. Las claves ya se propagan; la configuración sigue en YAML.
3. **R-30 + R-09** (2 semanas): UI mínima de tenants/keys/consumo y, si el admin va a salir de loopback, identidad de operador (SSO) en vez de una única admin key compartida.
4. **R-28 + R-27** (3 semanas): SLOs medidos, presupuesto de load test, límite de concurrencia y shedding. Las alertas ya están versionadas y validadas con `promtool`; falta demostrar el comportamiento bajo carga.
5. **R-24/R-25/R-29** (opcional, 3–4 semanas): secret manager, PII y Terraform/kind para una entrega enterprise.

**Lo que no haría:** añadir 20 proveedores antes de tener cuotas y configuración; montar una UI antes de que exista el CRUD de configuración que debe editar; optimizar nanosegundos del limiter mientras el negocio sigue sin cuotas medidas.

---

## 9. Estado de las sesiones

### 9.1 Sesión 2026-11-13

Commits de la rama `docs/final` (docs) sobre `main` en `f8663d0`; los cambios de código ya estaban mergeados en `main`:

| Área | Qué quedó cerrado | Dónde mirar |
|---|---|---|
| Streaming | `event: error` sin `[DONE]` en fallo mid-stream y en cierre sin evento terminal (`stream_truncated`); usage real; deadline rodante 60 s; `index` en choices/tool calls | `internal/proxy/handler.go`, `internal/provider/sse.go`, `tests/stream_usage_test.go` |
| Errores | Mapeo 400/404/413/429/502/503/504, `Retry-After` hacia arriba, `param` en `unsupported_parameter` | `internal/proxy/errors.go`, `internal/translate/errors.go` |
| Contrato | Campos desconocidos tolerados en data plane; `json_schema` passthrough; body 8 MiB | `internal/proxy/decode.go`, `internal/types/types.go`, `api/openapi.yaml` |
| Límites | Bucket de tokens (`tokens_per_minute`/`token_burst`), overrides aislados, identidad autenticada, Redis | `internal/ratelimit/*`, `internal/proxy/middleware.go` |
| Budget | Precio por token→por millón, leases TTL + reconciliación, `require_shared_store`, meses UTC, cached tokens | `internal/budget/budget.go`, `internal/pricing/*` |
| Caché | `max_bytes`, `max_ttl`, single-flight, semántico sin doble embedding, stats Redis reales | `internal/cache/*` |
| Hot reload | `auth.enabled`, CORS, `logging.level`, admin key/pepper; bind/port/pprof/formato requieren reinicio; watcher con reintento; Redis no bloquea | `cmd/gateway/main.go`, `internal/config/config.go` |
| Auth/seguridad | Scopes fail-closed, allowlist, keys ≥32, pepper, throttle 401, strict mode, validación `base_url`, ETag/audit/rotación admin, pprof opt-in, bind loopback | `internal/auth/*`, `internal/admin/server.go`, `internal/config/config.go`, ADR-005 |
| Capacidades | `capability.Set/Table` con defaults por proveedor y overrides por modelo/glob; 400 `model_capability_mismatch` antes de llamar; fallback/hedge/streaming filtran por capacidad; `/admin/providers` expone el set; métrica `gateway_capability_mismatches_total` | `internal/capability/*`, `internal/proxy/router.go`, `internal/proxy/handler.go` |
| Idempotencia | `Idempotency-Key` en chat no-stream y embeddings; replay 2xx con `Idempotent-Replayed`; 409 en reuso o duplicado en vuelo; store LRU acotado + Redis cross-réplica; métrica `gateway_idempotency_requests_total` | `internal/idempotency/*`, `cmd/gateway/main.go` |
| Conformance | SDKs oficiales `openai` Python 3.51 y Node 7.57 contra gateway real + upstream falso; chat, streaming con usage, tools, embeddings, `/v1/models`, 404 e idempotencia en el job `conformance` | `tests/conformance/*`, `.github/workflows/ci.yaml` |
| CI/deploy | golangci-lint v2, cobertura `-coverpkg` + gate 65 %, Redis service, gate OpenAPI (Redocly cero warnings + oasdiff breaking), multiarch+SBOM+cosign, NetworkPolicy/SA/topology, perfil prod, `GATEWAY_ENV`/`GATEWAY_REPLICAS`, ConfigMap con `redis_url` | `.github/workflows/*`, `deploy/k8s/*`, `docker-compose.yaml` |
| Docs | README/RUNBOOK/ARCHITECTURE/OpenAPI/SECURITY/CONTRIBUTING/BENCH/ROADMAP sincronizados; ADR-005; cobertura medida 66.0 % y benchmarks locales | este repo |
| Tests | Cobertura real 66.0 % (`-coverpkg=./...`, 2026-11-13, `f8663d0`); suite de integración Redis con `-tags=integration` (requiere `REDIS_URL`) | `go test ./... -coverpkg=./...`, `go test -tags=integration ./...` |

**Lo que seguía pendiente el 2026-11-13 (histórico, superado por 9.2):** Postgres/control plane persistente, CRUD de tenants/keys, ledger de uso y reconciliación, cuotas por tenant contra ledger, proveedor OpenAI-compatible genérico y adaptadores enterprise, UI, SLOs medidos, load/chaos testing, `/metrics` autenticado, secret manager, PII, mTLS y Helm/Terraform/e2e.

### 9.2 Ronda 2026-12-01 (hardening v1.3.0)

Base `main` @ `e232acc`; HEAD de código `e469ffb`. Ocho ramas de código mergeadas con `--no-ff`, más esta rama de documentación:

| Rama | Merge | Qué cerró |
|---|---|---|
| `fix/gemini-schema` | `fc5b254` | A1: el sanitizador Gemini ya no muta el schema compartido (crash con hedge) y devuelve copia. |
| `fix/identity` | `76dd635` | H10/H16: `internal/tenant`, `X-Tenant-ID` sin autoridad, `anonymous` con auth off, rate limit por peer, `X-Request-ID` validado. |
| `fix/ledger` | `2c7b9b8` | H2/H3: migración 0003 sin unique global de idempotencia, dead-letter acotado, métrica y alerta. |
| `fix/dataplane` | `e2e95de` | A2–A9: timeout de primer chunk con breaker/fallback, error primario preservado, `resilience.hedge.timeout`, modelo efectivo, CORS único, replay con Request-ID, `max_ttl: 0`, OpenAPI 405/500. |
| `fix/billing` | `0db433d` | H4/H15: cache-write de Anthropic tarifado, label `model` acotado. |
| `chore/ops-ci` | `eaa8ca5` | H5–H8: Postgres real en CI, `deploy-validate`, `PrometheusRule`/job en Helm, tracing sin passwd, compose limpio, digests Docker, Dependabot y `go mod tidy`. |
| `fix/auth-throttle` | `2691240` | H1/H11/H13: throttle que valida antes de bloquear, `trusted_proxies` desplegado, admin loopback por defecto, reload documentado. |
| `fix/control-security` | `e469ffb` | H9/H14: `/metrics` con token opcional y rotación de keys caducadas rechazada. |
| `docs/release-v1.3` | esta rama | A10/H12/H17/H18: README, ROADMAP, RUNBOOK, SECURITY, ARCHITECTURE, PROVIDERS, OpenAPI, CHANGELOG y VERSION. |

**Commits:** **53** desde `e232acc` hasta `e469ffb` (45 sin merge + 8 merges), más 7 commits de esta rama de docs = **60**.

**Gates medidos (2026-12-01, Go 1.26 en Docker):**

- `go vet ./...` limpio; `go test ./... -race -count=1 -shuffle=on` verde.
- Cobertura **67.8 %** con `-coverpkg=github.com/Francisco-cor/LLM-API-Gateway/...`; floor de CI 65 %.
- `golangci-lint v2.15.0`: 0 issues.
- `make deploy-validate`: `helm lint --strict` OK; kubeconform 5/5 (chart) y 10/10 (K8s) válidos; `promtool` 23 reglas; compose dev/prod OK; actionlint y shellcheck OK.
- Integración Redis+Postgres: **28 PASS, 0 SKIP** con `REQUIRE_REDIS=1`/`REQUIRE_POSTGRES=1`.
- `go.mod`: **10 módulos directos**; **23 familias** `gateway_*` en `internal/metrics/metrics.go`.

**Pendiente real:** R-08 (config CRUD/versionado), R-11/R-14 (cuotas y burn rate), R-30 (UI), R-28 (SLOs/Alertmanager), R-27 (backpressure/load), R-24/R-25 (secret manager/PII) y R-29 (Terraform/kind).

## 10. Enlaces

- [`ARCHITECTURE.md`](ARCHITECTURE.md) — cómo funciona hoy.
- [`RUNBOOK.md`](RUNBOOK.md) — operación e incidentes.
- [`../SECURITY.md`](../SECURITY.md) — reporte y modelo de amenazas.
- [`../api/openapi.yaml`](../api/openapi.yaml) — contrato HTTP.
- [`adr/ADR-004-professionalization.md`](adr/ADR-004-professionalization.md) — decisiones de este plan.
- [`adr/ADR-005-fail-closed-auth-and-strict-mode.md`](adr/ADR-005-fail-closed-auth-and-strict-mode.md) — auth fail-closed y modo strict implementados.
