-- Phase 18 policies at runtime (DESIGN §13, §17.2).
--
-- cp_policies holds the policies stored in the database: operator
-- policies (tenant_id NULL), whose ids follow the config policy id rules,
-- and tenant policies, "~<tenant>.<name>", which belong to one tenant and
-- only tighten the policy the operator assigned to it. body is the
-- policy's own fields as JSON, with the YAML field names (only the fields
-- it sets, so that a policy that extends another inherits the rest);
-- extends repeats the body's extends so that writes can check chains and
-- references. Deleting a policy is soft, like everything in the control
-- plane, refused while a tenant, key or policy names it, and a deleted id
-- may be created again. Policies take versions from cp_version and are
-- synced like endpoints; a tenant's are deleted with it.
CREATE TABLE IF NOT EXISTS cp_policies (
    id         text        COLLATE "C" NOT NULL,
    tenant_id  text        COLLATE "C" REFERENCES cp_tenants (id),
    extends    text        COLLATE "C" NOT NULL DEFAULT '',
    body       jsonb       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz,
    version    bigint      NOT NULL,
    CONSTRAINT cp_policies_pkey PRIMARY KEY (id)
);

CREATE INDEX IF NOT EXISTS cp_policies_version ON cp_policies (version);
CREATE INDEX IF NOT EXISTS cp_policies_tenant ON cp_policies (tenant_id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS cp_policies_extends ON cp_policies (extends) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS cp_tenants_policy ON cp_tenants (policy) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS cp_keys_policy ON cp_keys (policy) WHERE revoked_at IS NULL;
