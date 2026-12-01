# RUNBOOK — operación del gateway

> **Audiencia:** quien esté de guardia con acceso al cluster, al admin API y a Redis/Prometheus.
> **Principio:** primero confirmar el síntoma con datos, después mitigar, después entender. No reinicies “por si acaso”: el gateway drena y el estado de budget/limiter vive en Redis o en memoria.
> SLOs de este documento son **propuestos**; las alertas de §7 son las reglas reales de `deploy/prometheus/rules/gateway.yaml`.

---

## 1. Mapa de componentes

| Componente | Puerto por defecto | Qué hace | Dónde mirar |
|---|---|---|---|
| Gateway HTTP | `8080` | `/v1/*`, `/health*`, `/metrics` | `cmd/gateway/main.go` |
| Admin API | `8081`, bind `127.0.0.1` por defecto | `/admin/*`, pprof opt-in | `internal/admin/server.go` |
| pprof | **no tiene puerto propio** | Rutas `/debug/pprof/*` dentro del admin, solo si `admin.pprof_enabled: true` | `internal/admin/server.go` |
| Redis | `6379` | rate limit distribuido, cache, budget | `internal/redisstore` |
| Postgres | — | control plane opt-in (tenants/API keys, auditoría, revisión) y ledger de uso append-only | `internal/controlplane`, `internal/ledger`, `migrations/` |

**Gotcha de Docker Compose:** `docker-compose.yaml` publica `8081`, pero `config.yaml` no define `admin.port`/`admin.bind_address`; el default es `127.0.0.1:8081` **dentro del contenedor**. Desde el host no se alcanza. Para operar el admin en local usa `config.dev.yaml` o define `admin.bind_address: 0.0.0.0` en un perfil propio y protégelo con red/firewall. En Kubernetes, `deploy/k8s/configmap.yaml` fija `127.0.0.1` y el base no crea Service admin: opera con `kubectl -n llm-gateway port-forward deploy/llm-api-gateway 8081:8081` (funciona con loopback). Para exponerlo en la red del cluster, cambia a `0.0.0.0` solo con una NetworkPolicy/mTLS que restrinja el 8081 y el namespace de operadores etiquetado `llm-gateway.io/role=operations`.

---

## 2. Arranque y comprobaciones básicas

```bash
# local
go run ./cmd/gateway -config config.dev.yaml

# binario
make build && ./bin/gateway -config config.dev.yaml

# docker (el contenedor trae su propio config.yaml)
docker build -t llm-api-gateway .
docker run --rm -p 8080:8080 \
  -e OPENAI_API_KEY="$OPENAI_API_KEY" \
  -e ADMIN_API_KEY="$ADMIN_API_KEY" \
  llm-api-gateway

# compose (usa .env y config.yaml)
cp .env.example .env   # edítalo: al menos una API key; sin .env, los servicios dev arrancan sin claves
docker compose up --build -d
docker compose ps
docker compose logs -f gateway
```

Comprobaciones en orden:

```bash
curl -sS http://localhost:8080/health | jq
# {"status":"ok","uptime_seconds":...,"start_time":"...","ready":true}

curl -sS -o /dev/null -w '%{http_code}\n' http://localhost:8080/livez   # 200
curl -sS -o /dev/null -w '%{http_code}\n' http://localhost:8080/readyz  # 200 si hay >=1 provider sano

curl -sS http://localhost:8080/health/providers | jq
curl -sS http://localhost:8080/v1/models | jq '.data[].id'

# si auth está activo
curl -sS http://localhost:8080/v1/models \
  -H "Authorization: Bearer $GATEWAY_API_KEY" | jq '.object'
```

Semántica exacta:

- `/health` y `/livez` devuelven **200 siempre** mientras el proceso viva; `ready` refleja el drenaje.
- `/readyz` devuelve **503** si `ready=false` (drenando) o si **0 proveedores** están sanos; en caso contrario 200. Cachea el resultado `health.readiness_cache_ttl` (15 s por defecto, 30 s en `config.prod.yaml`).
- `/health/providers` devuelve **200 incluso con `overall: degraded`**; no es un probe de Kubernetes. Con `health.skip_expensive_checks: true`, Anthropic aparece como `skipped`; `/readyz` lo cuenta como sano, pero `/health/providers` marca `overall: degraded` porque cualquier estado distinto de `healthy` degrada el agregado. **Es esperado, no es un incidente.**
- `/metrics` es Prometheus. Es público por defecto; si defines `server.metrics_token` exige `Authorization: Bearer <token>` (401 sin él), y `/livez`/`/readyz` siguen públicos. Restringe además el acceso por red.

---

## 3. Recarga de configuración y rollback

Tres caminos, todos validan antes de aplicar:

```bash
# 1. admin API (lee el archivo configPath del proceso)
curl -sS -X POST http://127.0.0.1:8081/admin/reload \
  -H "Authorization: Bearer $ADMIN_API_KEY" | jq
# {"status":"reloaded"}  | 400 {"error":"..."} con la config anterior intacta

# 2. SIGHUP
kill -HUP "$(pgrep -f 'gateway -config')"

# 3. watcher de archivo (poll 1 s + debounce 100 ms)
$EDITOR config.yaml   # al guardar, recarga sola
```

Si la recarga falla:

1. El error se registra como `admin reload failed`, `SIGHUP reload failed` o `watch reload failed, keeping old config`; el watcher añade `config watcher retrying` y reintenta con backoff (hasta 10 s) sin perder el cambio pendiente.
2. La configuración anterior sigue activa: `applyConfig` valida y construye proveedores/precios/Redis **antes** de mutar el registro y los handlers.
3. Un fallo de Redis **ya no aborta la recarga**: `redisStore.ReplaceURL` solo se intenta cuando la URL cambió y, si falla, se registra `redis backend update failed; keeping previous backend`, se conserva la conexión previa y el resto de knobs (auth, límites, proveedores, caché) se aplica igualmente. El budget fallará cerrado si está configurado para ello.
4. Corrige el archivo y repite; no hace falta reiniciar.

Rollback real (config válida pero incorrecta):

```bash
git diff -- config.yaml                 # o usa tu copia/backup
git checkout -- config.yaml             # si el archivo está versionado
curl -sS -X POST http://127.0.0.1:8081/admin/reload \
  -H "Authorization: Bearer $ADMIN_API_KEY"
```

**Importante:** `server.port`, `server.read_timeout`/`write_timeout`, `server.metrics_token`, `admin.port`, `admin.bind_address`, `admin.pprof_enabled`, `ledger.*`, `control_plane.*` y `logging.format` requieren reinicio. Al recargar **se aplica el resto de la configuración** y esos campos se reportan como deferred/warnings; el proceso sigue con el valor anterior hasta el reinicio (no es un error). `POST /admin/reload` los devuelve en `warnings`; `SIGHUP` y el watcher solo los registran en el log. `logging.format` mantiene el handler actual con un warning y no aparece en `warnings`. La **admin key sí se rota en caliente** (§4.6). También se recargan `auth.enabled`, la pepper, CORS, `logging.level`, rate limit (incluido token bucket), cache, resiliencia, rutas, health, budget, pricing y proveedores. `PATCH /admin/config` solo expone rate limit, cache, health, resiliencia, routing y logging; auth/CORS/proveedores se cambian editando el archivo y recargando. **El PATCH es solo en memoria**: no reescribe el YAML (evita filtrar secretos resueltos y funciona con ConfigMap read-only); para persistir, edita el archivo y recarga.

### 3.1 Modo strict

`--strict` o `GATEWAY_ENV=prod` aplican una validación adicional **al arrancar y en cada recarga**. Si falla, el proceso no arranca o la recarga se rechaza conservando la config anterior. Exige:

- `auth.enabled: true`, keys de ≥ 32 caracteres con al menos un scope.
- `admin.api_key` presente, `admin.allow_insecure: false`, `admin.pprof_enabled: false`.
- CORS sin `*`.
- `base_url` https, sin hosts locales/privados/loopback/link-local ni metadata (`169.254.169.254`, `100.100.100.200`, `fd00:ec2::254`) salvo `allow_private: true`; los metadata hosts se bloquean siempre.
- `REDIS_URL` cuando rate limit o budget están activos, y `rate_limit.budget.require_shared_store: true` si hay budget.

Los K8s manifests ya definen `GATEWAY_ENV=prod`; Compose lo usa en el perfil `prod`. Para reproducir un fallo típico:

```bash
GATEWAY_ENV=prod ./bin/gateway -config config.dev.yaml
# strict config validation: strict validation failed:
#   auth.enabled must be true in strict mode
#   ...
```

No hay un flag para “degradar” strict en caliente: quitar `GATEWAY_ENV` exige reiniciar. Si el problema es una recarga, corrige el YAML y vuelve a recargar.

Rollback de despliegue:

```bash
kubectl -n <ns> rollout history deploy/llm-api-gateway
kubectl -n <ns> rollout undo deploy/llm-api-gateway
kubectl -n <ns> rollout status deploy/llm-api-gateway --timeout=120s
```

---

## 4. Incidentes

### 4.1 Redis caído o inalcanzable

**Síntomas:** errores `redis ping: ...` al arrancar o recargar; logs de arranque `redis backend unavailable, using local fallbacks`; latencia de rate limit/cache alterada; budget devolviendo 503.

**Qué hace el gateway, por subsistema:**

| Subsistema | Comportamiento | Consecuencia |
|---|---|---|
| Rate limit | `RedisLimiter` cae al limiter local del proceso y marca `degraded` internamente; no hay métrica expuesta para ese flag | Cada réplica aplica su propio cupo: el límite global efectivo se multiplica por el número de réplicas |
| Cache | Si Redis estaba activo, `Get` falla → miss y `Set` falla en silencio; **no hay fallback automático a memoria** | Se pierde el ahorro; el tráfico sigue |
| Budget | Con `require_shared_store: true` (recomendado y obligatorio en strict), `Reserve` devuelve `ErrUnavailable` → **503 `budget_unavailable`** (fail-closed). Sin ese flag, cae a contabilidad por proceso y multiplica la cuota por réplica | No se permite gasto sin control cuando el operador lo exige |

Diagnóstico:

```bash
redis-cli -u "$REDIS_URL" ping
redis-cli -u "$REDIS_URL" info clients | head
redis-cli -u "$REDIS_URL" --scan --pattern 'ratelimit:*' | head
redis-cli -u "$REDIS_URL" --scan --pattern 'budget:*' | head
kubectl -n <ns> logs deploy/llm-api-gateway --since=15m | grep -Ei 'redis|budget_unavailable'
```

Mitigación:

- Si el budget está en 503 y el negocio prefiere disponibilidad, **no desactives el budget a ciegas**: cambia temporalmente `rate_limit.budget.enabled: false` y recarga, dejando constancia; o restaura Redis. Un budget desactivado es gasto sin límite.
- Si el rate limit se dispara por réplicas, restaura Redis; el fallback local no es una solución de capacidad.
- Si el cache era crítico, reinicia con Redis sano: `buildCache` elige Redis solo si el store está activo al construir/recargar; no se cambia en caliente de Redis a memoria sin recarga.

Recuperación: al volver Redis, las operaciones exitosas limpian `degraded` en el limiter automáticamente. Para el cache, fuerza una recarga (`POST /admin/reload`) para reconstruir el backend si el store ya está activo. La recarga no se bloquea por Redis: los knobs que no dependen de él se aplican aunque el ping falle; corrige `redis_url` y vuelve a recargar cuando Redis esté disponible.

### 4.2 Proveedor devolviendo 429 / 5xx

**Síntomas:** `X-Gateway-Provider` apunta a un proveedor concreto; `gateway_provider_errors_total` sube; el cliente recibe el estado que corresponda al fallo. El gateway ya **no colapsa todos los errores en 502**:

| Upstream | Respuesta del gateway | `type` / `code` |
|---|---|---|
| 400 / 422 | **400** | `invalid_request_error` (o `unsupported_parameter` con `param`) |
| 404 | **404** | `model_not_found` |
| 413 | **413** | `request_too_large` |
| 429 | **429** | `rate_limit_error` / `rate_limit_exceeded`; `Retry-After` redondeado hacia arriba |
| 401 / 403 | **502** | `provider_error` / `provider_auth_error` (nunca se reenvía el cuerpo de auth del upstream) |
| 503 / 504 | **503** | `provider_error` / `provider_unavailable` |
| resto de 5xx / red | **502** | `provider_error` / `provider_error` |

`Retry-After` se redondea hacia arriba al segundo y nunca baja de 1. Un 429 del proveedor **sí se devuelve como 429** si se agotan los fallbacks; el 429 local del limiter usa `rate_limit_exceeded` y el del budget `insufficient_quota`.

Diagnóstico:

```bash
# tasa de errores por proveedor
curl -sS http://localhost:8080/metrics | \
  grep -E 'gateway_provider_errors_total|gateway_requests_total'

# circuit breaker: 0=closed, 1=open, 2=half-open
curl -sS http://localhost:8080/metrics | grep gateway_circuit_state

# logs recientes
kubectl -n <ns> logs deploy/llm-api-gateway --since=10m | \
  grep -E 'provider failed|fallback|circuit open|429|5[0-9][0-9]'
```

Mitigación:

1. Confirma si es un proveedor o todos: mira `X-Gateway-Provider` y el label `provider`.
2. Si es uno solo y hay fallback sano, el gateway ya lo está usando. Si no hay fallback, añade otro proveedor al `fallback_chain` y recarga (requiere key/config).
3. Si el proveedor está en 429 sostenido, reduce tráfico o sube el límite en el proveedor; el `Retry-After` del upstream se propaga al cliente.
4. Para retirar temporalmente un proveedor: quita su key del entorno/config, ajusta `fallback_chain` y recarga. No hay flag `enabled` por proveedor en esta versión.
5. Si el problema es de credenciales (401/403), el circuito puede abrirse; rota la key (`providers.<name>.api_key`) y recarga.

### 4.3 Circuit breaker abierto

**Síntoma:** logs `circuit open, skipping primary/fallback`; `gateway_circuit_state{provider="..."} 1`; tráfico desviado o 502 si no hay alternativas.

- Se abre tras `resilience.circuit.failure_threshold` fallos (5 por defecto), permanece `open_timeout` (30 s) y pasa a `half-open` con 1 probe (`half_open_max=1`).
- **No hay endpoint para resetearlo.** Se cierra solo con un probe exitoso o reiniciando el proceso. Reiniciar solo uno de varios pods deja estados distintos: es aceptable porque el breaker es local.
- Si el probe de half-open falla, vuelve a abrir. Verifica la causa (key, cuota, 5xx) antes de reiniciar.

```bash
curl -sS http://localhost:8080/metrics | grep 'gateway_circuit_state'
kubectl -n <ns> logs deploy/llm-api-gateway --since=10m | grep -i circuit
```

### 4.4 Presupuesto agotado (`429 insufficient_quota`) o backend no disponible (`503 budget_unavailable`)

**Síntomas:** 429 con `{"error":{"code":"insufficient_quota",...}}`; o 503 `budget_unavailable` cuando Redis está configurado y `require_shared_store: true`. El budget es mensual por tenant, con meses **UTC** (`YYYY-MM`); sin Redis compartido es por réplica.

Diagnóstico:

```bash
# claves de budget: hash del tenant + mes UTC. Solo lectura; no editar a mano.
redis-cli -u "$REDIS_URL" --scan --pattern 'budget:*'
redis-cli -u "$REDIS_URL" hgetall 'budget:<hash>:2026-11'
# tokens / usd consumidos y reservas pendientes
```

- `rate_limit.budget.enabled`, `monthly_tokens`, `monthly_usd`, `cost_per_token_usd`, `require_shared_store`, `reservation_ttl` y el catálogo `pricing` están en config.
- Los precios del catálogo son **USD por 1M tokens**; `cost_per_token_usd` se convierte a por-millón al construir el catálogo (0.00001 USD/token = 10 USD/1M). Los tokens de prompt cacheados se cobran a `cache_read_per_million_tokens_usd` si está definido.
- Las reservas son **leases**: si un `Commit`/`Cancel` no llega, la cuota se recupera tras `reservation_ttl` (10m por defecto). El reconciliador recorre cada minuto los tenants con keys y libera leases vencidas; no hay que borrar claves a mano.
- `pricing.unknown_model_policy: reject` produce `503 pricing_unavailable` en vez de estimar; revisa que el modelo tenga precio.
- El ajuste posterior (`CommitWithRetry`) puede fallar si el consumo real supera la estimación; queda en logs como `budget adjustment exceeded estimate` o `stream budget adjustment exceeded estimate`, pero la llamada ya se hizo. La lease vence sola si no se pudo commitear.
- Cambiar límites a media mes no borra el consumo: `UpdateConfig` conserva el uso; bajar el límite puede dejar al tenant inmediatamente por encima.
- `require_shared_store: true` es obligatorio en strict y recomendado con >1 réplica. Sin él, `GATEWAY_REPLICAS>1` emite un warning `budget enabled without require_shared_store...`.
- Para una emergencia, sube `monthly_usd`/`monthly_tokens` y recarga; no borres la clave de Redis salvo que aceptes reiniciar el contador del mes (y documenta el incidente).

### 4.5 Stream SSE cortado o truncado

**Contrato:** un stream completo termina con `finish_reason`/usage del proveedor y `data: [DONE]`. Si el proveedor corta la conexión o cierra sin evento terminal, el gateway emite:

```text
event: error
data: {"error":{"message":"provider stream truncated","type":"provider_error","code":"stream_truncated"}}
```

y **no emite `[DONE]`**. `[DONE]` significa éxito; un cliente que lo viera tras una truncación registraría una respuesta incompleta como buena. Un fallo mid-stream del proveedor sigue el mismo camino (`event: error`, sin `[DONE]`).

**Síntomas:** el cliente recibe chunks y luego `event: error` sin `[DONE]`; log `stream provider error` o `stream truncated before terminal event`; `gateway_provider_errors_total{code="stream_truncated"}` sube.

Causas típicas:

- El proveedor cortó la conexión o superó su timeout (`providers.<name>.timeout`, 30 s por defecto).
- El cliente desconectó: el handler termina por `r.Context().Done()` y **no** hay reanudación (no hay resume por `Last-Event-ID`).
- El cliente dejó de leer: el deadline de escritura es **rodante de 60 s** y se renueva antes de cada chunk; si no hay escritura posible, se corta en vez de pinchar el proveedor indefinidamente.
- Error antes del primer chunk: se intenta fallback; si todos fallan, el estado mapeado (400/404/413/429/502/503/504) se devuelve antes de abrir SSE.
- El uso real llega en el chunk final del proveedor cuando `stream_options.include_usage` está activo; si nunca llega, el budget commitea la estimación y deja el warning `stream ended without provider usage`.

Qué hacer:

```bash
kubectl -n <ns> logs deploy/llm-api-gateway --since=10m | \
  grep -E 'stream provider error|stream truncated|stream completed|stream circuit open'
curl -sS http://localhost:8080/metrics | grep -E 'gateway_stream_(ttft|duration)_seconds|gateway_provider_errors_total'
```

- Si es un proveedor, el fallback ya se intentó antes del primer byte. Un stream ya iniciado **no se puede mover** a otro proveedor sin romper el contrato; el cliente debe reintentar y tratar `event: error` como fallo.
- No hay caché para streaming (`stream:true` nunca se cachea), así que un reintento vuelve a costar.
- Si el patrón es sistémico, reduce `max_tokens` o sube timeouts; documenta el proveedor y la hora.

### 4.6 Rotación de claves

**Keys de tenant (`auth.keys`):** se recargan en caliente.

1. Añade la key nueva con el mismo `tenant`/`scopes` (≥ 32 caracteres en producción), sin quitar la vieja.
2. `POST /admin/reload` o `SIGHUP`.
3. Migra clientes.
4. Marca la vieja como `expires_at` pasada o elimínala y recarga.
5. Verifica 401 con la vieja y 200 con la nueva.

**Keys del control plane (Postgres):** `POST /admin/tenants/{slug}/keys/{id}/rotate?overlap=15m` crea la nueva key y programa la vieja para dejar de autenticar en `now + overlap` (máximo 24h). La respuesta trae `key` (solo una vez) y `previous_key_retires_at`. Despliega la nueva antes del corte; con `overlap=0` la vieja se revoca de inmediato. La propagación a réplicas es ≤ `control_plane.reload_interval` (5s por defecto). No necesitas `SIGHUP`. Una key de origen ya caducada se rechaza con `400` (`source key expired at ...; create a new key instead`): crea una key nueva, no rotes una credencial muerta.

**Pepper (`auth.key_pepper` / `AUTH_KEY_PEPPER`):** se re-hashean las keys al recargar; cambiar la pepper no requiere migración en disco, pero invalida cualquier hash calculado con la anterior. Rota pepper y keys en la misma recarga para no dejar una ventana con hashes mixtos.

**Admin key (`ADMIN_API_KEY`):** se **rota en caliente**. `applyConfig` llama a `adminSrv.SetAPIKey` y `SetRequireAuth`; no hace falta reiniciar ni hacer rolling por la key en sí. Procedimiento:

1. Añade la key nueva al Secret/entorno del que se expande `admin.api_key` y recarga (o usa `PATCH`/`SIGHUP` con el archivo actualizado).
2. Comprueba `GET /admin/config` con la nueva (200) y con la vieja (401).
3. Retira la vieja y recarga otra vez.
4. Durante la ventana, ambas no conviven: el swap es atómico por proceso; con varias réplicas cada una cambia cuando recarga. Si necesitas solape entre réplicas, haz la rotación en dos fases y verifica réplica a réplica.

**Keys de proveedor (`providers.<name>.api_key`):** se recargan si vienen de variables de entorno expandidas al leer el archivo; el proceso no relee el entorno, así que en la práctica reinicia el pod o usa un secret manager (roadmap R-24). En Docker/K8s, actualiza el Secret y haz rolling update.

**Verificación:**

```bash
curl -sS -o /dev/null -w '%{http_code}\n' http://localhost:8080/v1/models \
  -H "Authorization: Bearer $NEW_KEY"   # 200
curl -sS -o /dev/null -w '%{http_code}\n' http://localhost:8080/v1/models \
  -H "Authorization: Bearer $OLD_KEY"   # 401 tras la retirada
```

### 4.7 Profiling (pprof)

pprof está **deshabilitado por defecto** y, cuando se habilita, vive en el mux del admin (`:8081`), no en `:6060`. Requiere reinicio porque las rutas se registran al construir el handler.

```yaml
admin:
  pprof_enabled: true
  api_key: ${ADMIN_API_KEY}
  bind_address: 127.0.0.1   # o 0.0.0.0 solo si hay red/ACL
```

```bash
# heap (30s de muestreo por defecto no; heap es instantáneo)
curl -sS -H "Authorization: Bearer $ADMIN_API_KEY" \
  'http://127.0.0.1:8081/debug/pprof/heap' -o /tmp/heap.prof
go tool pprof -http=:9091 /tmp/heap.prof

# CPU 30s
curl -sS -H "Authorization: Bearer $ADMIN_API_KEY" \
  'http://127.0.0.1:8081/debug/pprof/profile?seconds=30' -o /tmp/cpu.prof
go tool pprof -http=:9091 /tmp/cpu.prof

# goroutines (texto)
curl -sS -H "Authorization: Bearer $ADMIN_API_KEY" \
  'http://127.0.0.1:8081/debug/pprof/goroutine?debug=1'
```

Un heap dump contiene claves de proveedor y prompts en memoria: trátalo como secreto, no lo subas a un ticket y bórralo al terminar. Deshabilita pprof y reinicia cuando acabes.

### 4.8 Drenaje y apagado

`SIGTERM`/`SIGINT`:

1. `health.SetReady(false)` → `/readyz` 503.
2. Espera 5 s para que kube-proxy/ LB retiren el endpoint.
3. `Shutdown` del admin (5 s) y del gateway (30 s).
4. Cierra limiter/Redis.

El peor caso del shutdown es 5 s de pre-drenado + 5 s de admin + 30 s de drain = **40 s**; el manifiesto usa 45 s de margen. Si el pod tarda más, revisa streams largos: no reduzcas `terminationGracePeriodSeconds` por debajo de 40 s sin medir.

### 4.9 Admin: ETag, `If-Match` y auditoría

`GET /admin/config` devuelve un `ETag` opaco que identifica la configuración efectiva. `PATCH /admin/config` acepta `If-Match`:

```bash
etag=$(curl -sS -D - -o /tmp/cfg.json http://127.0.0.1:8081/admin/config \
  -H "Authorization: Bearer $ADMIN_API_KEY" | awk -F': ' 'tolower($1)=="etag"{print $2}' | tr -d '\r')

curl -sS -X PATCH http://127.0.0.1:8081/admin/config \
  -H "Authorization: Bearer $ADMIN_API_KEY" \
  -H "Content-Type: application/json" \
  -H "If-Match: $etag" \
  -d '{"rate_limit":{"requests_per_minute":120}}'
# 200 {"status":"patched","etag":"..."}
```

- Si el `ETag` no coincide, la respuesta es **409** con `{"error":"config version does not match If-Match; reload and retry","etag":"<actual>"}`. Vuelve a leer, reaplica el cambio y reintenta. Sin `If-Match` (o con `*`) el PATCH sobrescribe, como antes.
- Los PATCH se serializan con un mutex: el read-modify-apply no se entrecruza con otro PATCH.
- Cada intento autenticado (éxito, fallo, bloqueo, reload, PATCH, conflicto) emite un registro `admin_audit` con actor fingerprint, acción y detalle. Los secretos y valores del patch se resumen/redactan. Busca `admin_audit` en logs:
  ```bash
  kubectl -n <ns> logs deploy/llm-api-gateway --since=1h | grep admin_audit
  ```
- El rate limit de fallos de admin es por IP de proceso (20 fallos/minuto → 429 con `Retry-After`). No es estado compartido.

### 4.10 Scopes, 401 y 403

Con `auth.enabled: true`:

- Cada ruta `/v1/*` tiene un scope obligatorio: `POST /v1/chat/completions` → `chat:write`; `POST /v1/embeddings` → `embeddings:write`; `GET /v1/models` → `models:read`. Una ruta `/v1/*` no mapeada se **deniega por defecto** (403), no se trata como pública.
- Una key sin el scope recibe **403** con `WWW-Authenticate: Bearer error="insufficient_scope", scope="..."` y `code: insufficient_scope`. No es un problema de credencial: no rotes la key, corrige los scopes.
- Key ausente, inválida o expirada → **401** `invalid_api_key`. Tras 20 fallos por IP en un minuto, el gateway devuelve **429** `too_many_authentication_failures` con `Retry-After` (estado local al proceso).
- `auth.enabled` se puede activar/desactivar con `SIGHUP`/reload; el middleware ya está instalado.
- El tenant se deriva **solo** de la key autenticada: se ignora y se sobrescribe cualquier `X-Tenant-ID` del cliente. Con auth desactivada no hay tenant: todo va a `anonymous` y `X-Tenant-ID` se ignora (solo se copia al log para correlación); el rate limit se ancla al peer.
- Las keys deben tener ≥ 32 caracteres si `admin.allow_insecure` es false. En dev se permite una key corta; en strict nunca.

### 4.11 429 `too_many_authentication_failures` (throttle de credenciales)

**Síntomas:** clientes **sin credencial o con una API key inválida** reciben 429 con `{"error":{"code":"too_many_authentication_failures"}}` y `Retry-After`, a menudo varios a la vez. Una key **válida** ya no recibe este 429: si la ves, comprueba que el `code` no sea `rate_limit_exceeded` (limiter del tenant) ni `insufficient_quota` (budget).

**Causa:** el limiter de credenciales fallidas cuenta 401 por IP y ventana (20 fallos/minuto por defecto, estado local a cada proceso). La credencial se valida **antes** de consultar el throttle: una key válida pasa y resetea su contador, y solo los intentos inválidos se bloquean. El bucket sigue siendo por IP de origen: si todo el tráfico entra por ingress-nginx y `server.trusted_proxies` está vacío, `RemoteAddr` es la IP del pod del ingress para todos los clientes, así que 20 fallos anónimos pueden dejar sin servicio a los clientes **inválidos** de esa réplica (los válidos siguen pasando). Mira el cuerpo/`code` para distinguirlo del rate limit y del budget.

**Comprobación:** el 429 de auth incluye `Retry-After`; el de rate limit también, así que confirma el `code` del cuerpo. Para ver la IP con la que se contabiliza cada petición, usa el log de acceso del ingress o reproduce con `curl -i` desde dos orígenes distintos.

**Mitigación:** declara los CIDR de los pods/servicio de ingress-nginx (o del balanceador que preserve `X-Forwarded-For`) en `server.trusted_proxies`:

```bash
# CIDR de pods de ingress-nginx (ajusta namespace/selector a tu instalación)
kubectl -n ingress-nginx get pods -o wide -o jsonpath='{range .items[*]}{.status.podIP}{"\n"}{end}'
# o el ClusterIP del Service del controller
kubectl -n ingress-nginx get svc ingress-nginx-controller -o jsonpath='{.spec.clusterIP}{"\n"}'
```

```yaml
server:
  trusted_proxies: ["10.244.0.0/16"]   # ejemplo: CIDR de pods de ingress-nginx
```

El gateway solo lee `X-Forwarded-For` cuando el peer TCP pertenece a esa lista; sin ella, la cabecera se ignora y no se puede spoofear un bucket ajeno. Tras el cambio cada cliente tiene su propio bucket y **una key válida nunca se bloquea por fallos de otro cliente**: un acierto resetea el contador. El mismo campo y semántica aplican al admin (`:8081`). Si no puedes fijar el CIDR del ingress (rango dinámico), usa una subred dedicada para el controller y ese rango; el throttle sigue siendo local a cada réplica.

### 4.12 Cuerpos grandes (413)

Chat y embeddings aceptan hasta **8 MiB** (`MaxBytesReader`), pensado para visión/audio. Por encima, la respuesta es **413** `invalid_request_error` con `request body too large (max 8MiB)`, antes de parsear el JSON. El PATCH de admin mantiene su propio límite de 1 MiB. El data plane tolera campos desconocidos; el plano de control (config, admin) sigue rechazándolos.

---

### 4.13 Ledger de uso retrasado, con errores o descartando eventos

**Síntomas:** `gateway_ledger_events_total{result="dropped"}`, `{result="failed"}` o `{result="deadletter"}` sube; `gateway_ledger_write_errors_total` sube; `usage_events` deja de crecer; logs `usage ledger batch dropped after write failures` o `usage ledger event dead-lettered` (con `reason="queue_full"`, `"write_failed"` o `"shutdown"`); alerta `LedgerDeadLetters`.

**Comprobar:**

```bash
# cola y resultado de escrituras
curl -s localhost:8080/metrics | grep -E 'gateway_ledger_(events_total|queue_depth|write_errors_total)'

# ¿la tabla crece? (usa la URL del Secret, no la pegues en tickets)
psql "$LEDGER_POSTGRES_URL" -c "select count(*), max(created_at) from usage_events;"
psql "$LEDGER_POSTGRES_URL" -c "select * from schema_migrations order by version;"

# errores recientes del gateway
kubectl -n <ns> logs deploy/llm-api-gateway --since=15m | grep -i ledger

# eventos dead-letter (una línea por evento perdido, con todos los campos)
kubectl -n <ns> logs deploy/llm-api-gateway --since=24h \
  | grep 'usage ledger event dead-lettered' > dead-letters.log
```

**Interpretación:**

- `queue_depth` alto y `dropped`/`deadletter` subiendo: el writer no vacía la cola. Revisa latencia/permisos de Postgres; subir `ledger.queue_size`/`batch_size` exige reinicio. El límite es deliberado: **nunca se bloquea una completion**; si la cola se llena, se pierde el evento, se cuenta y se escribe el dead-letter con `reason="queue_full"`.
- `write_errors_total` subiendo con `failed`: cada lote se reintenta `max_attempts` con backoff y, si sigue fallando, se descarta. Cada evento descartado queda en una línea `usage ledger event dead-lettered` con `reason="write_failed"` (o `"shutdown"` si el drenaje de SIGTERM no pudo escribir). No hay spool durable: el log es la copia de recuperación (replay abajo).
- `schema_migrations` con checksum distinto: alguien editó una migración ya aplicada. El arranque falla con `checksum mismatch`; no edites migraciones aplicadas: añade una nueva o restaura la versión que las aplicó.
- Si Postgres cae **después** del arranque, el gateway sigue sirviendo y descarta lotes; `/readyz` no lo refleja todavía (gap conocido). Si el ledger es obligatorio para tu compliance, alerta por `deadletter > 0` y ejecuta el replay en cuanto vuelva Postgres.
- Desde la migración `0003`, el ledger **no** deduplica por `(tenant, Idempotency-Key)`: dos peticiones que reutilizan la key son dos filas. La idempotencia de ingesta es solo por `event_id` (reintentos del writer). No interpretes dos filas con la misma key como un bug.

**Replay de eventos dead-letter:**

1. Localiza la línea del evento y anota `event_id`, `request_id`, `tenant`, `provider`, `model`, tokens, `cost_usd`, `status_code`, `stream`, `cache_hit`, `created_at` y `reason`. El campo `reason` (`queue_full`, `write_failed`, `shutdown`) explica por qué se perdió.
2. Comprueba si la fila ya existe: un lote puede haber commiteado parcialmente antes de devolver error, así que el dead-letter puede duplicar una fila ya escrita.
   ```bash
   psql "$LEDGER_POSTGRES_URL" -c \
     "select count(*) from usage_events where event_id = '<event_id>';"
   ```
3. Si no existe, reconstruye el `insert` con el `event_id` original. Es idempotente (`on conflict (event_id) do nothing`), así que reenviarlo es seguro aunque te equivoques o repitas:
   ```sql
   insert into usage_events (
       event_id, request_id, idempotency_key, tenant, api_key_id, provider, model,
       prompt_tokens, completion_tokens, total_tokens, cost_usd, status_code,
       latency_ms, stream, cache_hit, created_at
   ) values (
       '<event_id>'::uuid, '<request_id>', null, '<tenant>', '', '<provider>', '<model>',
       <prompt_tokens>, <completion_tokens>, <total_tokens>, <cost_usd>, <status_code>,
       null, <stream>, <cache_hit>, '<created_at>'::timestamptz
   )
   on conflict (event_id) do nothing;
   ```
   `idempotency_key`, `api_key_id` y `latency_ms` no forman parte del dead-letter: usa `null`/`''` (o recupéralos del log de la petición por `request_id` si te hacen falta para auditoría).
4. Verifica el recuento y la reconciliación (§4.15) tras el replay. Un reenvío con el mismo `event_id` no duplica ni vuelve a cobrar: la fila ya commiteada se ignora.

**No hagas:** `truncate usage_events` en producción (es el registro de facturación), ni reintentes inserts a mano sin `event_id`/`ON CONFLICT (event_id)`: el writer ya es idempotente y el replay solo lo es si conservas el `event_id` original.

### 4.14 Control plane Postgres: arranque, propagación de claves y tenants suspendidos

**Síntomas:** el proceso no arranca con `control plane setup failed`/`ping control plane postgres`; un key recién creado por el admin devuelve 401; una key revocada sigue funcionando; logs `control plane revision poll failed` o `control plane credentials reloaded`.

**Cómo funciona:** con `control_plane.enabled: true` el gateway carga al arrancar un snapshot de `api_keys` activas de tenants `active`. Cada mutación del admin (`tenant.create/update`, `api_key.create/revoke/rotate`) incrementa `control_plane_state.revision` en la misma transacción y refresca el snapshot local; las demás réplicas comparan la revisión cada `control_plane.reload_interval` (5s por defecto). El data plane **no** consulta Postgres por request.

**Comprobar:**

```bash
# revisión actual y claves activas (nunca se muestra el hash completo en soporte)
psql "$CONTROL_PLANE_POSTGRES_URL" -c "select revision, updated_at from control_plane_state;"
psql "$CONTROL_PLANE_POSTGRES_URL" -c "select t.slug, k.id, k.key_prefix, k.scopes, k.revoked_at
  from api_keys k join tenants t on t.id=k.tenant_id order by k.created_at desc limit 20;"
psql "$CONTROL_PLANE_POSTGRES_URL" -c "select actor, action, target_id, created_at from audit_log order by id desc limit 20;"

curl -s localhost:8080/metrics | grep gateway_control_plane_
```

**Interpretación y mitigación:**

- **No arranca** si Postgres no responde o las migraciones fallan (fail-closed). Es deliberado: sin snapshot no hay claves. Restaura Postgres o desactiva temporalmente `control_plane.enabled` (requiere reinicio) y usa `auth.keys` de YAML como break-glass.
- **Key nueva da 401 en otra réplica:** compara `gateway_control_plane_revision` de esa réplica con `control_plane_state.revision`. Si difieren, el poll está fallando (logs/red); revisa `control_plane.postgres_url` y el intervalo. La réplica que atendió el alta refresca de inmediato.
- **Key revocada sigue funcionando:** la revocación se propaga en ≤ `reload_interval` (5s). Si pasados 30s sigue, revisa que la réplica vea la misma base y que el poll no esté bloqueado. Como mitigación inmediata, suspende el tenant (`PATCH /admin/tenants/{slug}` con `status: suspended`), que también lo excluye del snapshot; o reinicia la réplica.
- **Tenant suspendido/closed:** sus claves salen del snapshot en el siguiente poll, pero las filas y la auditoría se conservan. Reactivar (`status: active`) las vuelve a habilitar.
- **Rotación:** es atómica (revoca la vieja y crea la nueva). Guarda la nueva key antes de cerrar la respuesta: el plaintext no se puede recuperar. La vieja deja de autenticar en ≤ `reload_interval`.
- **Postgres cae después del arranque:** el gateway sigue sirviendo con el último snapshot; las altas/revocaciones no se aplican hasta que vuelva y el poll converge. `/readyz` no refleja este estado todavía (gap conocido); alerta por `control plane revision poll failed` y por la diferencia de revisión.

**No hagas:** editar `api_keys.key_hash` a mano (usa la API), borrar `audit_log` (es append-only), ni reutilizar un `slug` para otro tenant.

### 4.15 Reconciliación ledger↔budget

**Síntomas:** `gateway_ledger_reconciliation_drift_ratio{tenant}` por encima de `ledger.reconcile_threshold` (0.005 por defecto) durante 2h; logs `usage ledger and budget drifted` con `drift_usd`, `ledger_usd` y `budget_usd`; alerta `LedgerBudgetDrift`.

**Qué compara:** cada `ledger.reconcile_interval` (1h por defecto) se suman los `usage_events` del mes UTC en curso y se comparan con el contador comprometido del budget (`UsageSnapshot`, sin reservas pendientes). No bloquea peticiones ni escribe nada: solo emite métricas y logs. Si el budget está deshabilitado, la reconciliación se omite con un warning al arrancar.

**Comprobar:**

```bash
curl -s localhost:8080/metrics | grep gateway_ledger_reconciliation
kubectl -n <ns> logs deploy/llm-api-gateway --since=2h | grep -Ei 'reconciliation|drifted'

psql "$LEDGER_POSTGRES_URL" -c "
  select tenant, sum(total_tokens), sum(cost_usd)::float8
  from usage_events
  where created_at >= date_trunc('month', now() at time zone 'utc')
  group by tenant order by 3 desc;"
```

**Causas habituales:**

- `dropped`/`failed`/`deadletter` en `gateway_ledger_events_total`: faltan eventos en el ledger. Revisa la cola y Postgres y recupera los dead-letter (§4.13).
- El ledger va por detrás por el `flush_interval` (1s por defecto): la alerta exige 2h, así que un pico puntual no debería dispararla.
- Diferencias de precio: el budget y el ledger usan el mismo `chatCostUSD` en la misma petición; si cambiaste el catálogo entre el commit y el evento, el drift es temporal.
- Streams sin bloque de usage: el budget commitea la estimación y el ledger registra el mismo importe; no debería divergir.
- Cache hits: el ledger los registra con coste 0 y el budget no los cobra; coherente.

**Mitigación:** no borres ni edites `usage_events` para “cuadrar” la métrica. Corrige la causa (cola, Postgres, precios), y si el umbral es demasiado estricto súbelo en config con reinicio. La reconciliación no repara contadores automáticamente; es una señal de auditoría.

## 5. Diagnóstico rápido con métricas

Métricas reales (**23 familias** en `internal/metrics/metrics.go`):

| Métrica | Tipo | Labels | Uso |
|---|---|---|---|
| `gateway_requests_total` | counter | `method,path,status,provider` | tráfico, errores, rutas |
| `gateway_request_duration_seconds` | histogram | `method,path,provider` | latencia total (incluye upstream) |
| `gateway_tokens_total` | counter | `provider,type` (`prompt\|completion\|total`) | consumo |
| `gateway_cost_usd_total` | counter | `provider,model,pricing` (`known\|fallback`) | coste estimado |
| `gateway_provider_errors_total` | counter | `provider,code` | errores 5xx por proveedor |
| `gateway_circuit_state` | gauge | `provider` (0/1/2) | breaker |
| `gateway_cache_hits_total` | counter | `result` (`hit\|miss`) | efectividad |
| `gateway_cache_size` | gauge | — | entradas (memoria; Redis cuenta claves con SCAN cacheado 30 s) |
| `gateway_capability_mismatches_total` | counter | `provider,capability,action` (`request_rejected\|fallback_skipped`) | 400 por capacidad o fallback descartado |
| `gateway_idempotency_requests_total` | counter | `result` (`miss\|replay\|conflict\|in_progress\|invalid\|bypass`) | efectividad de `Idempotency-Key` |
| `gateway_stream_ttft_seconds` | histogram | `provider` | time to first token SSE |
| `gateway_stream_duration_seconds` | histogram | `provider` | duración del stream, incluidos los cortados |
| `gateway_ledger_events_total` | counter | `result` (`queued\|written\|dropped\|rejected\|failed\|deadletter`) | salud del ledger |
| `gateway_ledger_queue_depth` | gauge | — | eventos esperando en la cola |
| `gateway_ledger_write_errors_total` | counter | — | fallos de escritura (incluye reintentos) |
| `gateway_ledger_write_seconds` | histogram | — | latencia de un intento de lote |
| `gateway_ledger_batch_size` | histogram | — | eventos por lote escrito |
| `gateway_control_plane_credentials` | gauge | — | claves activas cargadas del control plane |
| `gateway_control_plane_revision` | gauge | — | última revisión observada por la réplica |
| `gateway_ledger_reconciliation_runs_total` | counter | `result` (`ok\|drift\|error`) | ejecuciones de reconciliación |
| `gateway_ledger_reconciliation_drift_ratio` | gauge | `tenant` | desvío relativo USD ledger↔budget |
| `gateway_ledger_reconciliation_drift_usd` | gauge | `tenant` | desvío absoluto USD |
| `gateway_ledger_reconciliation_drift_tokens` | gauge | `tenant` | desvío absoluto de tokens |

Consultas útiles:

```promql
# error rate global 5xx
sum(rate(gateway_requests_total{status=~"5.."}[5m]))
  / sum(rate(gateway_requests_total[5m]))

# 429 por rate limit vs quota
sum by (status) (rate(gateway_requests_total{status="429"}[5m]))

# p95 total (incluye el proveedor)
histogram_quantile(0.95,
  sum by (le) (rate(gateway_request_duration_seconds_bucket[5m])))

# control plane: réplicas atrasadas respecto a la revisión actual
max(gateway_control_plane_revision) - min(gateway_control_plane_revision)

# ledger: eventos descartados por minuto
sum(rate(gateway_ledger_events_total{result="dropped"}[5m]))

# ledger: eventos con copia de recuperación en el log (replay §4.13)
sum(increase(gateway_ledger_events_total{result="deadletter"}[5m]))

# coste por hora y por modelo
sum by (model) (increase(gateway_cost_usd_total[1h]))

# circuit abierto
max by (provider) (gateway_circuit_state) == 1

# cache hit ratio
sum(rate(gateway_cache_hits_total{result="hit"}[15m]))
  / sum(rate(gateway_cache_hits_total[15m]))

# streams truncados por proveedor
sum by (provider) (rate(gateway_provider_errors_total{code="stream_truncated"}[10m]))

# fallbacks descartados por capacidad (chain sin modelo compatible)
sum by (provider, capability) (
  increase(gateway_capability_mismatches_total{action="fallback_skipped"}[15m])
)
```

Un valor distinto de cero en `fallback_skipped` significa que el `fallback_chain` no tiene
ningún modelo con la capacidad requerida (tools, visión, audio, `json_schema` o
`json_object`): revisa `providers.<name>.capabilities` y `model_aliases`.
`action="request_rejected"` es un 400 `model_capability_mismatch`; si el modelo sí soporta
la capacidad, corrige el override.

`gateway_idempotency_requests_total{result="conflict"}` o `in_progress` indica clientes que
reutilizan la misma `Idempotency-Key` con cuerpos distintos o que reintentan demasiado rápido;
`result="miss"` con `replay` bajo significa que la ventana `idempotency.ttl` es corta para su
patrón de reintentos.

**No existe** hoy una métrica de budget restante, de Redis up/down ni de latencia separada del upstream (sí existe `gateway_ledger_queue_depth`). No inventes paneles con esos nombres; están en el backlog (R-14, R-27, R-28).

### 5.1 Scrape autenticado de `/metrics`

`/metrics` es público por defecto, igual que en versiones anteriores. Para exigir credencial, define `server.metrics_token` (16–512 caracteres, sin espacios; mejor desde el entorno: `metrics_token: ${METRICS_TOKEN}`) y **reinicia** el gateway: el wrapper se construye al arrancar y un cambio por reload se reporta como restart-only. El token se compara por SHA-256 en tiempo constante, no se registra y `GET /admin/config` lo devuelve redactado (`***`).

Prometheus con `bearer_token_file` (el token en un fichero 0600, no en la config):

```yaml
scrape_configs:
  - job_name: gateway
    metrics_path: /metrics
    bearer_token_file: /etc/prometheus/secrets/metrics-token
    static_configs:
      - targets: ["llm-gateway.monitoring.svc:8080"]
```

Con el chart de Helm basta `serviceMonitor.bearerTokenSecret: {name: <secret>, key: metrics-token}`: el template renderiza el bloque `authorization` del `ServiceMonitor`. El Secret debe contener el mismo valor que `server.metrics_token`; el chart ya mapea `METRICS_TOKEN` desde `secretEnv` (referencia opcional).

Sin `Authorization: Bearer <token>` el endpoint responde `401 {"error":"metrics authentication required"}`. `/livez` y `/readyz` siguen siendo públicos para las probes del orquestador. No expongas `/metrics` por el Ingress: aunque actives el token, limita el scrape a la red de monitorización con una NetworkPolicy.

---

## 6. SLOs propuestos

No medidos todavía; se publican para orientar la instrumentación y las alertas. Ajustar tras 30 días de datos.

| SLI | Definición | Objetivo | Ventana | Nota |
|---|---|---|---|---|
| Disponibilidad de API | `1 - (5xx / total)` en `/v1/*`, excluyendo 429 y errores 4xx del cliente | 99,9 % | 30 días | Un 502 por agotar fallbacks cuenta como no disponible |
| Readiness | `/readyz` responde 200 | 99,95 % | 30 días | Requiere blackbox exporter |
| Latencia de overhead | p95 de `gateway_request_duration_seconds` menos latencia del upstream | < 50 ms | 7 días | **No medible hoy**: el histograma incluye upstream; hace falta un timer interno |
| Corrección de cuota | desvío ledger vs budget | < 0,5 % | diario | La reconciliación y la métrica ya existen; falta SLO medido y cuotas contra ledger |
| Propagación de config | tiempo hasta que todas las réplicas ven una versión | < 5 s p95 | 30 días | Las claves se propagan por revisión; la configuración de proveedores/rutas sigue en YAML |
| Frescura del ledger | eventos perdidos / aceptados | < 0,1 % | 7 días | Hay cola acotada, métricas y dead-letter; falta SLO medido en producción |

Política de error budget: si se consume > 50 % del budget mensual en 7 días, se congelan cambios no urgentes y se prioriza estabilidad; si se consume el 100 %, solo se despliegan fixes.

---

## 7. Alertas desplegadas (Prometheus)

Las reglas canónicas viven en [`deploy/prometheus/rules/gateway.yaml`](../deploy/prometheus/rules/gateway.yaml): **10 recording rules + 13 alertas**. El chart las copia a `deploy/helm/llm-api-gateway/files/rules/gateway.yaml`, CI compara ambas copias con `cmp`, y `make deploy-validate` las valida con `promtool check rules`. Se renderizan con `prometheusRule.enabled=true`; el `ServiceMonitor` fija `job="gateway"` por relabel, y por eso las expresiones filtran `job=~"gateway(-prod)?\|.*llm-api-gateway.*"` o usan una recording rule que ya lo hace.

Alertmanager no se despliega: sin `alerting` en `deploy/prometheus.yml`, estas alertas se ven en Prometheus pero no notifican.

| Alerta | Expresión real | `for` | Sev | Acción |
|---|---|---|---|---|
| `GatewayDown` | `up{job=~"gateway(-prod)?\|.*llm-api-gateway.*"} == 0` | 2 m | critical | §2; pod, logs, `/livez` |
| `High5xxRate` | `gateway:error_ratio5m > 0.02` | 10 m | critical | §4.2; distinguir 502 de proveedor vs bug |
| `ProviderErrorSpike` | `gateway:provider_error_rate5m > 0.1` | 10 m | warning | §4.2; proveedor, fallback, status upstream |
| `CircuitOpen` | `max by (provider) (gateway_circuit_state{job=~"gateway(-prod)?\|.*llm-api-gateway.*"}) == 1` | 5 m | warning | §4.3; no reiniciar en bucle |
| `RateLimitSpike` | `gateway:rate_limited_ratio5m > 0.2` | 10 m | warning | §4.4/§4.11; abuso o límite mal dimensionado |
| `LatencyHigh` | `gateway:latency_p95_5m > 5` | 10 m | warning | §4.2; el histograma incluye upstream |
| `CostBurnHigh` | `gateway:monthly_cost_run_rate_usd > 30` | 15 m | warning | §4.4; 30 % del `monthly_usd` por defecto (100 USD); ajusta el umbral |
| `StreamTruncated` | `sum by (provider) (rate(gateway_provider_errors_total{job=~"gateway(-prod)?\|.*llm-api-gateway.*",code="stream_truncated"}[10m])) > 0` | 10 m | warning | §4.5; timeouts/idle del upstream |
| `FallbackSkipped` | `gateway:fallback_skipped_rate5m > 0` | 15 m | info | §5; `capabilities`, aliases o `fallback_chain` |
| `CacheHitRatioLow` | `gateway:cache_hit_ratio5m < 0.1 and gateway:request_rate5m > 1` | 1 h | info | §5; solo si `cache.enabled` |
| `LedgerBudgetDrift` | `max by (tenant) (gateway_ledger_reconciliation_drift_ratio) > 0.005` | 2 h | warning | §4.15; eventos perdidos, precios o mes |
| `LedgerDeadLetters` | `increase(gateway_ledger_events_total{job=~"gateway(-prod)?\|.*llm-api-gateway.*",result="deadletter"}[5m]) > 0` | 5 m | warning | §4.13; replay del dead-letter |
| `IdempotencyConflictSpike` | `gateway:idempotency_anomaly_rate5m > 0.05` | 15 m | warning | §5; reuso de `Idempotency-Key` o reintentos |

`ReadinessFailing` y `RedisDown` siguen **comentadas** en el fichero porque requieren blackbox/redis_exporter que el repositorio no despliega; no las presentes como activas.

Comandos de verificación por alerta:

```bash
kubectl -n <ns> get pods -l app=llm-api-gateway
kubectl -n <ns> describe pod <pod>
kubectl -n <ns> logs <pod> --since=15m
curl -sS http://<pod>:8080/health | jq
curl -sS http://<pod>:8080/readyz | jq
curl -sS http://<pod>:8080/metrics | grep -E 'gateway_(requests_total|provider_errors_total|circuit_state)'
```

---

## 8. Checklist de guardia

- [ ] ¿El fallo es de gateway, de proveedor o de Redis? (`/readyz`, `/health/providers`, `X-Gateway-Provider`, logs)
- [ ] ¿Afecta a todos los tenants o a uno? (429 `insufficient_quota`, 403 `insufficient_scope`, key concreta)
- [ ] Si es un 403, ¿es scope o allowlist de ruta? No rotes la key; corrige `auth.keys[].scopes`.
- [ ] ¿Hay un cambio reciente de config? (`git log`, `admin reload` en logs, hora del incidente)
- [ ] ¿Se puede mitigar sin reiniciar? (fallback, subir límite, recargar, rotar admin key en caliente)
- [ ] Si se reinicia: ¿se pierde el budget local? (sí, si no hay Redis; anótalo)
- [ ] ¿Se ha documentado el incidente y la mitigación? ¿Hace falta una alerta nueva?
