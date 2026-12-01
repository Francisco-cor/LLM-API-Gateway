# Política de seguridad

## Versiones soportadas

| Versión | Soportada | Notas |
|---|---|---|
| `1.4.x` | Sí | Línea actual (`v1.4.0`, Portico). |
| `1.3.x` | Best effort | Se pueden backportear fixes pequeños y de bajo riesgo. |
| `1.2.x` | Best effort | Se pueden backportear fixes pequeños y de bajo riesgo. |
| `1.1.x` | No | Actualiza a 1.3.x. |
| `< 1.1` | No | Historial pre-release; actualiza. |

Solo el último parche de una minor soportada recibe fixes de seguridad. `main` es desarrollo; un fix en `main` no está publicado hasta que existe una etiqueta.

## Cómo reportar una vulnerabilidad

**No abras un issue público para un problema de seguridad.**

Usa el reporte privado de GitHub:

1. Pestaña **Security** del repositorio → **Advisories** → **Report a vulnerability**.
2. O abre directamente un **private security advisory** desde la página del repositorio. GitHub mantiene la conversación privada hasta que se publica.

Incluye, si puedes:

- versión o commit afectado (`cat VERSION`, `git rev-parse HEAD`);
- una reproducción mínima (config sin secretos, petición, observado vs esperado);
- impacto (confidencialidad, integridad, disponibilidad, coste);
- si el problema es alcanzable con una API key de tenant, con acceso admin o solo con acceso local.

No hay dirección de email de seguridad ni bug bounty. No envíes reportes a direcciones personales. Si el reporte privado de GitHub no está disponible, abre un issue público mínimo pidiendo al maintainer habilitar un canal privado, sin revelar detalles.

**Qué esperar:** acuse de recibo en el advisory, decisión de triage y coordinación de la divulgación. No se promete un SLA fijo; es un proyecto de un solo maintainer. Da tiempo a un fix antes de publicar. Se dará crédito en el advisory salvo que pidas lo contrario.

## Alcance

Dentro del alcance:

- la superficie HTTP del gateway (`/v1/*`, `/health*`, `/metrics`);
- la API de admin y las rutas de pprof (`/admin/*`, `/debug/pprof/*`);
- autenticación, autorización, aislamiento de tenants, rate limit, budget y caché;
- adaptadores de proveedor y capa de traducción, incluido el manejo de secretos y las URLs relevantes para SSRF;
- la imagen de contenedor, los manifiestos de Kubernetes y la configuración por defecto del repositorio;
- dependencias, cuando la vulnerabilidad sea explotable a través de este proyecto.

Fuera del alcance:

- vulnerabilidades de OpenAI, Anthropic, Gemini o cualquier proveedor upstream;
- DoS volumétrico, salvo que explote un recurso no acotado específico de este código;
- calidad de las respuestas del modelo, alucinaciones o prompt injection que solo afecte a la respuesta (repórtalo si cruza una frontera de confianza del gateway);
- mala configuración documentada explícitamente como insegura (por ejemplo `admin.allow_insecure: true` en una interfaz pública);
- hallazgos que requieran un host comprometido o acceso de cluster-admin.

## Modelo de amenazas (resumen)

### Activos

- Claves de API de proveedores (dinero y acceso a la cuenta).
- Claves de tenant y sus scopes.
- Prompts y respuestas (posiblemente personales o confidenciales).
- Estado de uso/budget (integridad financiera).
- Control plane de admin (puede reescribir configuración y exponer pprof).

### Fronteras de confianza

```text
cliente tenant ──Bearer key──> gateway :8080 ──provider key──> upstream
                                      │
operador ──admin key──> admin :8081 ──┘ (mismo proceso)
                                      │
                                      └──poll revisión / ledger async──> Postgres (opt-in)
```

### Amenazas y postura actual

| Amenaza | Control actual | Brecha / pendiente |
|---|---|---|
| **Admin API expuesta** | El arranque es fail-closed: con `admin.allow_insecure=false` y sin key, el proceso no arranca. Comparación de key en tiempo constante, bind por defecto a `127.0.0.1` (también en K8s/Helm), rotación de la key en caliente, `ETag`/`If-Match` (409), `admin_audit` por operación y `audit_log` persistente para las mutaciones de tenants/keys. K8s/Helm mantienen el loopback y se opera con `kubectl port-forward`; no se despliega Service admin. | La identidad sigue siendo una admin key compartida: no hay SSO ni identidad por operador, y `PATCH /admin/config` solo deja `admin_audit` en logs (no escribe en `audit_log`). No hay mTLS. El throttle es local al proceso. Si eliges `admin.enabled=true` en Helm o `admin.bind_address: 0.0.0.0`, debes restringir el puerto 8081 con NetworkPolicy/mTLS. Roadmap R-09. |
| **pprof filtra secretos/prompts** | pprof es **opt-in** (`admin.pprof_enabled`, false por defecto) y vive solo en el mux del admin; no hay listener `:6060`. | Un heap dump contiene claves y prompts. Trátalo como secreto, restringe la red del admin y deshabilita pprof después. |
| **Control plane Postgres comprometido o caído** | Con `control_plane.enabled`, los tenants/API keys viven en Postgres: `api_keys` guarda SHA-256 + prefijo (nunca plaintext), el plaintext solo se devuelve al crear/rotar, `audit_log` es append-only y cada mutación incrementa `control_plane_state.revision`; las réplicas refrescan en ≤ `control_plane.reload_interval` (5 s) y la rotación conserva la key vieja hasta 24 h con `overlap`. El arranque falla cerrado si Postgres no responde; el data plane nunca consulta la base por request. | Postgres es una frontera de confianza más: su acceso, backups y roles no los gestiona el gateway. No hay secret manager ni cifrado de la base por el gateway. Si cae después del arranque, las altas/revocaciones esperan al poll. |
| **Pérdida o duplicación de eventos de facturación** | La migración 0003 elimina el unique global `(tenant, Idempotency-Key)`; la idempotencia de ingesta es `event_id`. Si la cola está llena, el lote agota reintentos o el shutdown no puede escribir, el evento se escribe como dead-letter acotado (`event_id`, `request_id`, tenant, provider, model, tokens, coste, estado, `stream`, `cache_hit`; **nunca prompts**), se incrementa `gateway_ledger_events_total{result="deadletter"}` y salta `LedgerDeadLetters`; el replay está en RUNBOOK §4.13. La cola nunca bloquea una completion. | No hay spool durable: si Postgres cae tras el arranque, los eventos se pierden de la tabla y solo quedan en el log hasta que se replican manualmente. La retención y el acceso a esos logs son responsabilidad del operador. |
| **SSRF vía `base_url`** | `base_url` lo controla el operador, no el tenant. En strict se exige https y se bloquean localhost, IPs privadas/loopback/link-local y metadata; en dial se resuelven y validan **todas** las IPs, se dialea la IP pinneada, los metadata addresses se bloquean siempre y `CheckRedirect` rechaza cualquier redirección. `allow_private: true` es el opt-in explícito. | No hay allowlist de hosts por nombre: un host público permitido sigue siendo de confianza. El operador no debe exponer la configuración de proveedores a usuarios no confiables. |
| **Aislamiento de tenants** | `internal/tenant` deriva la identidad del contexto autenticado y el middleware **sobrescribe** `X-Tenant-ID`; con `auth.enabled=false` no hay tenant y budget/ledger/idempotencia usan `anonymous`, mientras el rate limit se ancla al peer (`RemoteAddr`) y nunca a `Authorization`/`X-Tenant-ID` del cliente. Las claves de caché se salan con SHA-256; scopes obligatorios con allowlist y mapa ruta→scope fail-closed. Tenants/keys en Postgres con revocación ≤ `reload_interval` y rotación con solape. `X-Request-ID` se valida contra `^[A-Za-z0-9._:-]{8,128}$`. | No hay suite e2e de aislamiento por HTTP ni cuotas por tenant/modelo (R-11). La caché semántica es local al proceso. |
| **Exposición de secretos en logs** | `slog` redacta atributos llamados `authorization`, `x-api-key`, `api_key`, `api-key`, `key` y valores que parecen `Bearer ...` o `sk-...`; el admin redacta claves de proveedor/admin/Redis/auth como `***`. Gemini usa `x-goog-api-key`, no query string. | La redacción es por nombre/heurística; los prompts no se registran por defecto, pero pueden aparecer en errores. Los mensajes de error del proveedor (acotados a 4 KiB) se devuelven al cliente. No hay secret manager. Roadmap R-24/R-25. |
| **Fuga de prompts/contenido vía caché** | Las entradas están aisladas por identidad y campos que moldean la respuesta; TTL acotado; solo 200 no-stream; los streams no se cachean. | El contenido se guarda sin cifrar en memoria/Redis; Redis es otra frontera de confianza; la caché semántica es local al proceso. No hay clasificación de PII. |
| **Fuerza bruta de credenciales** | Las API keys son de alta entropía (≥ 32 caracteres en producción) y se comparan por hash SHA-256 o HMAC-SHA256 con pepper; una key inexistente usa una comparación dummy en tiempo constante. La credencial se valida **antes** del throttle: una key válida nunca se bloquea por los fallos de otro cliente y resetea su contador; solo los intentos inválidos reciben 401 y, tras 20 fallos por IP y minuto, 429 con `Retry-After`. `server.trusted_proxies` (CIDR de ingress-nginx o del proxy) resuelve la IP del cliente desde `X-Forwarded-For`; sin él todos los clientes detrás del ingress comparten el bucket. El admin usa la misma semántica y su propio limiter. | El throttle es por proceso, no compartido. Sin `trusted_proxies` configurado se sigue agrupando por la IP del ingress (y un cliente sin credencial puede llenar el bucket de los demás, aunque una key válida ya no se rechaza). No hay alerta de fallos por IP más allá del log de auditoría. |
| **Bypass de rate limit con Redis caído** | El bucket local mantiene protección por proceso. | El límite global se multiplica por el número de réplicas; el flag `degraded` no tiene métrica. Strict exige Redis. Roadmap R-27. |
| **Bypass/overspend de budget** | Las reservas son leases atómicas (Redis Lua o mutex local) con TTL y reconciliación; el budget falla cerrado (`503`) cuando Redis está configurado, `require_shared_store: true` y no está disponible; los precios desconocidos se pueden rechazar; los meses son UTC. El ledger append-only registra el uso facturable de forma asíncrona, una reconciliación periódica lo compara con los contadores del budget y `LedgerBudgetDrift` alerta del desvío. | No hay cuotas por tenant/modelo en la API ni reparación automática de contadores; sin `require_shared_store` el modo local es por réplica. Roadmap R-11. |
| **Smuggling / cuerpos gigantes** | `MaxBytesReader` de 8 MiB en chat/embeddings (visión/audio) y 1 MiB en PATCH admin; un solo valor JSON por cuerpo; JSON trailing rechazado; respuestas upstream acotadas. El data plane tolera campos desconocidos a propósito, así que un campo nuevo no es un error. | El contrato tolerante no valida tipos/rangos de campos desconocidos; no hay fuzzing dedicado de la capa de traducción en CI. |
| **Métricas expuestas** | `/metrics` se excluye de la auth de tenant. Con `server.metrics_token` (16–512 caracteres, inyectado como `${METRICS_TOKEN}`) exige `Authorization: Bearer` y compara el SHA-256 en tiempo constante; sin token sigue público por compatibilidad. | Expone tráfico, coste, proveedor y etiquetas adyacentes al tenant. Sin token, cualquiera que alcance el Service o un Ingress con `path: /` lo lee. Restringe por red y activa el token. |
| **Supply chain** | `govulncheck`, golangci-lint (incluye `gosec`) y Trivy corren en CI; el release publica SBOM SPDX y firma la imagen con cosign keyless; las imágenes base de Docker están pinneadas por digest y Dependabot vigila el ecosistema `docker`; la integración usa Postgres real (`REQUIRE_POSTGRES=1`). | Los hallazgos de módulos Go son advisory mientras se actualiza `go.mod`; las acciones de GitHub siguen por tag, no por SHA. |
| **Transporte** | Gateway↔proveedor usa HTTPS por defecto y strict exige https; la verificación TLS es la de Go. | No hay mTLS con proveedores; Redis puede ir en claro en el perfil compose; no hay terminación TLS en el repositorio. |

### No objetivos explícitos hoy

- El gateway **no** es una frontera de cumplimiento (HIPAA, PCI, SOC 2). No clasifica ni redacta PII.
- No defiende contra un operador malicioso con acceso admin: la API de admin puede cambiar rutas y URLs de proveedor por diseño.
- No sandboxea la salida del modelo ni la ejecución de tools; el cliente ejecuta las tools.

## Checklist de hardening para operadores

- [ ] Define `ADMIN_API_KEY` con un valor aleatorio de ≥ 32 bytes; nunca uses `admin.allow_insecure: true` fuera de localhost.
- [ ] Define `AUTH_KEY_PEPPER` (o `auth.key_pepper`) y trátalo como secreto versionado; cambiarlo invalida los hashes anteriores.
- [ ] Arranca con `--strict` o `GATEWAY_ENV=prod`; el proceso falla si auth, admin key, CORS, Redis o `base_url` no cumplen el perfil.
- [ ] Mantén `admin.bind_address: 127.0.0.1` salvo que tengas NetworkPolicy/ACL; en K8s/Helm opera con `kubectl port-forward` (funciona con loopback) y no expongas `:8081` por un Ingress público.
- [ ] Deja `admin.pprof_enabled: false`; actívalo solo durante un incidente, descarga los dumps de forma segura, bórralos y desactívalo.
- [ ] Exige auth (`auth.enabled: true`) en todo despliegue no local; limita los scopes a `chat:write`, `embeddings:write`, `models:read` y no dejes keys sin scopes.
- [ ] Configura `server.trusted_proxies` con los CIDR de tu ingress/balanceador; sin él, los clientes detrás del proxy comparten IP y bucket de fallos. Una key válida nunca se bloquea, pero los intentos inválidos de todos comparten ventana.
- [ ] Pon Redis en una red privada con auth/TLS; no lo reutilices para datos no relacionados.
- [ ] Restringe `/metrics` a la red de monitorización y activa `server.metrics_token` (o un proxy autenticado); no lo expongas por el Ingress.
- [ ] Activa `rate_limit.budget.enabled: true` con `require_shared_store: true` y un límite mensual real; monitoriza `gateway_cost_usd_total`.
- [ ] Usa `readOnlyRootFilesystem`, `runAsNonRoot` y capabilities eliminadas (los manifiestos K8s ya lo hacen, con NetworkPolicy y SA sin token).
- [ ] Fija digests de imagen y escanéalos (`docker scout`, `trivy`) en tu propio pipeline; verifica la firma cosign si consumes la imagen publicada. Las bases del repositorio ya van pinneadas por digest.
- [ ] Rota las keys de tenant con solape (`?overlap=`), verifica que una key caducada no se puede rotar y rota la admin key en caliente con reload (no requiere reinicio).
- [ ] Haz backup de `config.yaml`/secretos y, si usas el control plane o el ledger, de Postgres (`pg_dump` de `tenants`, `api_keys`, `audit_log`, `control_plane_state` y `usage_events`, más `schema_migrations` con las migraciones 0001–0003); prueba la restauración. El YAML sigue siendo la fuente de proveedores/routing; Postgres es la fuente de tenants/keys.

## Controles actuales vs pendientes (vista rápida)

| Control | Estado |
|---|---|
| Auth Bearer de tenant, scopes obligatorios, expiración | Implementado |
| Allowlist de scopes y mapa ruta→scope fail-closed | Implementado |
| Pepper HMAC-SHA256 y mínimo de 32 caracteres en producción | Implementado |
| Throttle de 401/fallos de admin (valida la credencial primero) | Implementado (por proceso) |
| Admin fail-closed + comparación en tiempo constante | Implementado |
| Rotación de admin key en caliente + ETag/If-Match + audit | Implementado |
| Bind del admin a loopback por defecto (K8s/Helm incluidos) | Implementado |
| pprof opt-in solo dentro del admin | Implementado |
| Redacción de secretos/userinfo en logs/salida admin | Implementado (heurístico) |
| Límites de tamaño de petición/respuesta | Implementado (8 MiB) |
| CORS allowlist, cabeceras de seguridad | Implementado |
| Budget fail-closed con Redis y `require_shared_store` | Implementado |
| Strict mode y validación de `base_url` (https, privadas, metadata) | Implementado |
| SSRF con DNS pinning y redirects denegados | Implementado |
| Control plane Postgres: CRUD tenants/keys, audit, revocación ≤ reload_interval, rotación con solape | Implementado (opt-in) |
| Audit persistente de mutaciones de tenants/keys | Implementado |
| Identidad de operador / SSO | **Pendiente** (R-09) |
| `/metrics` autenticable con bearer token | Implementado (opcional) |
| `trusted_proxies` y throttle que no bloquea credenciales válidas | Implementado |
| Ledger append-only, dead-letter, replay y reconciliación | Implementado (opt-in) |
| Cuotas por tenant/modelo y config CRUD/versionado | **Pendiente** (R-11/R-08) |
| Secret manager + rotación | **Pendiente** (R-24) |
| Redacción de PII / política de logs de prompts | **Pendiente** (R-25) |
| mTLS (admin y proveedores) | **Pendiente** |
| SBOM + firma de imagen | Implementado (release por tag) |
| Bases Docker pinneadas por digest + CI con Postgres real | Implementado |

Si estás evaluando este proyecto para producción, trata los pendientes como bloqueantes, no como mejoras opcionales.
