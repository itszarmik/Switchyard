-- Phase 14 dynamic control plane (DESIGN §17.2).
--
-- Tenants and API keys managed at runtime through the admin API, beside
-- the configuration's own. Rows are never deleted: deleting a tenant sets
-- deleted_at (and revokes its keys), revoking a key sets revoked_at.
--
-- Every write takes one value of the cp_version sequence, under an
-- advisory lock so that versions are assigned in commit order, sets it as
-- the version of every row it changes, and sends it as a NOTIFY on
-- switchyard_control_plane in the same transaction. Replicas apply the
-- rows whose version is above the last one they saw (an incremental
-- sync), hence the version indexes.
--
-- Only a key's SHA-256 hash is stored ("sha256:" and 64 hex digits),
-- never the key; hint is the last four characters of a key the server
-- generated. rate_limit and budgets are JSON with the config's YAML field
-- names; limit_usd is a decimal string.
--
-- The ids are COLLATE "C", byte order, as Go compares strings: the admin
-- API pages with "id > $after ORDER BY id" and merges the configuration's
-- entries in Go, and under a linguistic collation (en_US.UTF-8, the usual
-- default) '_' and '-' are ignored at the first level, so the two orders
-- would differ and a page could skip an entry.
CREATE SEQUENCE IF NOT EXISTS cp_version AS bigint;

CREATE TABLE IF NOT EXISTS cp_tenants (
    id         text        COLLATE "C" PRIMARY KEY,
    policy     text        NOT NULL DEFAULT '',
    rate_limit jsonb       NOT NULL DEFAULT '{}',
    budgets    jsonb       NOT NULL DEFAULT '[]',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz,
    version    bigint      NOT NULL
);

CREATE INDEX IF NOT EXISTS cp_tenants_version ON cp_tenants (version);

CREATE TABLE IF NOT EXISTS cp_keys (
    id         text        COLLATE "C" PRIMARY KEY,
    tenant_id  text        COLLATE "C" NOT NULL REFERENCES cp_tenants (id),
    hash       text        NOT NULL,
    hint       text        NOT NULL DEFAULT '',
    tags       text[]      NOT NULL DEFAULT '{}',
    policy     text        NOT NULL DEFAULT '',
    rate_limit jsonb,
    -- expires_at is the key's own expiry, which a rotation copies to the
    -- new key; grace_until is the end of the grace period a rotation gave
    -- this key, which only ever moves earlier. The key stops at the
    -- earlier of the two that are set.
    expires_at  timestamptz,
    grace_until timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz,
    version    bigint      NOT NULL,
    CONSTRAINT cp_keys_hash_key UNIQUE (hash)
);

CREATE INDEX IF NOT EXISTS cp_keys_version ON cp_keys (version);

-- One row: the installation id, random, written once. It identifies this
-- control plane across restores and failovers (they copy it), so a replica
-- can refuse to replace what it holds with another database's tenants and
-- keys after a DSN or DNS mistake.
--
-- singleton makes it one row at most (a data-only restore into a freshly
-- migrated database cannot add a second). gen_random_uuid() is built in
-- from PostgreSQL 13, the minimum version.
CREATE TABLE IF NOT EXISTS cp_meta (
    singleton       boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    installation_id text    NOT NULL
);
INSERT INTO cp_meta (installation_id) VALUES (gen_random_uuid()::text)
ON CONFLICT (singleton) DO NOTHING;
CREATE INDEX IF NOT EXISTS cp_keys_tenant ON cp_keys (tenant_id, id);
