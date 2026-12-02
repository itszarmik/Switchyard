-- Phase 16 bring your own key (DESIGN §16.2, §17.2).
--
-- cp_tenants.byok is the tenant's mode: '' or 'off' (the operator's
-- provider keys only), 'preferred' or 'required'.
--
-- cp_credentials holds the tenants' own provider API keys, sealed: the
-- key is encrypted with AES-256-GCM under a data key of its own (nonce,
-- ciphertext), whose additional authenticated data binds it to the
-- tenant, the credential id and the provider; the data key is wrapped by
-- the KMS's key-encryption key (wrapped_dek, under kms_backend and
-- kms_key_id). Neither the key nor the data key is ever stored in the
-- clear; hint is the key's last four characters. Credential ids are
-- unique per tenant (so one tenant cannot learn or squat another's), and a
-- tenant has at most one active credential per provider. Deleting one is soft, like everything
-- in the control plane, but destroys its ciphertext and wrapped key.
--
-- cp_admin_tokens are tenant-scoped admin tokens (sya_…), stored as
-- their SHA-256 hash ("sha256:" and 64 hex digits) with a hint, an
-- optional expiry and a revocation time.
--
-- Both take versions from cp_version and are synced like keys.
--
-- usage_events.credential records who paid a request's provider:
-- 'operator', or the tenant credential, '<tenant>/<id>'
-- ('<tenant>/config:<provider>' for a credential of the configuration).
-- Rows written before this migration, and requests nothing was billed
-- for, have ''. A request whose spend fell on more than one payer (a
-- tenant's billed attempt, then the operator's key serving it; the
-- semantic cache's embedding, always the operator's) has one row per
-- other payer with overhead_only set: it carries that payer's overhead,
-- and reports count it in the costs but not in the requests.
ALTER TABLE cp_tenants ADD COLUMN IF NOT EXISTS byok text NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS cp_credentials (
    id          text        COLLATE "C" NOT NULL,
    tenant_id   text        COLLATE "C" NOT NULL REFERENCES cp_tenants (id),
    provider    text        NOT NULL,
    hint        text        NOT NULL DEFAULT '',
    format      smallint    NOT NULL,
    nonce       bytea       NOT NULL,
    ciphertext  bytea       NOT NULL,
    wrapped_dek bytea       NOT NULL,
    kms_backend text        NOT NULL,
    kms_key_id  text        NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    deleted_at  timestamptz,
    version     bigint      NOT NULL,
    CONSTRAINT cp_credentials_pkey PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS cp_credentials_version ON cp_credentials (version);
CREATE UNIQUE INDEX IF NOT EXISTS cp_credentials_active_provider ON cp_credentials (tenant_id, provider)
    WHERE deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS cp_admin_tokens (
    id         text        COLLATE "C" PRIMARY KEY,
    tenant_id  text        COLLATE "C" NOT NULL REFERENCES cp_tenants (id),
    hash       text        NOT NULL,
    hint       text        NOT NULL DEFAULT '',
    expires_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz,
    version    bigint      NOT NULL,
    CONSTRAINT cp_admin_tokens_hash_key UNIQUE (hash)
);

CREATE INDEX IF NOT EXISTS cp_admin_tokens_version ON cp_admin_tokens (version);
CREATE INDEX IF NOT EXISTS cp_admin_tokens_tenant ON cp_admin_tokens (tenant_id, id);

ALTER TABLE usage_events
    ADD COLUMN IF NOT EXISTS credential    text    NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS overhead_only boolean NOT NULL DEFAULT false;
