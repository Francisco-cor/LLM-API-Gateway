-- Persistent control plane: tenants, API keys, audit trail and the revision
-- counter replicas poll to propagate key changes without a restart.
--
-- The data plane never queries these tables in the request path. Replicas load
-- a credential snapshot into memory and poll control_plane_state.revision;
-- every mutation bumps the revision in the same transaction.

create table if not exists tenants (
    id         uuid primary key default gen_random_uuid(),
    slug       text not null unique check (slug ~ '^[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$'),
    name       text not null check (length(name) between 1 and 128),
    status     text not null default 'active'
               check (status in ('active', 'suspended', 'closed')),
    created_at timestamptz not null default now(),
    updated_at timestamptz not null default now()
);

create table if not exists api_keys (
    id           uuid primary key default gen_random_uuid(),
    tenant_id    uuid not null references tenants(id) on delete restrict,
    name         text not null check (length(name) between 1 and 128),
    key_hash     bytea not null unique,
    key_prefix   text not null,
    scopes       text[] not null default '{}',
    expires_at   timestamptz,
    revoked_at   timestamptz,
    created_at   timestamptz not null default now()
);
create index if not exists api_keys_tenant_idx on api_keys (tenant_id) where revoked_at is null;

-- Single-row counter. Replicas compare their last seen value with this one and
-- reload credentials when it changes (revocation propagates in <= reload_interval).
create table if not exists control_plane_state (
    id         smallint primary key default 1 check (id = 1),
    revision   bigint not null default 0,
    updated_at timestamptz not null default now()
);
insert into control_plane_state (id) values (1) on conflict (id) do nothing;

-- Append-only audit trail for control-plane mutations. Key material is never
-- stored here: key creation records the prefix, not the plaintext or hash.
create table if not exists audit_log (
    id          bigserial primary key,
    actor       text not null,
    action      text not null,
    target_type text not null,
    target_id   text not null default '',
    before      jsonb,
    after       jsonb,
    created_at  timestamptz not null default now()
);
create index if not exists audit_log_created_idx on audit_log (created_at desc);
create index if not exists audit_log_target_idx on audit_log (target_type, target_id);
