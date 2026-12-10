# Admin API

The admin API serves operators on the admin listener (`server.admin_listen`,
default `127.0.0.1:9090`). Every `/admin/v1/*` route requires the admin token
when `server.admin_token` is set (`Authorization: Bearer <token>`; a missing
or wrong one gets `401 invalid_admin_token`, and failures count against the
client address's `rate_limits.auth_failures_per_minute`). `/metrics`,
`/healthz` and `/readyz` on the same listener stay open. Keep the listener
private: it is never meant to face the internet.

**Browsers are refused.** A web page an operator visits can send requests to
a loopback address, and a "simple" request (a POST with a `text/plain` body,
say) needs no CORS preflight. So every `/admin/v1/*` request goes through
these checks. The first two read only headers and run **before** the admin
token's (so a page cannot use up the token failures of the operator's own
address); the third may read a byte of the body, so it runs **after** the
token's (a client without the token gets its 401 with nothing read):

1. On a loopback admin listener (`127.0.0.1`, `[::1]` or `localhost`), the
   `Host` header must be `localhost`, `127.0.0.1`, `[::1]` or the listener's
   own host, with or without a port; anything else gets `403 invalid_host`.
   This stops DNS rebinding: a page whose name was rebound to 127.0.0.1 is
   same-origin to itself and sends no `Origin` on a GET, but its `Host` is
   its own name. To reach a loopback admin listener from elsewhere, use a
   port-forward to `localhost` (`ssh -L 9090:127.0.0.1:9090 host`,
   `kubectl port-forward`); a listener on other interfaces (which needs the
   admin token) is reached by any name and does not check `Host`.
2. A request that carries an `Origin` header, or a `Sec-Fetch-Site` other
   than `none` or `same-origin`, gets `403 cross_site_request`.
3. A request with a non-empty body that is not `Content-Type:
   application/json` (parameters such as `charset` allowed) gets
   `415 unsupported_media_type`: that type forces a browser into a
   preflight, which the admin listener never grants. A request without a
   body (a reload, a rotate without options; chunked and empty too) needs no
   content type. For a chunked body the first byte must arrive within 5
   seconds, or the request ends with an error.

Each refusal is audited (`action` `admin.request`, `result` `rejected`,
with the route pattern, never the raw path). curl, scripts and the CLI pass
all three without trying.

The examples below assume:

```sh
ADMIN=http://127.0.0.1:9090
AUTH="Authorization: Bearer $SWITCHYARD_ADMIN_TOKEN"
JSON="Content-Type: application/json"
```

| Endpoint | What it does |
|---|---|
| `GET /admin/v1/providers` | Deployments' health, breakers, latency statistics and in-flight requests ([DESIGN §15.5](DESIGN.md)) |
| `GET /admin/v1/usage` | The usage report of one tenant (`?tenant=`) or all ([DESIGN §12.5](DESIGN.md)) |
| `POST /admin/v1/cache/purge` | Purge one tenant's response-cache entries |
| `POST /admin/v1/explain` | Explain how a key's request would be routed, with the directory and policies in force ([Explain as a key](#explain-as-a-key)) |
| `POST /admin/v1/reload` | Reload the configuration |
| `GET /admin/v1/control-plane` | This replica's control plane: on or off, installation id, version, last sync |
| `GET`, `POST /admin/v1/tenants` | List and create tenants |
| `GET`, `PATCH`, `DELETE /admin/v1/tenants/{id}` | Read, change and delete a tenant |
| `GET`, `POST /admin/v1/tenants/{id}/keys` | List and create a tenant's API keys |
| `GET`, `PATCH`, `DELETE /admin/v1/keys/{id}` | Read, change and revoke a key |
| `POST /admin/v1/keys/{id}/rotate` | Rotate a key |
| `GET`, `POST /admin/v1/tenants/{id}/credentials` | List and store a tenant's own provider keys ([bring your own key](#bring-your-own-key-credentials)) |
| `GET`, `PUT`, `DELETE /admin/v1/tenants/{id}/credentials/{cred}` | Read, replace and delete a credential |
| `POST /admin/v1/credentials/rewrap` | Move every credential's data key to the KMS's active key |
| `GET`, `POST /admin/v1/tenants/{id}/endpoints` | List and create a tenant's own provider endpoints ([tenant endpoints](#tenant-endpoints)) |
| `GET`, `PUT`, `DELETE /admin/v1/tenants/{id}/endpoints/{endpoint}` | Read, replace and delete an endpoint |
| `GET`, `POST /admin/v1/tenants/{id}/admin-tokens` | List and create a tenant's admin tokens |
| `DELETE /admin/v1/tenants/{id}/admin-tokens/{tok}` | Revoke a tenant admin token |

Errors use the gateway's OpenAI-shaped envelope, with `param` naming the
field at fault when there is one:

```json
{"error":{"message":"budgets[0].limit_usd: must be greater than 0","type":"invalid_request_error","param":"budgets[0].limit_usd","code":"invalid_value"}}
```

Every write (reload, purge, and each tenant, key, credential and admin
token write) logs an audit line (`"msg":"audit"`) with its `action`, its
`result` (`ok`, `rejected` or `error`), the client's `remote_ip`, its
`actor` (`operator`, or the id of the tenant admin token that made it, with
`actor_tenant`), the request ID and the IDs involved, and for a refusal its
`reason` (the error code). Audit lines never carry a key, a hash, a token or
a request body.

## Operations

### GET /admin/v1/providers

```sh
curl -s -H "$AUTH" $ADMIN/admin/v1/providers
```

Each provider's deployments with their breaker state, cooldowns, latency
estimates and in-flight count, plus the budget store's status. No secrets.
Each deployment has two circuits, with the same fields (`state`,
`next_transition`, `consecutive_failures`, `probes_in_flight`):
- `breaker` is the deployment's own circuit, opened by failures of the
  deployment (5xx, timeouts, connection errors) with any key.
- `operator_key` is the operator key's circuit, opened when the provider
  refuses the operator's key (401, 402, 403) `breaker.consecutive_failures`
  times in a row. It keeps only the operator's key off the deployment:
  tenants with their own keys keep using it.

### GET /admin/v1/usage

```sh
curl -s -H "$AUTH" "$ADMIN/admin/v1/usage?tenant=acme&from=2026-11-01&to=2026-11-30&group_by=key,model"
```

The same report as the public `GET /switchyard/v1/usage`, for the tenant
named by `tenant` or every tenant without it. A `tenant` that is not a valid
id is `400`.

### POST /admin/v1/cache/purge

```sh
curl -s -H "$AUTH" -H "$JSON" -d '{"tenant":"acme"}' $ADMIN/admin/v1/cache/purge
# {"tenant":"acme","namespace_version":4}
```

Bumps the tenant's cache namespace, so all its exact and semantic entries
stop matching at once. `400 unknown_tenant` for a tenant neither the
configuration nor the control plane defines, `503 cache_unavailable` when
the namespace store fails. Audited as `cache.purge`.

### POST /admin/v1/reload

```sh
curl -s -H "$AUTH" -X POST $ADMIN/admin/v1/reload
# {"result":"ok","fingerprint":"c5c48c57cd0a","restart_required":[]}
```

Loads, validates and applies the configuration files again (as SIGHUP
does). `400 {"result":"error","error":"…"}` when the new configuration is
rejected; the old one keeps serving. A reload rebuilds the directory of
tenants and keys from the new configuration and the control plane's data
the replica holds. Audited as `config.reload`.

## Tenants and keys (the control plane)

With `control_plane.enabled: true` (which needs `storage.ledger.driver:
postgres`, on PostgreSQL 13 or later), tenants and keys can be created, changed and revoked at runtime,
without a config edit or a reload. They are stored in the ledger's database
and reach every replica within about a second (see
[Propagation](#propagation)). Design: [DESIGN §17.2](DESIGN.md).

The configuration file's tenants and keys stay as they are. The listings and
reads below include them, marked `"source": "config"`, but they are read
only: a write to one answers `409 read_only_source` (edit the file and
reload instead). With the control plane off, the listings and reads still
show the configuration's entries, and every write answers
`404 control_plane_disabled`.

**An id both sources use** (a reload added to the file an id the database
already had) addresses the configuration's entry, for reads and writes
alike: `GET` shows it, and `PATCH`, `DELETE`, rotate and key creation answer
`409 read_only_source`. The database's entry, which the directory then
skips, is addressed with `?source=database` on `GET`, `PATCH`, `DELETE` and
rotate (`?source=config` asks for the file's entry only; any other value is
`400 invalid_source`); listings show both.

**Ids carry state.** A tenant's cache namespace, budget spend and usage
history are keyed by its id, whatever its source. The admin API refuses to
create an id a database tenant ever had, deleted or not, but it cannot know
an id a configuration file once had and no longer has: an id reused across
sources (a config tenant removed, then a new tenant created through the API
with its id, or the other way round) inherits that state, cached answers
included, until they expire. Never reuse a retired config tenant id.

### Objects

A **tenant**:

```json
{
  "object": "tenant",
  "id": "acme",
  "source": "database",
  "policy": "gold",
  "rate_limit": {"requests_per_minute": 600, "burst": 100, "max_concurrent_streams": 0},
  "budgets": [{"scope": "tenant", "window": "month", "limit_usd": "2000", "soft_at": 0.8, "on_exhausted": "block", "soft_profile": "cheap"}],
  "byok": "off",
  "created_at": "2026-11-30T12:00:00Z",
  "updated_at": "2026-11-30T12:00:00Z",
  "deleted_at": null,
  "version": 42
}
```

A **key** (never its plaintext or its hash):

```json
{
  "object": "key",
  "id": "k_3f9a0c1d2e4b5a697887",
  "tenant_id": "acme",
  "source": "database",
  "status": "active",
  "hint": "Xy7Q",
  "tags": ["prod"],
  "policy": "",
  "rate_limit": null,
  "expires_at": null,
  "grace_until": null,
  "created_at": "2026-11-30T12:00:00Z",
  "updated_at": "2026-11-30T12:00:00Z",
  "revoked_at": null,
  "version": 43
}
```

- `expires_at` is the key's own expiry; `grace_until` is the end of the
  grace period a rotation gave it. The key stops at the earlier of the two
  that are set, and `status` is `active`, `expired` (past that) or
  `revoked`. `expires_at` must be between 1970-01-01 and 9999-12-31 (else
  `400 invalid_value`).
- `hint` is the last four characters of a key the server generated, to
  tell keys apart; empty for a key created from a hash, and for config keys.
- `rate_limit` and `budgets` use the configuration's field names and rules
  ([configuration reference](configuration.md#tenants)); `limit_usd` is a
  decimal string. A `burst` left out gets the default (a sixth of the rate,
  at least 1); an explicit `0` is kept.
- `version` is the global version of the entry's last change; config
  entries have `0` and timestamps of `null`.
- `skipped`, when present, says why the directory leaves a database entry
  out although it is active: `id_collision` or `hash_collision` (a reload
  added the same id or hash to the configuration, which wins),
  `dangling_policy` or `dangling_profile` (a reload removed the policy or
  soft profile it names). The keys of a skipped tenant are skipped too, with
  the tenant's reason. It cannot authenticate until the cause is gone.

### Conventions

- **Bodies** are JSON objects decoded strictly: an unknown field, a wrong
  type, trailing data or a body over 64 KiB is `400 invalid_request`. A
  value that breaks a rule is `400 invalid_value` with `param` naming it
  (all problems are listed in the message).
- **IDs** follow the configuration's rules: 1 to 63 characters from `a-z`,
  `0-9`, `_` and `-`, starting with a letter or digit. They are unique
  across both sources (a key id across every tenant). When `id` is left out
  on create, one is generated: `t_` or `k_` and 20 hex digits.
- **ETags.** Every database tenant or key answer carries
  `ETag: "v<version>"`. `PATCH`, `DELETE` and rotate accept `If-Match` with
  that value (or `*`): when the entry has changed since, the answer is
  `412 precondition_failed` and nothing changes. Without `If-Match` the
  write applies to the current version.
- **Pagination.** Listings are in id order, byte by byte (`a-b` < `a_c` <
  `ab`; the database's id columns are `COLLATE "C"`, whatever its default
  collation): `?limit=` (default 100, at most 1,000), `?after=` (the
  `next_after` of the previous page), and `?include_revoked=true` to include
  deleted tenants or revoked keys. The answer is
  `{"object":"list","data":[…],"has_more":true,"next_after":"…"}`; config
  entries are merged in the same order.
- **Read your writes.** A write waits, up to a second, until a sync that
  started after the write has succeeded on the replica that served it, and
  says whether one did in the header `X-Switchyard-Applied: true|false`;
  `true` means the replica's directory holds the change, even after a
  restore made the database's versions go back. Usually it has, so a key
  created through one replica authenticates there as soon as the answer
  arrives; with `false` (a slow database or a large directory), it applies
  it moments later, like the other replicas, which follow within about a
  second.

| Status | Code | When |
|---|---|---|
| 400 | `invalid_request` | Malformed body, unknown field, wrong type |
| 400 | `invalid_value` | A rule broken; `param` names the field |
| 400 | `immutable_field` | A patch sets `id`, `hash`, `tenant_id` (or another read-only field) |
| 400 | `invalid_limit`, `invalid_cursor`, `invalid_include_revoked` | A bad listing parameter |
| 404 | `tenant_not_found`, `key_not_found` | No such tenant or key |
| 404 | `control_plane_disabled` | A write while `control_plane.enabled` is false |
| 409 | `id_conflict`, `hash_conflict` | The id or key hash is already used, by the database or the configuration |
| 409 | `read_only_source` | A write to a configuration entry |
| 400 | `invalid_source` | `?source=` other than `config` or `database` |
| 403 | `invalid_host` | A `Host` other than a loopback name, on a loopback admin listener (any admin route) |
| 403 | `cross_site_request` | A browser request: `Origin`, or a cross-site `Sec-Fetch-Site` (any admin route) |
| 409 | `deleted` | A change to a deleted tenant or revoked key, or a key for a deleted tenant |
| 409 | `key_inactive` | Rotating a revoked or expired key |
| 412 | `precondition_failed` | `If-Match` does not name the current version |
| 415 | `unsupported_media_type` | A body without `Content-Type: application/json` (any admin route) |
| 503 | `control_plane_unavailable` | The database did not answer, or this replica refuses it as another installation (or has not loaded it yet); nothing changed |

### GET /admin/v1/tenants

```sh
curl -s -H "$AUTH" "$ADMIN/admin/v1/tenants?limit=50"
curl -s -H "$AUTH" "$ADMIN/admin/v1/tenants?after=acme&include_revoked=true"
```

### POST /admin/v1/tenants

```sh
curl -s -H "$AUTH" -H "$JSON" $ADMIN/admin/v1/tenants -d '{
  "id": "acme",
  "policy": "gold",
  "rate_limit": {"requests_per_minute": 600},
  "budgets": [{"scope": "tenant", "window": "month", "limit_usd": "2000", "soft_at": 0.8, "soft_profile": "cheap"},
              {"scope": "key", "window": "day", "limit_usd": "50", "on_exhausted": "notify"}]
}'
```

`201` with the tenant, `Location` and `ETag`. Fields: `id` (optional),
`policy` (a policy of the configuration in force, or empty for the default),
`rate_limit`, `budgets`, `byok` (`off`, `preferred` or `required`; see
[bring your own key](#bring-your-own-key-credentials)). The same validation
as a config tenant applies.
`409 id_conflict` when the id is used, by the database (even a deleted
tenant) or the configuration. Audited as `tenant.create`.

### GET /admin/v1/tenants/{id}

```sh
curl -s -i -H "$AUTH" $ADMIN/admin/v1/tenants/acme
```

A database tenant, deleted or not, with its `ETag`; or a config tenant.

### PATCH /admin/v1/tenants/{id}

```sh
curl -s -H "$AUTH" -H "$JSON" -H 'If-Match: "v42"' -X PATCH $ADMIN/admin/v1/tenants/acme \
  -d '{"rate_limit": {"requests_per_minute": 1200, "burst": 0}, "policy": null}'
```

JSON merge semantics on `policy`, `rate_limit`, `budgets` and `byok`: a field left
out keeps its value, `null` resets it (no policy override, no rate limit,
no budgets), and a value replaces it whole. `200` with the tenant. Audited
as `tenant.update`.

### DELETE /admin/v1/tenants/{id}

```sh
curl -s -H "$AUTH" -X DELETE $ADMIN/admin/v1/tenants/acme
```

Soft-deletes the tenant and revokes all its keys and admin tokens, and
deletes its credentials, in the same write: they are refused on every
replica within about a second. `200` with the tenant
(`deleted_at` set). Deleting a deleted tenant changes nothing and answers
`200`. Audited as `tenant.delete`.

### GET /admin/v1/tenants/{id}/keys

```sh
curl -s -H "$AUTH" "$ADMIN/admin/v1/tenants/acme/keys?include_revoked=true"
```

### POST /admin/v1/tenants/{id}/keys

```sh
# A key the server generates: its plaintext is in this answer only.
curl -s -H "$AUTH" -H "$JSON" $ADMIN/admin/v1/tenants/acme/keys -d '{"id": "acme-backend", "tags": ["prod"], "expires_at": "2027-06-01T00:00:00Z"}'
# {"key":"sy_…","object":"key","id":"acme-backend",…,"hint":"Xy7Q",…}

# A key you generated yourself (switchyard keys generate): only its hash is sent.
curl -s -H "$AUTH" -H "$JSON" $ADMIN/admin/v1/tenants/acme/keys -d '{"hash": "sha256:0f7d…"}'
```

Fields: `id`, `tags`, `policy` (a configuration policy, an operator policy
from the database, or one of the tenant's own policies), `rate_limit`
(replaces the tenant's for this key), `expires_at` (RFC 3339, in the future), `hash` (`sha256:` and 64
lowercase hex digits). `201` with the key object, plus `key` (the plaintext)
when the server generated it: **store it now; it is never shown again**, and
only its SHA-256 and its last four characters are kept. `409 hash_conflict`
when the hash is used; `409 read_only_source` for a config tenant. Audited
as `key.create` (with `generated`).

### GET /admin/v1/keys/{id}

```sh
curl -s -i -H "$AUTH" $ADMIN/admin/v1/keys/acme-backend
```

### PATCH /admin/v1/keys/{id}

```sh
curl -s -H "$AUTH" -H "$JSON" -X PATCH $ADMIN/admin/v1/keys/acme-backend -d '{"tags": ["prod", "eu"], "expires_at": null}'
```

Merge semantics on `tags`, `policy`, `rate_limit` and `expires_at`; `id`,
`hash` and `tenant_id` cannot change (`400 immutable_field`). An
`expires_at` in the past expires the key as soon as each replica applies
the change. Audited as `key.update`.

### DELETE /admin/v1/keys/{id}

```sh
curl -s -H "$AUTH" -X DELETE $ADMIN/admin/v1/keys/acme-backend
```

Revokes the key: refused on every replica within about a second, and
usually at once on the replica that served the request
(`X-Switchyard-Applied: true`). Requests already in flight with it finish.
Revoking a revoked key answers `200` and changes nothing. Audited as
`key.revoke`.

### POST /admin/v1/keys/{id}/rotate

```sh
curl -s -H "$AUTH" -H "$JSON" $ADMIN/admin/v1/keys/acme-backend/rotate -d '{"grace": "1h"}'
# {"key":"sy_…","object":"key","id":"k_…",…,"previous":{"id":"acme-backend","expires_at":"…",…}}
```

Issues a new generated key and ends the old one in the same write. The new
key gets the old one's tags, policy, rate limit and own `expires_at` as that
write reads them, so a change committed just before is not lost; it never
gets a grace period. The old key is revoked at once without `grace` (or with
`"0s"`); otherwise its `grace_until` is set to now plus `grace` (a Go
duration such as `"30m"`) and it stops then, or at its own `expires_at` if
that is sooner. Rotating a key again during its grace period (a retry) is
allowed: the new key still gets the own expiry, and `grace_until` only ever
moves earlier, never later. `201` with the new key's plaintext (once) and object, and the old key
as `previous`. A revoked or expired key cannot be rotated:
`409 key_inactive` (create a new key instead). Audited as `key.rotate` (with
`new_key_id` and `grace`).

## Bring your own key: credentials

A tenant's **credential** is its own API key for one configured provider
(DESIGN §16.2). Its id is unique within its tenant (another tenant may use
the same id); `operator` and ids starting with `config` are reserved for
the usage ledger (400 `invalid_request`). With the tenant's `byok` mode `preferred` or `required`
(set on `POST` or `PATCH /admin/v1/tenants/{id}`, `{"byok":"required"}`),
its requests to that provider's deployments carry the credential's key
instead of the operator's. A tenant has at most one active credential per
provider. Credentials belong to database tenants: a configuration tenant
declares its own in the file (`tenants[].credentials`), and the API answers
`409 read_only_source` for it.

Storing a credential needs a KMS (`control_plane.credentials.kms.backend`);
without one, writes answer `503 credentials_unavailable`. The key is sealed
before it is stored: AES-256-GCM under a fresh data key, bound to its
tenant, credential id and provider, the data key wrapped by the KMS. The
answer, listings, logs and audit lines never show it again, only its last
four characters (`hint`).

```json
{
  "object": "credential",
  "id": "cred_3f2a…",
  "tenant": "acme",
  "provider": "openai",
  "hint": "Xy7Q",
  "kms": {"backend": "vault", "key_id": "switchyard:v3"},
  "max_concurrency": 0,
  "status": "active",
  "created_at": "…", "updated_at": "…", "deleted_at": null,
  "version": 57
}
```

`max_concurrency` is the most in-flight requests a replica sends with the
key, 0 for the operator's default (`control_plane.credentials.max_concurrency`:
its `default`, capped by its `max`; a larger value is `400 invalid_value`).
A credential at its limit makes its deployments ineligible for the request
(`credential_saturated`), so routing moves on; when nothing else can
serve, the answer is `429 tenant_credential_saturated` with
`Retry-After: 1`. The limit is kept per tenant and provider, so deleting a
credential and creating another for the provider keeps counting the
attempts in flight.

`status` is `active` or `deleted`, or, as the serving replica's routing
knows it, `rejected` (the provider refused the key, for every model with a
401 or 402, for one model with a 403 or a 404, a model the key's
organization or project may not use: it is out of the tenant's routing
there until it is replaced or `recheck_interval` passes) or `rate_limited`
(in its cooldown). A tenant admin token sees `kms.backend` but not
`kms.key_id` (the operator's key: an AWS key ARN names the operator's
account).

### GET /admin/v1/tenants/{id}/credentials

The tenant's credentials, paged like the other listings
(`?include_revoked=true` adds the deleted ones).

### POST /admin/v1/tenants/{id}/credentials

```sh
curl -s -H "$AUTH" -H "$JSON" "$ADMIN/admin/v1/tenants/acme/credentials?verify=true" \
  -d '{"provider":"openai","api_key":"sk-…"}'
# {"object":"credential","id":"cred_…","provider":"openai","hint":"Xy7Q",…,"verified":true}
```

`provider` is a provider id of the configuration, or `endpoint:<id>` for
one of the tenant's own endpoints whose `auth` sends a key (see Tenant
endpoints: the credential is that endpoint's key, verified against the
endpoint through the egress policy); `id` is optional
(`cred_` and 20 hex digits by default). `api_key` is 16 to 4096 characters
without whitespace (the hint is never most of the key). With `?verify=true`, the gateway first makes one cheap
authenticated call to the provider with the key, through the provider's own
configuration (it lists the provider's models): a key the provider refuses
answers `400 credential_rejected` and nothing is stored; a provider that
cannot be reached answers `502 verification_unavailable` and nothing is
stored either. Verifications are limited to 5 a minute per tenant on each
replica (429 `verify_rate_limited` with `Retry-After`). The count is in
the replica's memory, so behind a load balancer over N replicas a tenant
may verify up to 5×N keys a minute. A request takes a verification only
once it has passed every other check, just before the provider call: a
malformed body, a bad id or provider, or a stale `If-Match` uses none.
Storing without `?verify=true` is not limited. A second active credential for the same provider is `409
credential_conflict`: replace the first.

### GET /admin/v1/tenants/{id}/credentials/{cred}

One credential, with its `ETag`. Another tenant's credential is `404
credential_not_found`.

### PUT /admin/v1/tenants/{id}/credentials/{cred}

Replaces the key, `{"api_key":"…"}`, with `If-Match` optional and
`?verify=true` as on create; `max_concurrency` may come with it.
`{"max_concurrency":4}` alone replaces only the limit, with no KMS call. The credential keeps its id and
provider and gets a new version: every replica decrypts the new key on its
next use and never serves the old one again, and a rejection or cooldown of
the old key ends.

### DELETE /admin/v1/tenants/{id}/credentials/{cred}

Deletes the credential (soft: the row stays for its history), destroying
its ciphertext and wrapped key in the row. In `preferred` mode the tenant's
requests go back to the operator's key for that provider; in `required`
mode the provider is no longer eligible for it.

### POST /admin/v1/credentials/rewrap

Operator only. Moves a page of every tenant's credentials to the KMS's
active key, each in a write of its own that keeps the ciphertext and
changes only the wrapped data key and its key id (and the version). It is
idempotent: a credential already under the active key is left alone. The
body is optional: `{"after":"<cursor>","limit":100}` (1 to 1000).

```sh
curl -s -H "$AUTH" -X POST $ADMIN/admin/v1/credentials/rewrap
# {"object":"credential_rewrap","kms":{"backend":"local","key_id":"k2"},"examined":100,"rewrapped":97,"unchanged":3,"conflicts":0,"failed":0,"failed_ids":[],"has_more":true,"next_after":"acme/cred_…"}
```

Repeat with `after` set to `next_after` (`<tenant>/<credential id>`)
until `has_more` is false. Each credential has a budget of its own (30s),
a credential already under the active key id is skipped without a KMS
call, and a client that goes away ends the page at the last credential
handled (`next_after`), so nothing healthy is ever reported as failed.
`conflicts` counts credentials replaced or deleted meanwhile (run again);
`failed_ids` (`<tenant>/<credential id>`) names those whose data key
could not be unwrapped or wrapped again; the log says why (a key id the
KMS no longer has, or a KMS error: rerun). For the `local` backend, keep the old key listed in
`control_plane.credentials.kms.local.keys` until the rewrap is done; for
Vault, Transit decrypts every version it keeps; AWS KMS's own key rotation
is transparent (the key id stays), so a rewrap moves credentials only after
`key_id` changes or its alias is re-pointed; Cloud KMS decrypts with any
enabled version. The AWS and Cloud KMS backends unwrap only with keys the
operator chose; a credential under any other key is refused (fail
closed):
- AWS with `key_id` a key ARN or key id: that key, or one listed in
  `previous_key_ids`.
- AWS with `key_id` an alias: any key of the alias's account and region,
  so re-pointing the alias keeps the credentials under its previous key
  working, or one listed in `previous_key_ids`.
- Cloud KMS: any version of `key`, or of a key in `previous_key_ids`.

So list the old key in `previous_key_ids` while a change of `key_id` is
rewrapped. With an alias, `kms.key_id` in the answer is the key the alias
names now (learned with one Encrypt): a credential already under it is
counted `unchanged` with no KMS call.

### Credential errors

| Status | Code | When |
|---|---|---|
| 400 | `credential_rejected` | `?verify=true` and the provider refused the key |
| 400 | `invalid_value`, `invalid_verify` | A bad `provider`, `api_key`, `id` or `verify` |
| 404 | `credential_not_found` | No such credential for this tenant |
| 409 | `credential_conflict` | The tenant already has a credential for the provider |
| 429 | `verify_rate_limited` | More than 5 `?verify=true` a minute for the tenant |
| 409 | `read_only_source` | A configuration tenant |
| 502 | `verification_unavailable` | `?verify=true` and the provider could not be reached |
| 503 | `credentials_unavailable` | No KMS configured, or the KMS failed; nothing changed |

## Tenant endpoints

A database tenant's **endpoint** is a provider endpoint it runs or rents
itself (its Azure OpenAI resource, a self-hosted vLLM server, a regional
provider), which routes that tenant's requests and no one else's (DESIGN
§17.3). It needs `control_plane.endpoints.enabled`; otherwise writes answer
`404 endpoints_disabled`. A configuration tenant has none (`409
read_only_source`: the operator declares its providers in the file).
Tenant admin tokens manage their own tenant's endpoints (another tenant's
are `404`), but cannot set `tags` (`403 forbidden_scope`; a replace by a
tenant token keeps the operator's tags).

```json
{
  "object": "endpoint",
  "id": "azure-eu",
  "tenant": "acme",
  "wire": "openai",
  "base_url": "https://acme-eu.openai.azure.com/openai/v1",
  "auth": "api-key",
  "timeouts": {"total": "2m0s"},
  "max_concurrency": 16,
  "tags": [],
  "models": [
    {"serves": "gpt-6", "upstream_model": "gpt-6-acme", "pricing": {"input": "0", "output": "0"}},
    {"name": "acme-llama", "upstream_model": "meta/llama-4-70b", "pricing": {"input": "0.15", "output": "0.60"},
     "capabilities": ["streaming", "tools"], "context_window": 128000}
  ],
  "provider": "~acme.azure-eu",
  "credential_provider": "endpoint:azure-eu",
  "status": "active",
  "created_at": "…", "updated_at": "…", "deleted_at": null,
  "version": 81
}
```

- `wire` is `openai`, `anthropic` or `gemini`. `auth` is how the key is
  sent: the wire's own header (`bearer` for openai, `x-api-key` for
  anthropic, `x-goog-api-key` for gemini; the default), `bearer`,
  `api-key` (Azure OpenAI), or `none` for a server without a key. The key
  itself is a credential with `provider` `endpoint:<id>`; without one, an
  endpoint whose auth sends a key is ineligible (`503
  credential_unavailable` when nothing else can serve).
- `base_url` must pass the egress policy's URL rules (DESIGN §17.3):
  `https://` (unless the operator allows http), an allowed port (443 by
  default), a public host name or address, no credentials, query or
  fragment, and not `localhost`, a single-label name, an internal suffix
  (`.internal`, `.local`, …) or a private, loopback, link-local or
  metadata address in any spelling. A refusal is `400 egress_denied`, with
  a reason category (`scheme`, `port`, `userinfo`, `host`, `literal_ip`,
  `url`). The policy is checked again on every connection: a host that
  later resolves into a denied range is refused at dial time, and the
  tenant sees an unreachable endpoint.
- Requests to the endpoint carry `X-Switchyard-Hop` (loop protection);
  a request that comes back to the gateway through an endpoint is refused
  with `508 loop_detected`. Responses are never decompressed and are cut
  at `control_plane.endpoints.max_response_bytes` (64 MiB by default).
- `timeouts` (`connect`, `first_token`, `idle`, `total`, Go durations) are
  at most the operator's (`control_plane.endpoints.timeouts`), which are
  also the defaults. `max_concurrency` is capped by
  `control_plane.endpoints.max_concurrency.max`; 0 is the operator's
  default (32 unless set). It also caps the endpoint's connections. A saturated endpoint's deployments are ineligible
  (`credential_saturated`).
- `models` lists 1 to `control_plane.endpoints.max_models` (default 20)
  models. Each sets exactly one of `serves` (a catalog chat model, not an
  alias: the endpoint becomes one more deployment of it for this tenant,
  with its context and quality; `capabilities` may only narrow the
  model's) and `name` (a model of the tenant's own, reachable by that name;
  it may not be a catalog model, an alias or `auto…`: `409
  model_name_conflict`). `upstream_model` is the name sent to the
  endpoint. `pricing` (`input`, `output`, `cached_input`, `cache_write`,
  decimal strings in USD per million tokens) is the tenant's; an unknown
  price ranks last. A tenant-only `name` may not contain `/` (policy
  globs over deployment ids would not match across it); `upstream_model`
  may, except on the gemini wire, whose adapter puts it in the URL path:
  there it may not contain `..` or a `/` other than a single leading
  `models/`. A tenant's deployment is `<model>@~<tenant>.<endpoint>`
  (`gpt-6@~acme.azure-eu`): a client may pin it, and explain shows it with
  `"source": "tenant_endpoint"`.
- A tenant has at most `control_plane.endpoints.max_per_tenant` (default
  10) endpoints: `409 endpoint_limit`. Ids are never reused, deleted ones
  included (`409 id_conflict`).

### GET /admin/v1/tenants/{id}/endpoints

The tenant's endpoints, paged like the other listings
(`?include_revoked=true` adds the deleted ones).

### POST /admin/v1/tenants/{id}/endpoints

```sh
curl -s -H "$AUTH" -H "$JSON" "$ADMIN/admin/v1/tenants/acme/endpoints?verify=true" -d '{
  "id": "azure-eu", "wire": "openai", "auth": "api-key",
  "base_url": "https://acme-eu.openai.azure.com/openai/v1",
  "models": [{"serves": "gpt-6", "upstream_model": "gpt-6-acme", "pricing": {"input": "0", "output": "0"}}]}'
curl -s -H "$AUTH" -H "$JSON" "$ADMIN/admin/v1/tenants/acme/credentials?verify=true" \
  -d '{"provider":"endpoint:azure-eu","api_key":"…"}'
```

`id` is optional (`ep_` and 20 hex digits). With `?verify=true` the
gateway lists the endpoint's models once, through the egress policy and
without a key: an answer, even an authentication refusal, shows the
endpoint is reachable (`"verified": true`); an endpoint that cannot be
reached for any reason (DNS, the egress policy at dial time, TLS, a
timeout) is `502 endpoint_unreachable`, with no detail, and nothing is
stored. The key is verified with its credential's `?verify=true`. Both
share the 5-a-minute verification limit.

### GET /admin/v1/tenants/{id}/endpoints/{endpoint}

One endpoint, with its `ETag`. `conflicts` lists the endpoint's
tenant-only models whose names the operator has since given to a catalog
model or alias, an alias to `auto` included (`"model x shadows catalog
model or alias x"`): for the tenant, the name keeps meaning its own model,
even while its endpoint cannot serve (the tenant gets the endpoint's
error, not the operator's alias), unless the tenant's policy says
`tenant_endpoints: deny`, which leaves its endpoints and their model names
out of routing entirely. Operator policy rules keyed on a model name apply
to a tenant's own model of that name too.

### PUT /admin/v1/tenants/{id}/endpoints/{endpoint}

Replaces the whole endpoint (every field but `id`), with `If-Match`
optional (412 on a mismatch) and `?verify=true` as on create. Every
replica builds a new adapter for it at its next request and starts its
health afresh; its concurrency count carries over. A replace that moves
the endpoint's base URL (scheme, host, port, path or query; not a mere
change of spelling such as a trailing `/`), wire or auth mode
deletes and destroys its credential in the same write: the answer says
`"credential": "removed"`, and the key must be stored again (a stored key
never follows an endpoint to a URL it was not stored for). A tenant token's
replace keeps the operator's `tags` as the write finds them.

### DELETE /admin/v1/tenants/{id}/endpoints/{endpoint}

Deletes the endpoint (soft) and, in the same write, its credential, whose
key material is destroyed. A credential for `endpoint:<id>` is checked
against the endpoint inside its own write, so one created concurrently
with the delete is refused (`400 invalid_value`, `provider`). Every replica drops its connections and health
state as it syncs; the tenant's requests go back to the catalog's
deployments, and its own models are unknown again.

### Endpoint errors

| Status | Code | When |
|---|---|---|
| 400 | `egress_denied` | The `base_url` breaks the egress policy's rules |
| 400 | `invalid_value`, `invalid_request` | A bad field, an unknown field, a served model that is not a catalog chat model, a widened capability |
| 403 | `forbidden_scope` | A tenant admin token set `tags` |
| 404 | `endpoint_not_found`, `endpoints_disabled` | No such endpoint for this tenant; endpoints are off |
| 409 | `model_name_conflict` | A tenant-only model named like a catalog model, an alias or `auto…` |
| 409 | `endpoint_limit`, `id_conflict` | `max_per_tenant` reached; an id used before |
| 409 | `read_only_source` | A configuration tenant |
| 412 | `precondition_failed` | `If-Match` names another version |
| 429 | `verify_rate_limited` | More than 5 verifications a minute for the tenant |
| 502 | `endpoint_unreachable` | `?verify=true` and the endpoint could not be reached |

## Policies

With `control_plane.policies.enabled` (restart-only; it needs
`control_plane.enabled`), policies live in the control plane's database
too (DESIGN §13.3-13.5). **Operator policies** are global, managed with the
operator token under `/admin/v1/policies`; their ids follow the
configuration's id rules. **Tenant policies** belong to one database tenant,
managed by the operator or that tenant's admin tokens under
`/admin/v1/tenants/{id}/policies`, are created by `name`, and have the id
`~<tenant>.<name>`, which keys name. With it off, the database's policies
are not in force (tenants and keys that name one fail closed), references to
them are refused, creates and replaces answer `404 policies_disabled`, and
the routes still list, read and delete them so that you can clean up.

A policy's body is a configuration policy as JSON, with the YAML field names
and `extends`: prices are decimal strings (`"0.05"`), durations Go duration
strings (`"30s"`), `stream`, `has_tools` and `has_images` in a rule's
`match` booleans. Fields left out are inherited from the parent when the
policy `extends` one, or take the configuration's defaults otherwise.

```sh
# An operator policy over the configuration's "base".
curl -s -H "$AUTH" -H "$JSON" $ADMIN/admin/v1/policies -d '{
  "id": "eu-batch", "extends": "base", "require_tags": ["region_eu"],
  "max_cost_per_request_usd": "0.05",
  "rules": [{"name": "nightly", "when": "time.hour >= 22 && !stream", "set": {"profile": "cheap"}}]}'
# {"object":"policy","id":"eu-batch","source":"database","policy":{…},"flattened":{…},
#  "chain":["eu-batch","base"],"hash":"3fa1c0d2e4b59a71","status":"active","version":57,…}

# Validate and flatten without storing.
curl -s -H "$AUTH" -H "$JSON" "$ADMIN/admin/v1/policies?dry_run=true" -d '{"id":"eu-batch","extends":"base"}'

# A tenant's own policy, with the tenant's token, assigned to one of its keys.
curl -s -H "Authorization: Bearer $ACME_TOKEN" -H "$JSON" $ADMIN/admin/v1/tenants/acme/policies \
  -d '{"name": "strict", "extends": "eu-batch", "deny": ["*@experimental"]}'
curl -s -H "Authorization: Bearer $ACME_TOKEN" -H "$JSON" -X PATCH $ADMIN/admin/v1/keys/acme-backend -d '{"policy": "~acme.strict"}'
```

| Route | |
|---|---|
| `GET /admin/v1/policies` | the configuration's policies (`source: config`, read only) and the operator's, in id order, paged |
| `POST /admin/v1/policies` | create an operator policy: `id` and the body; `?dry_run=true`, `?adopt=true` |
| `GET`, `PUT`, `DELETE /admin/v1/policies/{id}` | read (a configuration id reads the configuration's; `?source=database` the database's), replace the whole body (`If-Match`), delete |
| `GET`, `POST /admin/v1/tenants/{id}/policies` | list, create (`name` and the body; `?dry_run=true`) |
| `GET`, `PUT`, `DELETE /admin/v1/tenants/{id}/policies/{name}` | read, replace, delete |

The policy object has `policy` (the policy's own fields), `flattened` (with
everything it inherits, when the directory in force holds it), `chain`, its
content `hash` (which keys cached auto-routed answers: an edit of the policy
or an ancestor changes it), `skipped` (why the directory in force skips it,
after a reload that invalidated it), `warnings` (on writes), `status`,
timestamps and `version` (the `ETag`).

**Validation.** Every write runs the configuration's own validation
(`config.CheckPolicy`) on the flattened policy against the configuration in
force, and answers `400 invalid_value` naming the field (`rules[0].when` with
the expression error's line and column, `extends` with the chain). Also:

- An operator policy may extend a configuration policy or another operator
  policy, and may not take a configuration policy's id or `default` (`409
  id_conflict`). A tenant policy must root in the policy the operator
  assigned to its tenant (the tenant's policy, else `default`, else the
  built-in defaults: then its chain holds only the tenant's own policies),
  directly or through the tenant's own policies; another tenant's policies
  answer as unknown.
- A tenant token's `extends` must be its tenant's base policy or one of its
  own policies, `~<tenant>.<name>`; anything else, or a chain that does not
  resolve, gets one fixed `400 invalid_value` (param `extends`) whether the
  id exists or not. A tenant token sees a flattened policy with the rules it
  inherits from its base by `{name, from}` only, and its chain up to the
  base; the operator sees everything. `from` is set in answers only.
- In a tenant policy, a glob the tenant writes (`match.model`,
  `match.header`, `match.tags`, `glob()` in `when`, `allow`, `deny`,
  `prefer`) is at most 256 bytes with at most 16 `*` runs and 16 character
  classes of at most 32 ranges in all (`[a-z]` is one range, `[abc]`
  three); each list the tenant writes (`allow`, `deny`, `prefer`,
  `require_tags`, and the same in a rule's `set`) has at most 64 entries;
  and the rules and lists the tenant wrote along the chain have at most 32
  glob conditions and 2,048 evaluation units (1 per rule, per match
  condition, per expression node and per list entry, plus 1 per class
  range of a glob): `400 invalid_value` (param `rules`, or the field).
  What the tenant inherits from its base (the operator's lists and rules)
  is never counted or capped.
- **A tenant's glob never matches a value over 4 KiB** (a header whose
  values add up to more, a model name or tag that long). End users choose
  their headers, so they can pad one to make a rule that matches on it not
  apply. That is safe for a rule that loosens nothing, since a tenant
  policy only tightens its base, but a rule meant to tighten when a header
  is absent or does not match must not rely on the glob alone: write it to
  tighten unless the header is present and matches, for example `"when":
  "!glob(header(\"X-Team\"), \"payments-*\")"`, which applies to a padded
  value too.
- A tenant policy may not set `routing_mode` (in the policy or a rule),
  `baseline_model`, `shadow` or `tenant_endpoints`: `400
  operator_only_field`. Whatever else it sets can only tighten its base, for
  every request (DESIGN §13.4).
- A policy that turns on the exact cache (with `storage.mode: redis` and no
  configuration policy caching at startup), the semantic cache, shadow
  sampling or prompt-cache affinity when this gateway did not start with
  that feature answers `400 feature_not_enabled`, naming it.
- Limits (`control_plane.policies`): `max_per_tenant` (20) tenant policies
  per tenant and `max_operator` (500) operator policies (`409
  policy_limit`, counted within the write); `max_rules` (64) rules of its
  own per policy (`400`). Bodies are at most 64 KiB, decoded strictly.
- `DELETE` of a policy an active tenant, key or policy names answers `409
  policy_in_use`, listing them, checked within the delete's own write.
  Deleting a tenant deletes its policies. `DELETE ?dry_run=true` answers
  `400 invalid_value` and deletes nothing. A database row that a
  configuration policy of the same id shadows (`skipped: id_collision`,
  reached with `?source=database`) is deleted whatever names the id: those
  references use the configuration's policy.
- Creating a policy whose id an active tenant, key or policy already names
  (a configuration policy a reload removed, whose tenants now fail closed;
  a deleted policy's id) answers `409 policy_id_referenced`, listing them,
  checked within the create's own write: they would silently route by the
  new policy. `?adopt=true` creates it anyway, and they use it from then
  on; the audit line says `adopt: true`. This is the way to move a policy
  from the configuration to the database without a window in which its
  tenants fail closed: remove it from the configuration and reload, then
  at once `POST` it with `?adopt=true` (or, with no window at all, create
  it under a new id, repoint the tenants and keys, then remove the
  configuration's).
- A `PUT` that would invalidate a policy extending this one (it would be
  skipped and its tenants' keys refused) answers `409
  policy_breaks_children` listing them, unless `?force=true`; a dry run
  lists them as `breaks_children`. The check reads this replica's
  directory, so it is best effort: a child created a moment earlier on
  another replica may not be listed. The directory build is the
  authority: a child the change invalidates is skipped with a reason
  (`skipped` on reads, `switchyard_policy_skipped`) and a log line.
- A tenant or key that names a database policy deleted meanwhile, or an id
  neither the database nor the configuration has, is refused within the
  write (`400 invalid_value`, param `policy`).

Writes are audited as `policy.create`, `policy.replace` and `policy.delete`
with the policy id, its `extends`, rule count and hash; dry runs too, with
`dry_run: true`.

Route explain (`POST /switchyard/v1/route/explain`, any API key) shows, in
`rule_trace`, the failing condition or sub-expression only for rules the
caller's own tenant wrote; the operator's rules show their name, source
and `"condition not met"`. `POST /admin/v1/explain` (below) and
`switchyard route explain` show the operator every condition.
`tenant_rule` and `tenant_quality_rule` name the tenant policy's rules
that applied; `matched_rule` stays the base's.

### Explain as a key

`POST /admin/v1/explain` explains how this replica would route a request
from a key, or from a caller of a tenant without a key, with the
directory and policies in force (database tenants, keys and policies
included), calling no upstream and charging nothing. The body:

```json
{"tenant": "acme", "key": "acme-backend",
 "headers": {"X-Switchyard-Profile": "cheap"},
 "request": {"model": "auto", "messages": [{"role": "user", "content": "hi"}]}}
```

`request` is a chat completions or Responses body; `headers` the request
headers that matter to routing (policy headers, `X-Switchyard-Tags`);
`key` may be left out. The answer is the explanation route explain gives.
With the operator's token, its `rule_trace` shows every rule's failing
condition. A tenant admin token may explain its own tenant's keys only
(`tenant` defaults to its own; another tenant is `400 unknown_tenant`, as
an unknown one) and gets the API key's view: the operator's rules by name
and outcome only. An unknown key is `400 unknown_key`; a malformed body
`400 invalid_request`; a request the gateway would refuse gets the error
it would answer with. Every call writes an audit line `route.explain` with
the tenant, the key and whether the trace was full, never the request.
Explain (this endpoint and the public one) never decrypts a tenant's
stored credentials: it takes them as usable, their health still
applying, so a credential the KMS cannot decrypt shows as eligible here
and is refused only by a real request.

```sh
curl -s -H "Authorization: Bearer $ADMIN_TOKEN" -H "$JSON" -X POST $ADMIN/admin/v1/explain \
  -d '{"tenant":"acme","key":"acme-backend","request":{"model":"auto","messages":[{"role":"user","content":"hi"}]}}'
```

## Tenant admin tokens

A **tenant admin token** (`sya_` and 43 characters) lets a tenant manage its
own keys, credentials, endpoints and policies without the operator's admin token. Only the
operator creates one; its value is in the create answer only, and the
database keeps its SHA-256 hash and last four characters.

```sh
curl -s -H "$AUTH" -H "$JSON" $ADMIN/admin/v1/tenants/acme/admin-tokens -d '{"id":"acme-ops","expires_at":"2027-06-01T00:00:00Z"}'
# {"token":"sya_…","object":"admin_token","id":"acme-ops","tenant":"acme","hint":"9fQe","status":"active","expires_at":"…",…}
curl -s -H "$AUTH" $ADMIN/admin/v1/tenants/acme/admin-tokens
curl -s -H "$AUTH" -X DELETE $ADMIN/admin/v1/tenants/acme/admin-tokens/acme-ops
```

`status` is `active`, `expired` or `revoked`. A revoked or expired token
stops working on every replica as soon as it applies the change (within
the sync interval, about a second); a request with it gets `401
invalid_admin_token`, which counts as a failed authentication. While the
replica's data is older than `control_plane.max_staleness`, tenant tokens
get `503 control_plane_stale` (not counted). Tenant admin tokens exist for
database tenants only, and authenticate only while `server.admin_token` is
set: without it the admin API is open to anyone who reaches the listener,
as the operator.

**What a tenant token may do.** Authorization is default-deny: only these
routes take a tenant token, and only for its own tenant.

| Route | A tenant token |
|---|---|
| `GET /admin/v1/tenants` | lists its own tenant only |
| `GET /admin/v1/tenants/{id}` | its own tenant |
| `GET`, `POST /admin/v1/tenants/{id}/keys` | its own tenant's keys; a key it creates may set `id`, `hash`, `expires_at` and `policy` (one of its tenant's own policies, `~<tenant>.<name>`), not `tags` or `rate_limit` (`403 forbidden_scope`, naming the field) |
| `GET`, `PATCH`, `DELETE /admin/v1/keys/{id}`, `POST …/rotate` | its own tenant's keys; a patch may set `expires_at`, and `policy` to one of its tenant's own policies or `null`, on a key whose policy is none or one of its own (a policy the operator assigned stays: `403 forbidden_scope`) |
| `GET`, `POST`, `PUT`, `DELETE …/policies` | its own tenant's policies ([Policies](#policies)) |
| `GET`, `POST`, `PUT`, `DELETE …/credentials` | its own tenant's credentials |
| `GET`, `POST`, `PUT`, `DELETE …/endpoints` | its own tenant's endpoints, without `tags` (`403 forbidden_scope`) |
| `GET …/admin-tokens`, `DELETE …/admin-tokens/{tok}` | its own tenant's tokens (it may revoke itself) |
| `GET /admin/v1/usage` | its own tenant's report (`?tenant=` may be omitted) |
| `POST /admin/v1/cache/purge` | its own tenant's cache (`tenant` may be omitted) |
| `POST /admin/v1/explain` | its own tenant's keys (`tenant` may be omitted), with the API key's view of the rule trace |

Every other route (`/providers`, `/reload`, `/control-plane`, operator
policies (`/admin/v1/policies`), tenant creation, change and deletion
(assigning a tenant's policy included), `/credentials/rewrap`, admin token creation)
answers `403 forbidden_scope`, audited with the actor. Another tenant's
objects, configuration keys included, answer `404`, exactly as missing
ones do, checked before anything else looks at them (the cache purge and
explain answer `400 unknown_tenant`, their answer for any unknown tenant).
Credential ids are per tenant, so creating one never reveals another
tenant's. **API key ids are global** (as since P14): creating a key with
an id any tenant (or the configuration) uses answers `409 id_conflict`,
which tells a token that the id exists. Key ids are not confidential;
let the server generate them (`k_` and 20 hex digits), or use random
ones, rather than names that say something about a customer.

A tenant token may also clear an expiry the operator set on one of its
keys (`expires_at: null`): expiry is the tenant's to manage. A replica
that cannot sync keeps honoring a revoked tenant token until it syncs
again; set `control_plane.max_staleness` to bound that. The admin guard (browser checks, the
failure limiter) applies to tenant tokens as to the operator's.

## Propagation

Each write is one Postgres transaction that takes a global version and sends
a `NOTIFY` on `switchyard_control_plane`. Every replica listens on a
dedicated connection, applies the rows changed since its version, and
rebuilds its in-memory directory: a change reaches every replica within
about a second (milliseconds in practice). Each replica also polls every
`control_plane.poll_interval` (default 5s), so if a notification is lost (a
connection pooler in transaction mode drops `LISTEN`, say), the change is
delayed by one interval at most. Every 5 minutes, a replica also reloads
every active tenant and key and replaces what it holds, and it does so at
once when the database's version is below its own: the database's history
went back (a restore from a backup, or a failover to a standby that lacked
the last commits). Each is logged and counted
(`switchyard_control_plane_syncs_total{trigger="full"}` and
`{trigger="regression"}`, the latter with a WARN line). A key the database
lost then stops authenticating; one written after the restore arrives.

**Installation id.** Migration 0005 writes a random installation id in
`cp_meta`, once; restores and replicas copy it. A replica remembers the id
it loaded at startup and refuses any read from a database with another id
(or none), say after a DSN or DNS mistake points it at another
environment's database or an empty one: it keeps its directory, logs at
ERROR, counts `switchyard_control_plane_syncs_total{result="wrong_installation"}`,
and its staleness grows, so `max_staleness` applies. Its admin writes then
answer `503 control_plane_unavailable` without touching that database (and
`GET /admin/v1/control-plane` says `"writable": false`), so an operator
cannot revoke a key in the wrong database by mistake. After a deliberate
move to a new database, restart the replicas. `GET /admin/v1/control-plane` shows
the id a replica holds:

```sh
curl -s -H "$AUTH" $ADMIN/admin/v1/control-plane
# {"object":"control_plane","enabled":true,"installation_id":"5f0c…","version":42,"last_sync_at":"2026-11-30T12:00:05Z","writable":true}
```

A request keeps the tenant and key settings it authenticated with for its
whole life: a revocation stops new requests as soon as a replica applies
it, and requests in flight finish.

While the database is unreachable, a replica keeps serving its last
directory, counts the failures in
`switchyard_control_plane_syncs_total{result="error"}` and exposes when its
last good sync started reading in
`switchyard_control_plane_last_sync_timestamp_seconds`. With
`control_plane.max_staleness` set (at least 1s and 3 × `poll_interval`), the
database's keys are refused once that age passes it: such a request gets
`503 control_plane_stale` with `Retry-After: 1`, an OpenAI-shaped
`server_error` (the key may be fine; the gateway cannot confirm it), counted
in `switchyard_control_plane_stale_rejections_total`. It is not counted as a
failed authentication, so the configuration's keys keep working, from the
same client address too. At startup the database must be reachable: the
replica loads every active tenant and key before `/readyz` reports it ready.

**Failed authentications.** An expired database key gets `401
invalid_api_key`, but its hash matched a real entry, so it does not count
against `rate_limits.auth_failures_per_minute`. A revoked or deleted key is
gone from the directory, so it counts like any unknown key: a client that
keeps sending one can make its address hit the limit (and get 429 for every
key) as a guesser would.

**Clocks.** An expiry is checked on each replica's own clock, a rotation's
grace period starts at the database's clock, and "in the future" on create
is the serving replica's clock: with clocks out of step, a key expires at
slightly different instants on different replicas. Keep the clocks in sync
(NTP); a short grace period is only as exact as they are.

| Metric | Meaning |
|---|---|
| `switchyard_control_plane_version` | The highest version the replica's directory has applied |
| `switchyard_control_plane_syncs_total{trigger,result}` | Syncs by `start`, `notify`, `poll`, `full` or `regression`; `ok`, `error` or `wrong_installation` |
| `switchyard_control_plane_last_sync_timestamp_seconds` | When the last successful sync started reading |
| `switchyard_control_plane_principals{source,kind}` | Tenants and keys in the directory by source |
| `switchyard_control_plane_skipped_total{reason}` | Database entries that started being skipped |
| `switchyard_control_plane_stale_rejections_total` | Database keys refused past `max_staleness` |
| `switchyard_kms_requests_total{backend,op,result}` | Calls to the credentials' KMS: `wrap`, `unwrap` or `token`; `ok`, `error` or `timeout` |
| `switchyard_kms_request_duration_seconds{backend,op}` | Their duration |
| `switchyard_credential_resolutions_total{result}` | Credentials looked up for requests: `hit`, `decrypted`, `stale` (served past the TTL while the KMS fails), `failed`, `negative` |
| `switchyard_credential_cache_entries` | Decrypted credentials the replica holds |
| `switchyard_credential_ineligible_total{provider,reason}` | Providers left out of a request for its tenant's credential: `credential_unavailable`, `credential_rejected`, `credential_rate_limited`, `credential_saturated`, `byok_required`; a tenant endpoint's `provider` is `tenant_endpoint` |
| `switchyard_egress_denied_total{reason}` | Tenant endpoint URLs and connections the egress policy refused: `scheme`, `port`, `userinfo`, `host`, `literal_ip`, `url` (URL rules, at create time or when an endpoint is loaded), `address` (a dialed or resolved address in a denied range), `resolve` (no address), `redirect` |
| `switchyard_credential_attempts_total{provider,credential,outcome}` | Upstream attempts whose provider refused (`auth`) or rate-limited (`rate_limited`) the key they were made with, or answered 404 to a tenant's key (`not_found`, a model its organization may not use); `credential` is `operator` (the operator's key) or `tenant` (a tenant's own key), never a tenant or credential id |
| `switchyard_upstream_requests_total{provider,model,outcome,credential}` | Every upstream attempt by outcome; `credential` as above, so a tenant key's `auth` and `rate_limited` can be told from the provider's own failures |

The budget utilization gauge (`switchyard_budget_utilization_ratio`) covers
the configuration's budgets only: the database's are enforced the same way,
but a gauge series (and a budget-store read at every scrape) per database
tenant or key would not scale. Read a database tenant's spend from the usage
report (`GET /admin/v1/usage?tenant=<id>`).
