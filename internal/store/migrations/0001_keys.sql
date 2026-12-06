-- Tenants and their API keys (DESIGN.md §7). Tenant policy lives in YAML;
-- only keys, which are secrets, live here. The key itself is never stored:
-- only its SHA-256 (decision 19, ADR-0013).
CREATE TABLE tenants (
    id         text PRIMARY KEY,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE api_keys (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  text NOT NULL REFERENCES tenants (id),
    prefix     text NOT NULL UNIQUE,                                   -- shown to people, used to revoke
    key_hash   bytea NOT NULL UNIQUE CHECK (length(key_hash) = 32),    -- looked up on every uncached request
    name       text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz
);

CREATE INDEX api_keys_tenant ON api_keys (tenant_id);
