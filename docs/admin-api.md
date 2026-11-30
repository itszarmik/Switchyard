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
| `POST /admin/v1/reload` | Reload the configuration |
| `GET /admin/v1/control-plane` | This replica's control plane: on or off, installation id, version, last sync |
| `GET`, `POST /admin/v1/tenants` | List and create tenants |
| `GET`, `PATCH`, `DELETE /admin/v1/tenants/{id}` | Read, change and delete a tenant |
| `GET`, `POST /admin/v1/tenants/{id}/keys` | List and create a tenant's API keys |
| `GET`, `PATCH`, `DELETE /admin/v1/keys/{id}` | Read, change and revoke a key |
| `POST /admin/v1/keys/{id}/rotate` | Rotate a key |

Errors use the gateway's OpenAI-shaped envelope, with `param` naming the
field at fault when there is one:

```json
{"error":{"message":"budgets[0].limit_usd: must be greater than 0","type":"invalid_request_error","param":"budgets[0].limit_usd","code":"invalid_value"}}
```

Every write (reload, purge, and each tenant and key write) logs an audit
line (`"msg":"audit"`) with its `action`, its `result` (`ok`, `rejected` or
`error`), the client's `remote_ip`, the request ID and the IDs involved, and
for a refusal its `reason` (the error code). Audit lines never carry a key,
a hash, a token or a request body.

## Operations

### GET /admin/v1/providers

```sh
curl -s -H "$AUTH" $ADMIN/admin/v1/providers
```

Each provider's deployments with their breaker state, cooldowns, latency
estimates and in-flight count, plus the budget store's status. No secrets.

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
`rate_limit`, `budgets`. The same validation as a config tenant applies.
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

JSON merge semantics on `policy`, `rate_limit` and `budgets`: a field left
out keeps its value, `null` resets it (no policy override, no rate limit,
no budgets), and a value replaces it whole. `200` with the tenant. Audited
as `tenant.update`.

### DELETE /admin/v1/tenants/{id}

```sh
curl -s -H "$AUTH" -X DELETE $ADMIN/admin/v1/tenants/acme
```

Soft-deletes the tenant and revokes all its keys in the same write: they are
refused on every replica within about a second. `200` with the tenant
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

Fields: `id`, `tags`, `policy`, `rate_limit` (replaces the tenant's for this
key), `expires_at` (RFC 3339, in the future), `hash` (`sha256:` and 64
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

The budget utilization gauge (`switchyard_budget_utilization_ratio`) covers
the configuration's budgets only: the database's are enforced the same way,
but a gauge series (and a budget-store read at every scrape) per database
tenant or key would not scale. Read a database tenant's spend from the usage
report (`GET /admin/v1/usage?tenant=<id>`).
