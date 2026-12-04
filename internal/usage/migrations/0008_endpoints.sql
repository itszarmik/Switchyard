-- Phase 17 tenant endpoints (DESIGN §17.3, §17.2).
--
-- cp_endpoints holds the database tenants' own provider endpoints: the
-- wire (openai, anthropic or gemini), the base URL, how the key is sent
-- (auth: bearer, api-key, x-api-key, x-goog-api-key or none), the
-- endpoint's own timeouts (JSON: connect, first_token, idle and total as
-- Go duration strings, a missing one being the operator's default), its
-- max_concurrency (0 for none), the operator's tags and its models (JSON:
-- serves or name, upstream_model, pricing as decimal strings,
-- capabilities, context_window, max_output_tokens). Endpoint ids are
-- unique per tenant, deleted endpoints included. Deleting one is soft,
-- like everything in the control plane, and deletes (and shreds) the
-- endpoint's credential, the tenant's credential whose provider is
-- 'endpoint:<id>', in the same write. Endpoints take versions from
-- cp_version and are synced like credentials.
--
-- cp_credentials.max_concurrency is the most in-flight requests per
-- replica a tenant asked for with the credential, 0 for none (the
-- operator's default and cap apply).
CREATE TABLE IF NOT EXISTS cp_endpoints (
    tenant_id       text        COLLATE "C" NOT NULL REFERENCES cp_tenants (id),
    id              text        COLLATE "C" NOT NULL,
    wire            text        NOT NULL,
    base_url        text        NOT NULL,
    auth            text        NOT NULL,
    timeouts        jsonb       NOT NULL DEFAULT '{}',
    max_concurrency integer     NOT NULL DEFAULT 0,
    tags            text[]      NOT NULL DEFAULT '{}',
    models          jsonb       NOT NULL DEFAULT '[]',
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    deleted_at      timestamptz,
    version         bigint      NOT NULL,
    CONSTRAINT cp_endpoints_pkey PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS cp_endpoints_version ON cp_endpoints (version);

ALTER TABLE cp_credentials ADD COLUMN IF NOT EXISTS max_concurrency integer NOT NULL DEFAULT 0;
