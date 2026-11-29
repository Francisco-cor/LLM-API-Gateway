-- Append-only usage ledger. The data plane never reads these rows in the
-- request path; the writer batches provider-billed events asynchronously.
--
-- tenant is the authenticated tenant identity from the data plane (for now a
-- text ID from auth.keys). The control plane's UUID tenants table will add a
-- nullable tenant_id later without rewriting these rows.

create table if not exists usage_events (
    id                bigserial primary key,
    event_id          uuid not null,
    request_id        text not null,
    idempotency_key   text,
    tenant            text not null,
    api_key_id        text not null default '',
    provider          text not null,
    model             text not null,
    prompt_tokens     integer not null default 0 check (prompt_tokens >= 0),
    completion_tokens integer not null default 0 check (completion_tokens >= 0),
    total_tokens      integer not null default 0 check (total_tokens >= 0),
    cost_usd          numeric(14, 8) not null default 0 check (cost_usd >= 0),
    status_code       integer not null,
    latency_ms        integer check (latency_ms is null or latency_ms >= 0),
    stream            boolean not null default false,
    cache_hit         boolean not null default false,
    created_at        timestamptz not null default now()
);

-- Ingest is idempotent: a retry after a network error, or a request replayed
-- with the same Idempotency-Key, cannot double-bill.
create unique index if not exists usage_events_event_id_idx on usage_events (event_id);
create unique index if not exists usage_events_idempotency_idx
    on usage_events (tenant, idempotency_key)
    where idempotency_key is not null;
create index if not exists usage_events_tenant_time_idx on usage_events (tenant, created_at desc);
create index if not exists usage_events_request_idx on usage_events (request_id);
