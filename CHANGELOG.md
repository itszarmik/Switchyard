# Changelog

All notable changes to Switchyard. Versions follow [Semantic
Versioning](https://semver.org/); before 1.0, a minor version may change
the configuration or the API.

## v0.11.0 (2026-12-10)

Policies at runtime: policies stored in Postgres and synced like keys,
inheritance with `extends`, tenant policies that can only tighten what the
operator assigned, and a built-in `when:` rule-expression language.

### Policies at runtime (P18)

- **Rule expressions.** A rule may set `when:`, an expression ANDed with
  its `match` (package `internal/policy/expr`, no dependencies): string,
  number, bool and list literals; the attributes `model`, `profile`,
  `task`, `difficulty`, `key.id`, `key.tags`, `tags.<key>`,
  `header("Name")`, `stream`, `has_tools`, `has_images`,
  `est_input_tokens`, `time.hour` and `time.weekday` (UTC); `== != < <= >
  >= in && || !`, `glob(s, "pattern")` and `has(...)`. Type-checked at load
  or create time with positioned errors; at most 1,024 bytes, 32 levels and
  128 nodes; compiled to closures and evaluated without allocating; fuzzed.
  An expression that reads `task`, `difficulty` or `est_input_tokens` makes
  its rule a quality rule.
- **Inheritance.** `extends: <policy id>` for configuration and database
  policies: set fields override, `cache`, `prompt_cache` and `hedging`
  merge field by field, the parent's rules follow the child's; chains are
  acyclic and at most 4 deep, flattened at load or write time.
- **Policies in the database.** With `control_plane.policies.enabled`
  (restart-only, off by default; limits `max_per_tenant` 20, `max_rules`
  64, `max_operator` 500), operator policies (`/admin/v1/policies`) and
  tenant policies `~<tenant>.<name>` (`/admin/v1/tenants/{id}/policies`,
  also with the tenant's admin tokens) are created, replaced and deleted
  through the admin API, with ETags, strict 64 KiB bodies, audit lines,
  `?dry_run=true` (the flattened policy and its hash, nothing stored),
  and `409 policy_in_use` listing the tenants, keys and policies that still
  name one. Migration 0009 adds `cp_policies`. Every replica compiles them
  into an engine overlay once per change, never per request; a database
  operator policy resolves exactly as a configuration one does.
- **Tenant policies only tighten.** For every request the tenant policy's
  result is the operator's policy for the tenant tightened by the
  tenant's: both allow lists must hold, denies and required tags add up,
  caps and quality bars take the stricter value, caches, prompt-cache
  affinity and hedging can only be turned down, and `routing_mode`,
  `baseline_model`, shadow sampling and `tenant_endpoints` stay the
  operator's (setting them is `400 operator_only_field`). Tenant tokens may
  assign their own policies to their own keys; a tenant's base policy, and
  a policy the operator assigned to a key, stay the operator's.
- **Validation is shared.** `config.CheckPolicy` validates one policy
  against the loaded configuration for config loading, the admin API and
  the directory build. A database policy a reload invalidates is skipped
  with a reason, a WARN line and `switchyard_policy_skipped{policy,
  reason}` (tenant policies count under `tenant_policy`); its tenants and
  keys fail closed. A database policy that turns on a feature the gateway
  did not start with answers `400 feature_not_enabled`.
- **Cache keys** of auto-routed answers carry the policy's content hash
  (and a tenant policy's base's).
- **Explain** shows `policy_chain`, `policy_hash`, `base_policy` and a
  `rule_trace`: every rule, matched, applied, or the first condition or
  sub-expression that failed. Built for explain only.

### Hardening (P18 review)

Three rounds of adversarial review; every finding is a regression test.

- Inheritance: configuration policies are final once loaded, so a
  database policy extending a configuration chain flattens exactly like
  the same chain written in configuration. The content hash also covers
  the definitions of the profiles a policy can select.
- Tightening: a tenant policy never raises the quality bar above its
  base's ceiling, or above a budget's soft profile during a downgrade. Its
  prefer list comes before the base's. Header and profile warnings say
  what was applied, and the access log and explain show `tenant_rule`
  next to `matched_rule`.
- Bounded cost for tenant-written patterns: globs use a linear-time
  matcher with exactly `path.Match`'s results (character classes by table
  lookup, binary search for non-ASCII). A tenant's own patterns are at
  most 256 bytes, 16 stars and 32 class ranges, its lists at most 64
  entries, a chain at most 32 globs and 2,048 evaluation units, and its
  globs never read values over 4 KiB. Limits count only what the tenant
  wrote, not its operator base. The worst valid tenant chain resolves in
  under 1 ms, with ASCII or non-ASCII headers.
- The router reads which deployments each policy glob matches from an
  index built with the policies, with no per-request work, locks or
  copies (64 star-heavy deny globs over 200 deployments: 0.18 ms per
  decision, not 4.8 ms).
- Explain: an API key sees the conditions of its own tenant's rules only.
  New `POST /admin/v1/explain` lets the operator explain a request as any
  key with the live directory and the full rule trace; a tenant admin
  token can explain its own keys, with the API key's view. Explain never
  decrypts a tenant's stored credential.
- Stores check every policy reference inside the write: deleted policies
  are refused, unknown ids are resolved against the configuration, and a
  store never told the configuration's ids refuses them. Creating a
  policy whose id is already named answers 409 `policy_id_referenced`
  unless `?adopt=true`. A replace that would break child policies answers
  409 `policy_breaks_children` unless `?force=true`. Editing a tenant's or
  key's other fields never fails on its database policy.
- `control_plane.policies.enabled: false` takes database policies out of
  force (list, read and delete still work). A tenant token's `extends` is
  limited to its base and its own policies, with one message for anything
  else, and it sees its base's rules by name only. Dry runs are audited,
  and `DELETE ?dry_run=true` is refused.
- A replica that doesn't run a feature a database policy turns on
  compiles it with the feature off (`switchyard_policy_degraded`).
- Runtime: each snapshot holds its own policy overlay. A reload builds
  and compiles the new directory's policies outside the directory lock,
  before the new snapshot serves, and drops that primed overlay once it is
  in force. A request reads the directory and the clock once.

### Upgrade notes

- Roll every replica out before using policy fields a release adds: an
  older replica skips the policy (`unreadable`).
- Cached auto-routed entries miss once after the upgrade: their keys now
  carry the policy's content hash. Concrete-model entries are unaffected.
- Database policies are off until `control_plane.policies.enabled: true`
  (restart-only). With it off, nothing routes differently.
- Migration 0009 runs at startup (a new table and indexes; no rewrite of
  existing rows).
- New metrics `switchyard_policy_skipped{policy, reason}` and
  `switchyard_policy_degraded{policy, reason}`.
- DESIGN §13 no longer lists the policy fields `budgets`, `limits` and
  `drop_unsupported_params`, which policies never had.

## v0.10.0 (2026-12-04)

Tenant endpoints: tenants route to provider endpoints they run or rent
themselves, behind an egress policy that makes server-side request forgery
impossible by construction; and per-credential concurrency limits.

### Tenant endpoints (P17)

- Database tenants manage their own endpoints through the admin API
  (`/admin/v1/tenants/{id}/endpoints`: list, create, get, replace, delete,
  with ETags, strict decoding, audit lines and `?verify=true`), available
  to tenant admin tokens for their own tenant (`tags` are the operator's).
  An endpoint has a wire (`openai`, `anthropic`, `gemini`), a base URL, an
  auth mode (the wire's own header, `bearer`, `api-key` for Azure, or
  `none`), timeouts within the operator's, a `max_concurrency` and up to
  20 models, each serving a catalog model for that tenant only (`serves`)
  or a tenant-only model with its own name. Its key is a credential with
  provider `endpoint:<id>`, deleted and shredded with the endpoint.
  Migration 0008 adds `cp_endpoints` and `cp_credentials.max_concurrency`.
- A tenant endpoint is one more candidate for its tenant only (provider
  `~<tenant>.<endpoint>`, deployment `<model>@~<tenant>.<endpoint>`):
  cost-aware routing (a self-hosted endpoint priced at 0 wins), health,
  failover to the catalog's deployments, hedging, explain (`"source":
  "tenant_endpoint"`). It has its own breaker, cooldown and concurrency
  handle, forgotten when it is deleted. Shadow sampling, the judge, the
  semantic cache's embedder, savings baselines and observe mode never use
  it. A policy's `tenant_endpoints: deny` excludes tenants' endpoints.
- `control_plane.endpoints` (off by default; restart-only): `enabled`,
  `max_per_tenant` (10), `max_models` (20), `max_concurrency`, `timeouts`
  and the `egress` policy.
- The egress policy (`internal/egress`) checks every connection to a
  tenant endpoint on the address actually dialed: loopback, private,
  shared, link-local (cloud metadata), unique-local, multicast, reserved,
  documentation and benchmarking ranges, NAT64 and IPv4-compatible
  addresses, and 6to4, Teredo and IPv4-mapped forms of denied addresses
  are refused, as are proxies from the environment, redirects, plain HTTP
  and ports other than 443, unless the operator opens them (`allow_cidrs`,
  `allow_http`, `allowed_ports`); `deny_cidrs` and `allow_hosts` narrow it.
  The same rules check a URL at create time (400 `egress_denied`); a
  refusal at resolution or dial time looks like an unreachable host.
  `switchyard_egress_denied_total{reason}` counts refusals, and the
  `SwitchyardEgressDenied` alert fires on dial-time ones.
- Metrics never carry tenant-chosen strings: tenant endpoints are labeled
  `provider="tenant_endpoint"`, `deployment="tenant_endpoint"` and
  `model="tenant_model"` (or the served catalog model).

### Per-credential concurrency (P17)

- A database credential may set `max_concurrency` (create, or
  `PUT …/credentials/{cred}` with `{"max_concurrency":n}` alone), bounded
  by `control_plane.credentials.max_concurrency` (`default`, `max`). A
  saturated credential or endpoint makes its deployments ineligible
  (`credential_saturated`); when nothing else can serve, the answer is
  `429 tenant_credential_saturated` with `Retry-After: 1`.

### Hardening (P17 review)

Three rounds of adversarial review; every finding is a regression test.

- Egress: cloud metadata and credential services (169.254.0.0/16,
  fe80::/10, `fd00:ec2::/64`, `fd20:ce::254`, 100.100.100.200,
  192.0.0.192, Azure's WireServer 168.63.129.16) are denied whatever
  `allow_cidrs` opens, including when embedded in IPv6. `allow_cidrs` may
  be no broader than /8 (IPv4) or /32 (IPv6), and each list takes at most
  64 entries. IPv6 is allowed only inside global unicast. NAT64 (every RFC
  6052 layout, the local-use prefix denied by default), SIIT and ISATAP
  forms are decoded and checked. Names are resolved fully qualified (no
  search domains), with one connect deadline for the lookup and every
  address.
- Tenant endpoint responses: no compression, and a per-response cap
  (`control_plane.endpoints.max_response_bytes`, 64 MiB) that covers
  streams. Connections are capped at the endpoint's concurrency limit,
  which defaults to 32. Refusals are logged at INFO with tenant and
  endpoint, rate-limited per endpoint, and `SwitchyardEgressDenied` fires
  on denied destinations only.
- Keys stay with their destination. Any change of an endpoint's base URL
  (path and query included), wire or auth mode deletes and shreds its
  stored key in the same write (`"credential": "removed"`). A credential
  for `endpoint:<id>` is checked against the endpoint inside its own
  write. On the gemini wire, `upstream_model` may not contain `..` or a
  `/` beyond a leading `models/`.
- Endpoint verification (`?verify=true`) uses a throwaway adapter and
  never touches live endpoints' state.
- Loop protection: requests to tenant endpoints carry `X-Switchyard-Hop`,
  and a request that comes back is refused with 508 `loop_detected`. Set
  `control_plane.endpoints.loop_id` on deployments that share an
  installation id. No trace context is sent to tenant endpoints.
- Concurrency counts survive endpoint replaces and credential
  re-creation, and a stray release never takes a count below zero. When
  any candidate was excluded for saturation, the answer is 429.
- Names: tenant-only model names may not contain `/`, and policy globs
  match every deployment id with `path.Match`, so `*@~*` matches every
  tenant-only deployment. A tenant's own model keeps its name when the
  operator later adds a catalog model or alias with it (listed under
  `conflicts`). Under `tenant_endpoints: deny` a tenant's endpoints are
  out of routing entirely. `/v1/models` lists the caller's own tenant-only
  models, and only when its policy allows them.
- Requests served by tenant endpoints record no savings.
- `tenant_endpoint`, `tenant_model` and `tenant_credential` are reserved
  provider and model ids.

### Upgrade notes

- Tenant endpoints are off until `control_plane.endpoints.enabled: true`
  (restart-only). With it off, nothing routes differently.
- New alert `SwitchyardEgressDenied` in the Helm chart's alert rules and
  `deploy/`: reload Prometheus rules after upgrading.
- Migration 0008 runs at startup (adds a table and a column with a
  default: no rewrite of existing rows).
- A provider or model with id `tenant_endpoint`, `tenant_model` or
  `tenant_credential` no longer validates: rename it.
- New label values only: `switchyard_credential_ineligible_total` gains
  `reason="credential_saturated"`, and tenant endpoints appear as
  `tenant_endpoint`/`tenant_model` in the upstream, cost, token and
  breaker metrics.

## v0.9.0 (2026-12-02)

Bring your own key: tenants pay their providers directly with their own
API keys, sealed under a KMS, and manage them with tenant-scoped admin
tokens.

### Tenant credentials (P16)

- Tenants get a `byok` mode, `off` (default), `preferred` or `required`,
  in the configuration (`tenants[].byok`) and on database tenants (admin
  API `byok`, migration 0007 `cp_tenants.byok`). With a credential for a
  provider, the tenant's attempts on that provider's deployments carry its
  own key; `required` routes only to providers it has one for. A
  credential that cannot be used makes its provider ineligible for the
  request: never a silent fallback to the operator's key.
- Configuration tenants declare credentials as secrets
  (`tenants[].credentials: {<provider id>: ${VAR}}`). Database tenants'
  are stored through the admin API, sealed: AES-256-GCM under a fresh data
  key per credential, bound to tenant, credential id and provider, the data
  key wrapped by a KMS (`control_plane.credentials.kms`): `local`, `vault`
  (Transit), `aws` (KMS, Signature V4 in-house, environment or EKS web
  identity credentials) or `gcp` (Cloud KMS, metadata server or
  service-account key file). No new dependencies. Migration 0007 adds
  `cp_credentials` (ciphertext, nonce, wrapped key, backend, key id, hint;
  at most one active per tenant and provider).
- A per-replica `CredentialResolver` decrypts on first use and caches the
  plaintext for `control_plane.credentials.cache_ttl` (10m), one KMS call
  per credential per burst, failures remembered for 10s; a cached
  credential keeps working through a KMS outage (for up to one more TTL).
- Health is per key: a tenant key's 401/402 (the whole key), 403 or 404
  (that model only: a 404 to a tenant's key is a model its organization
  may not use) or 429 goes to that credential's own state
  (`recheck_interval`, 5m, then one attempt; or the cooldown), and the
  operator key's refusals and 429s keep the deployment out for the
  operator's key only. Auth failures no longer count toward the shared
  breaker, which only key-independent failures (5xx, timeouts, connection
  errors) feed. A deployment refused the operator's key
  `breaker.consecutive_failures` times in a row opens its operator-key
  circuit: out for the operator's key for `breaker.open_for`, then
  half-open with `breaker.half_open_probes` probes (`operator_key` in
  `/admin/v1/providers`; `switchyard_circuit_state` and
  `switchyard_circuit_transitions_total` gain a `scope` label,
  `deployment` or `operator_key`). `SwitchyardCircuitBreakerOpen` watches
  `scope="deployment"`, and `SwitchyardUpstreamAuthFailures` now counts
  the operator's key only
  (`switchyard_credential_attempts_total{credential="operator"}`), so a
  tenant's refused key no longer pages. `switchyard_upstream_requests_total`
  gains a `credential` label (`operator` or `tenant`), and
  `SwitchyardProviderErrorRateHigh` counts `auth`, `rate_limited` and
  `not_found` for the operator's key only (5xx, timeouts and connection errors for both);
  dashboards or rules that match its series by their full label set need
  the new label. A tenant credential's health is
  kept under its key's payload: a rewrap keeps it, a replaced key starts
  afresh; a rejected credential gets exactly one probe per recheck
  interval. The tenant gets `tenant_credential_rejected`
  (400) or `tenant_credential_rate_limited` (429, `Retry-After` its
  remaining cooldown); `credential_unavailable` (503, saying why) when its
  only eligible credentials cannot be decrypted.
- Credential ids are unique per tenant; `operator` and ids starting with
  `config` are reserved; keys are 16 to 4096 characters; `?verify=true`
  is limited to 5 a minute per tenant on each replica, counted only when
  the provider is called; tenant tokens do not see the KMS key id.
- KMS: Cloud KMS tokens and AWS temporary credentials the KMS refuses as
  invalid or expired are fetched again at once; after an
  `AccessDeniedException` with temporary credentials the role is assumed
  again at most once a minute (so IAM "revoke active sessions" recovers
  without a restart); aliases are refused in `aws.previous_key_ids`; AWS and Cloud KMS unwrap only with the configured key or
  `previous_key_ids`, and, with an AWS alias `key_id`, any key of the
  alias's account and region, so re-pointing the alias keeps existing
  credentials working and the rewrap moves them; plain http to a remote KMS needs
  `insecure_http: true`; AWS China regions get `.amazonaws.com.cn`
  endpoints; decrypted credentials leave memory after their TTL on idle
  replicas too, when deleted or replaced through any replica, and after a
  version regression; a synced rewrap keeps them (no KMS call).
- Admin API: `GET`/`POST /admin/v1/tenants/{id}/credentials`,
  `GET`/`PUT`/`DELETE …/credentials/{cred}` (with `?verify=true`, a cheap
  authenticated call to the provider before storing), and
  `POST /admin/v1/credentials/rewrap` (moves every credential to the
  KMS's active key, idempotent, paged). Keys are never returned or logged,
  only a four-character hint.
- Accounting: usage events and the ledger (migration 0007,
  `usage_events.credential`) record who paid, `operator` or the credential
  as `<tenant>/<id>` (`<tenant>/config:<provider>` for a configuration
  credential), with another payer's share of a request's overhead in a
  separate overhead-only row (`usage_events.overhead_only`, carrying the
  request's status, cache status and category); shadow and judge cost is
  always the operator's (on the request's row, or its operator
  overhead-only row when a tenant's key paid); usage reports
  take `group_by=credential`; explain shows each candidate's
  `credential` (`operator` or `tenant`) and the BYOK exclusions
  (`byok_required`, `credential_unavailable`, `credential_rejected`,
  `credential_rate_limited`). Budgets count the cost either way.
- Shadow sampling and the judge skip `required` tenants (they use the
  operator's keys).
- Metrics: `switchyard_kms_requests_total`, `_kms_request_duration_seconds`,
  `_credential_resolutions_total`, `_credential_cache_entries`,
  `_credential_ineligible_total`, `_credential_attempts_total`.

### Tenant-scoped admin tokens (P16)

- `POST /admin/v1/tenants/{id}/admin-tokens` (operator only) creates a
  `sya_…` token, returned once and stored hashed with a hint and an
  optional expiry; `GET …/admin-tokens` and
  `DELETE …/admin-tokens/{tok}` list and revoke (a tenant token may too,
  for its own tenant). Synced like keys: revocation and expiry apply on
  every replica within the sync interval.
- Default-deny authorization: a tenant token reaches only its own tenant's
  keys (without tags, policy or rate limit), credentials, tokens, usage
  report and cache purge; every operator route answers 403
  `forbidden_scope`; another tenant's objects 404. Audit lines carry the
  `actor` (`operator` or the token id).
- The log scrubber also matches `sya_` tokens, Vault tokens and Google
  access tokens.

## v0.8.0 (2026-12-01)

Cuts tail latency: hedged requests, and streaming requests coalesced like
non-streaming ones.

### Hedged requests (P15)

- New per-policy block `hedging` (`enabled`, `delay`: `auto` or a
  duration, `min_delay`, `max_extra_cost_ratio`, `budget_ratio`), off by
  default; a governance rule's `set.hedging` replaces it (quality rules
  may not set it). Validated, documented in docs/configuration.md, and
  shown commented in the example config. Hedging enabled with
  `routing.fallback.max_deployments: 1` is warned about.
- A request's first attempt (chat, legacy completions, Responses) races a
  hedge on the next plan entry, preferring another provider, once it has
  not reached its commit point after the delay: the first to answer
  serves, the other is canceled, its slot and breaker admission released
  as neutral. `delay: auto` is the primary deployment's p95 time to first
  token over its last 256 answers (streams and non-streaming answers
  apart), the catalog hint until 20 are measured. Gates: `budget_ratio`
  per deployment, the cost ratio, the candidate's breaker and
  `max_concurrency`, and the request's budgets, which reserve the hedge's
  estimate on top of the primary's. Keep-alives end the race (a hedge is
  not started when a keep-alive is due before its delay).
- Accounting: a canceled loser that reached its upstream is charged its
  estimated input as overhead. Migration 0006 adds `hedge`,
  `hedge_delay_ms` and `hedge_overhead_cost_usd` to `usage_events`.
- Observability: `X-Switchyard-Hedge: primary|hedge`; access-log fields
  `hedge` and `hedge_delay_ms`, the hedge marked in `attempt_chain`
  (`deployment:outcome:hedge`); one `upstream.attempt` span per lane with
  `switchyard.hedge`; metrics `switchyard_hedges_total{deployment,outcome}`
  and `switchyard_hedge_delay_seconds{deployment}`; the explanation's
  `hedging` (primary, delay and its source, candidate); and in
  `/admin/v1/providers` each deployment's `latency.stream_ttft_p95_ms`,
  `latency.response_ttft_p95_ms` and `hedges`.
- Never hedged: requests with a hosted or server-side tool (any tool but
  a `function` tool, or chat's `web_search_options`), counted
  `skipped_tools`, since a second attempt could run the tool twice.
- An explicit `budget_ratio: 0` or `max_extra_cost_ratio: 0` is refused
  (set `enabled: false`); `min_delay: 0s` means no floor. A fixed `delay`
  at or above `routing.request_timeout` or every provider's `first_token`
  timeout is warned about. Non-streaming requests use the catalog hint's
  `ttft_ms` plus the expected output at `tokens_per_sec` until 20 answers
  are measured.
- A canceled loser whose upstream reported usage is charged it exactly; a
  request neither lane served is settled without the reservation of a
  hedge that never reached its upstream.
- A request whose policy does not hedge takes the executor's sequential
  path as before, with the same allocations.

### Streaming coalescing (P15)

- Identical concurrent streaming misses with an exact key (and the same
  `include_usage`) share one upstream stream: followers replay the
  leader's events from the start, then follow it live, byte for byte.
  The shared buffer is bounded by `cache.max_entry_bytes`: a follower
  that has not started when it overflows makes its own call, one that
  falls behind ends with an error event (`coalesced_stream_interrupted`).
  Followers get `X-Switchyard-Cache: coalesced`, 0 attempts and the
  route reason `cache_coalesced`, and are accounted like hits
  (`cache_status` `coalesced`, cost 0, counted in `cache_hit_rate`).
- The key includes the whole `stream_options` object as sent. A stream
  whose route a budget downgraded is not shared, and nobody joins a
  stream once it is marked content-filtered.
- Any request may lead a shared stream, and its deadline caps it; a
  request follows only when that costs it at most a tenth of its own
  timeout (else it makes its own call, counted `deadline`), so clients
  that set their own timeout still share. When the leading request's
  client goes away while others follow, it hands the stream over: the
  flight is sealed, the upstream stream goes on for them until it ends,
  the last of them leaves or the cap passes, and the leading request pays
  for all of it, once. Followers cut at the cap get the timeout error
  event, logged `timeout`.
- New metric `switchyard_cache_coalesced_streams_total{outcome}`;
  `switchyard_cache_coalesce_waiting` counts stream followers too. A
  cacheable stream nobody follows costs two more allocations than before
  with an adapter that does not watch its context, and about 20 more
  (about 3 %) through the HTTP adapters, which make the leader's context
  build its standard-library deadline context and watch its parent; no
  goroutine is added.

## v0.7.0 (2026-11-30)

Adds a dynamic control plane: tenants and API keys issued, changed,
rotated and revoked at runtime through the admin API, stored in the
ledger's Postgres and synced to every replica within about a second.

### Dynamic control plane (P14)

- New config section `control_plane` (`enabled`, `poll_interval`,
  `max_staleness`). `enabled` requires `storage.ledger.driver: postgres`
  and a restart to change; the other two are reloadable.
- Migration 0005 adds `cp_tenants`, `cp_keys` and the `cp_version`
  sequence to the ledger's database, in the same `schema_migrations`
  history.
- New admin endpoints (docs/admin-api.md): `GET`/`POST /admin/v1/tenants`,
  `GET`/`PATCH`/`DELETE /admin/v1/tenants/{id}`,
  `GET`/`POST /admin/v1/tenants/{id}/keys`,
  `GET`/`PATCH`/`DELETE /admin/v1/keys/{id}` and
  `POST /admin/v1/keys/{id}/rotate`. Strict JSON bodies, cursor
  pagination, `ETag` and `If-Match`, the OpenAI-shaped error envelope, and
  an audit line for every write. The listings include the config's
  tenants and keys as `"source": "config"`, read only (writes get 409
  `read_only_source`); with the control plane off they still work, and
  writes answer 404 `control_plane_disabled`.
- Database tenants have the config tenant's fields (policy, rate limit,
  budgets) and the same validation; keys have tags, a policy, a rate limit
  and an optional expiry. Keys are generated server side (the plaintext is
  returned once; only the SHA-256 and a last-four hint are stored) or
  created from a hash. Rotation copies the key's settings and gives the
  old key an optional grace period; deleting a tenant revokes its keys.
- Every write bumps a global version under an advisory lock and sends a
  Postgres NOTIFY; each replica applies the changed rows on its LISTEN
  connection and polls every `poll_interval` as a safety net. The
  replica that served a write answers once it has applied it.
- Authentication now runs against an immutable directory that merges the
  config's tenants and keys with the database's, outside the gateway's
  snapshot, so control-plane changes never rebuild the adapters. A request
  keeps the tenant and key settings it authenticated with: in-flight
  requests finish after a revocation or a reload, and new ones are refused
  at once. A request whose policy a reload removed is still refused with
  401.
- IDs and hashes are unique across sources; a reload that adds a colliding
  id or hash, or removes a policy or soft profile a database entry names,
  makes that entry skipped (fail closed), logged and counted.
- When Postgres is unreachable a replica keeps its last directory; with
  `max_staleness` set (at least 1s and 3 × `poll_interval`), database keys
  are refused once the last successful sync started longer ago than that,
  with 503 `control_plane_stale` and `Retry-After: 1`. Such refusals, and
  expired keys (401), do not count as failed authentications, so config
  keys keep working from the same address.
- A replica reloads every tenant and key every 5 minutes, and at once when
  the database's version goes back (a restore or a failover), replacing
  what it holds (`trigger="full"` and `"regression"`).
- Write responses carry `X-Switchyard-Applied: true|false`: whether a sync
  that started after the write had succeeded on the replica that served it
  before answering.
- A replica refuses to sync from a database whose installation id
  (`cp_meta`, written once by migration 0005) differs from the one it
  started with (`result="wrong_installation"`, ERROR log), and its admin
  writes answer 503 `control_plane_unavailable` meanwhile (and before the
  first load); new read-only `GET /admin/v1/control-plane` shows the id
  and whether writes are accepted. The control plane needs PostgreSQL 13
  or later.
- A key's own expiry (`expires_at`) and a rotation's grace end
  (`grace_until`) are separate: the key stops at the earlier, a retried
  rotation keeps the own expiry for the new key, and a grace end never
  grows. `expires_at` must be between 1970-01-01 and 9999-12-31.
- Rotation copies the key's settings inside its write, does not pass on a
  grace-period expiry, and refuses revoked or expired keys (409
  `key_inactive`). A colliding id addresses the config's entry; the
  database's is reached with `?source=database`. Listings page in byte
  order (`COLLATE "C"` ids).
- **Admin API hardening (every `/admin/v1/*` route):** a request carrying
  `Origin`, or a `Sec-Fetch-Site` other than `none` or `same-origin`, gets
  403 `cross_site_request`, and a request with a body that is not
  `Content-Type: application/json` gets 415 `unsupported_media_type`, both
  audited; on a loopback admin listener, a `Host` other than a loopback
  name gets 403 `invalid_host` (DNS rebinding). The header checks run
  before the admin token's; the media-type check runs after it, so a
  client without the token gets 401 with nothing read. This stops a web page from reaching a loopback admin
  listener without a token. Scripts that POST to the admin API (cache purge, say)
  must send `Content-Type: application/json`.
- `switchyard_budget_utilization_ratio` still covers the config's budgets
  only; the database's are enforced all the same (their spend is in the
  usage report).
- New metrics: `switchyard_control_plane_version`,
  `switchyard_control_plane_syncs_total{trigger,result}`,
  `switchyard_control_plane_last_sync_timestamp_seconds`,
  `switchyard_control_plane_principals{source,kind}`,
  `switchyard_control_plane_skipped_total{reason}` and
  `switchyard_control_plane_stale_rejections_total`. `/readyz` gains a
  `control_plane` check until the first full load.

## v0.6.0 (2026-11-29)

Adds OpenAI's Responses API (`POST /v1/responses`), stateless, on every
provider: natively on OpenAI deployments, which keeps reasoning items and
lets GPT-6 call tools, and through the chat pipeline elsewhere.

### Responses API (P13)

- New endpoint `POST /v1/responses`, OpenAI's Responses API (the one its
  Agents SDK uses), served statelessly on every provider. The request is
  routed as its chat translation, so capabilities, policies, the assessor,
  budgets, fallback, retries and prompt-cache affinity apply as for chat
  completions; there is no response cache for it yet.
- Each attempt takes one of two paths, and a fallback may mix them.
  Natively, an OpenAI-wire deployment with the new `responses` capability
  gets the client's body as is, with `model` replaced and `store` forced
  to `false`, and its JSON or named-event stream is passed through; usage
  is read from `input_tokens` and `output_tokens`. Every other deployment
  is served through the chat shim (`X-Switchyard-Shim: chat`): input items,
  function tools, `tool_choice`, `text.format`, reasoning effort and limits
  are translated to chat, and the answer comes back as a Responses object
  or the documented event stream (`response.created` …
  `response.completed`, no `[DONE]`; `response.failed` when the stream
  breaks). DESIGN §5.1 has the mapping tables.
- Stateless: `previous_response_id`, `conversation`, `item_reference` input
  items, `background: true` and reusable `prompt`s get 400
  `unsupported_parameter` naming the parameter, and `GET`/`DELETE
  /v1/responses/{id}`, `input_items`, `cancel` and `input_tokens` get 404
  `unsupported_endpoint` (behind authentication like every `/v1` route).
  Built-in tools, `custom` and `namespace` tools, `input_file`, images by
  `file_id`, `truncation: auto`, `tool_choice` `allowed_tools` and other
  `include` values have no chat equivalent: such a request is planned on
  native deployments only, and gets 400 `unsupported_parameter` when there
  is none.
- **Shipped catalog:** the GPT-6 models (Luna, Sol, Astra) list the new
  `responses` capability, in `configs/catalog/models.yaml` and the Helm
  chart's copy. The capability includes the Responses API's function
  tools: on `/v1/responses` a native deployment counts as having `tools`,
  `parallel_tools` and `forced_tools` (a per-endpoint capability view in
  the router, noted in the routing explanation), so GPT-6 serves
  function-calling Responses requests while chat completions with tools
  still never reach it. Other capabilities stay as listed.
- The usage event, the access-log line and the metrics carry the endpoint
  `/v1/responses`, and a Responses request costs what its chat equivalent
  costs. No migration is needed.
- The explain endpoint and `switchyard route explain` take Responses bodies
  (with `input` and no `messages`) and explain them as `/v1/responses`
  routes them. Routing estimates a Responses request at least as what a
  native deployment is sent (replayed encrypted reasoning excluded,
  `input_file` data counted), and image parts require `vision`. Client
  `cache_control` markers reach Claude through the shim and are removed
  from native bodies, as on chat. A native upstream's `error` event is
  relayed, scrubbed.
- The SSE writer and the gateway's exchange gain named events; the
  fake upstream serves `/v1/responses` (JSON and named-event streams).

## v0.5.0 (2026-11-29)

Makes routing prompt-cache-aware, so long system prompts, tool definitions
and multi-turn conversations stop paying full price for input a provider
already holds, and forwards or places Claude's cache breakpoints.

### Prompt caching (P12)

- Routing is prompt-cache-aware. After a served response the gateway
  records, under a tenant-scoped hash chain of the tools, system messages
  and each message (only hashes, deployment ids, token counts and times,
  never content), which deployment served the prompt and the tokens its
  provider reported as cached or written. The next turn's estimate prices
  up to that many input tokens at that deployment's `cached_input`, so a
  conversation stays where its cache is exactly when staying is cheaper.
  The hash chain follows the prefix as Anthropic renders it (tools,
  `tool_choice`, `response_format` and every system message first);
  entries are recorded only where the provider can serve them (on Claude
  and `forward_cache_control` hosts, where a breakpoint sent ends the
  prefix or a message), and a discount is estimated only when the request
  can read it (there, through a breakpoint within Anthropic's 20-block
  lookback).
  The store is in memory per replica, or the state Redis with
  `storage.mode: redis`; a failure is a miss. New route reason
  `prefix_affinity`; the explanation gains `prompt_cache` and per-candidate
  `est_cached_tokens`.
- **Behavior change:** affinity is on by default
  (`policies[].prompt_cache.affinity: true`). It only uses tokens a
  provider reported, so it changes nothing where nothing is cached.
- New provider option `forward_cache_control` (type `openai` only): forward
  client `cache_control` markers to an OpenAI-compatible host that takes
  them instead of removing them. Such a deployment is treated as a Claude cache
  everywhere (written-at-breakpoints pricing, discount and records), with
  client markers only.
- The router's remaining-budget filter now uses budget admission's
  pessimistic estimate (no cached discount, input at the cache-write
  price where breakpoints go, admission's own output estimate),
  so a deployment it keeps is never refused for budget; a cheaper one that
  fits serves instead of a 429.
- **Behavior change:** client `cache_control` markers on content parts,
  system parts, tools (on the tool or its function) and tool results are
  now forwarded to Claude (they were dropped), and removed for OpenAI-wire
  upstreams (they were forwarded; an OpenAI-compatible host that accepts
  them, such as a proxy to Claude, no longer gets them). The gemini
  adapter ignores them as before.
- `policies[].prompt_cache.breakpoints: auto` places two block-level
  markers on Anthropic requests without markers of their own: after the
  tools and system prompt, and on the last block; `ttl: 1h` gives them the
  1-hour lifetime. Off by default. **Behavior change:** the shipped
  configs (example, compose and Helm) turn it on in their default policy.
- 1-hour cache writes have their own price, `cache_write_1h` (2× input on
  Anthropic; set in the shipped catalog for the Claude models), and token
  class: `usage.prompt_tokens_details.cache_write_1h_tokens` (within
  `cache_write_tokens`), `switchyard_tokens_total{class="cache_write_1h"}`,
  the ledger column `cache_write_1h_tokens` (Postgres migration 0004) and
  `tokens.cache_write_1h` in reports. Validation warns about a policy with
  1-hour automatic markers on an Anthropic deployment without the price.
- Automatic breakpoints apply only to Anthropic deployments with the
  `prompt_caching` capability; client markers go to every Anthropic
  deployment and are priced as writes there. Budget admission prices the input of a
  request with breakpoints at the cache-write price, so it never
  undershoots.
- Privacy: the gateway's affinity entries are tenant-scoped and hold no
  content, but a provider's cache is shared by everything sent with one
  credential, so `cached_tokens` can show a tenant that another sent the
  same prefix (as OpenAI's and Gemini's implicit caching already could).
  Tenants that must not learn of each other need separate provider
  credentials.
- New top-level `prompt_cache` block (restart-only): `affinity_ttl` (5m),
  `lookback` (8), `lookup_timeout` (20ms), `max_entries` (100000).
- New metrics `switchyard_prompt_cache_affinity_total{result}` (with
  `skipped` while the Redis store's circuit is open after failures),
  `switchyard_prompt_cache_records_total{result}`,
  `switchyard_prompt_cache_lookup_seconds` and
  `switchyard_prompt_cache_breakpoints_total{provider,source}`; the request
  line gains `cached_tokens`, `cache_write_tokens`, `prompt_cache` and
  `prompt_cache_tokens`.
- The fakes simulate provider caches when asked: `fakeanthropic`
  (`Options.Cache`: breakpoints, the 20-block lookback, lifetimes, the
  4-marker limit) and `fakeupstream` (`Options.Cache`: automatic prefix
  caching).

### Configuration

- Validation warns when a provider's `timeouts.total` is longer than
  `routing.request_timeout`, which ends the request first, and when its
  `first_token` or `idle` is longer than its `total`.

## v0.4.0 (2026-11-26)

Adds a native Gemini adapter and makes it the default for the shipped
`google` provider, with thought signatures kept across multi-turn tool
calls.

### Providers (P11)

- New provider type `gemini`: Google's native Gemini API
  (`{base_url}/models/{model}:generateContent` and
  `:streamGenerateContent?alt=sse`, `base_url`
  `https://generativelanguage.googleapis.com/v1beta`), with the key only in
  the `x-goog-api-key` header. It reports cached tokens
  (`cached_tokens`, priced at `cached_input`) and thinking tokens
  (`reasoning_tokens`, priced once as output), supports forced and named
  `tool_choice`, `json_object` and `json_schema`, maps `reasoning_effort`
  to `thinkingLevel`, and sends `store: false` on every request.
- Multi-turn tool calls keep Gemini 3 and 4's thought signatures with no
  state in the gateway: the signature travels inside the tool-call id
  (`gm1_…`, only `[A-Za-z0-9_-]`), which clients send back unchanged. Ids
  from other providers or models get Google's skip value. The ids are
  long (about 4/3 of the signature), so the `openai` adapter now shortens
  tool-call ids over OpenAI's 40-character limit, and the `anthropic`
  adapter ids over 64 characters, to a 37-character hash (same in the call
  and its result), and a conversation can move from Gemini to OpenAI or
  Claude. Requests without such ids are forwarded as before.
- Traces name Gemini's provider `gcp.gemini` (`gen_ai.system`,
  `gen_ai.provider.name`), the OpenTelemetry GenAI value.
- A non-streaming request whose output limit is above 32,768 tokens (its
  `max_tokens`, else the catalog's `max_output_tokens`) is served by
  streaming internally, so Gemini 4 Carbon's full 65,536 works without
  streaming on the client, even when the client sets no limit.
- `MALFORMED_FUNCTION_CALL` and `MALFORMED_RESPONSE` fall back to another
  deployment without a retry and without counting toward the breaker or
  the error-rate alert: they depend on the request. Google billed them, so
  the attempt is charged its exact usage (in the usage event's overhead,
  the budgets and `switchyard_cost_usd_total` for that deployment) on top
  of the deployment that then serves the request. A failed upstream answer
  that was billed now carries its usage (`providers.Error.Billed`,
  `BilledUsage`), which shadow sampling, the judge, `switchyard eval` and
  the semantic cache's embedder also charge.
- `temperature` and `top_p` are removed for Gemini, as for every
  deployment without `sampling`, and the request is served; `n` > 1,
  logprobs, seed and penalties exclude Gemini deployments (or are removed
  with `drop_unsupported_params`). Requests the native API cannot express
  (an https image URL, a trailing assistant message) are never sent: they
  go to another deployment, or get a 400 naming the reason.
  `reasoning_effort` maps to the nearest level every current model
  accepts (`minimal` to low, `xhigh` to high). Google's errors map to the usual kinds: 429, 5xx and 503 retry
  and fall back; 400 and 403 do not; an invalid key is an auth failure;
  a blocked prompt is `finish_reason: content_filter`.
- Catalog: the Gemini models' capabilities are rechecked for the native
  API and now also list `parallel_tools`, `forced_tools`, `json_mode` and
  `prompt_caching`. Prices are unchanged.
- Behaviour change: the example config, the compose stack
  (`deploy/config/switchyard.yaml`) and the Helm chart's bundled config
  now define the `google` provider as `type: gemini` with the native
  `base_url`, with `first_token: 2m` (Gemini 4 thinks before its first
  token) and `total: 10m`, the default `routing.request_timeout`, which caps
  every call. Google advises at least 15 minutes for long Gemini 4 Carbon
  output: raise both if you serve it. On upgrade, compose and Helm
  users with the bundled config talk to the native API with the same
  `GEMINI_API_KEY`; tool-call ids from Gemini change format, so a
  conversation started before the upgrade continues with the skip value on
  its old calls. A config of your own keeps working: `type: openai` with
  `https://generativelanguage.googleapis.com/v1beta/openai` still validates
  and serves, but the shipped catalog now claims capabilities that endpoint
  lacks; give those deployments
  `capabilities: [streaming, stream_usage, tools, vision, json_schema]`
  (configs/catalog/README.md).
- `make record-fixtures` also records Gemini fixtures (needs
  `GEMINI_API_KEY`), and `make smoke` has a live Gemini test with a
  two-turn tool call (`TestSmokeGemini`, skipped without the key). Runbook:
  "Gemini tool calls rejected: missing thought signature".

## v0.3.0 (2026-11-23)

Adds dated catalog prices, so that Google's announced Gemini price changes
(2026-12-01 and 2027-01-01) take effect on time in a running gateway.

### Catalog (P10)

- Dated price changes: `pricing.changes` lists a deployment's announced
  price changes, each from a date (00:00 UTC) or an RFC 3339 timestamp,
  inheriting the prices it does not give. The gateway puts each change in
  force at its time, without a reload or a restart: costs,
  budgets and routing switch together. New metrics
  `switchyard_catalog_price_switches_total{result}` and
  `switchyard_catalog_next_price_change_timestamp_seconds`, and the alert
  `SwitchyardCatalogPriceSwitchFailed` (runbook: "Catalog price change
  failed"). The shadow judge and the semantic cache's embedder charge at
  their deployment's prices in force too.
- Behaviour change: an unpinned `evaluation.judge.model` or
  `semantic_cache.embedding_model` whose cheapest deployment a policy
  refuses now uses the cheapest deployment the policies permit (possibly a
  pricier provider) instead of failing validation; pin `model@provider` to
  choose one. `switchyard eval`'s default judge makes the same choice as
  shadow sampling.
- `switchyard catalog lint` notes each deployment's next price change and
  any change already in force (to fold into the base prices); neither
  fails it.
- The shipped catalog has Google's announced changes: `gemini-4-carbon`
  from 2026-12-01 (4.00 / 20.00 / 0.20) and `gemini-3.8-flash` from
  2027-01-01 (1.50 / 7.50 / 0.15).

## v0.2.0 (2026-11-21)

Adds a Helm chart for running Switchyard on Kubernetes. The gateway itself
is unchanged from v0.1.0.

### Kubernetes (P9)

- A Helm chart, `deploy/helm/switchyard`, for the high-availability tier:
  3 replicas by default, Redis and Postgres you already run, secrets from a
  Secret only, pods that pass Pod Security "restricted", a NetworkPolicy on
  by default, a PodDisruptionBudget, optional autoscaling, ServiceMonitor
  and PrometheusRule, and a `helm test` hook. See
  [docs/kubernetes.md](docs/kubernetes.md).
- A config, catalog or Secret change rolls the pods; the grace period is
  derived from the shutdown settings.
- `make helm-lint`, `make helm-test` (a kind cluster) and
  `make helm-package`; CI runs them, and releases attach the packaged chart.

### Build

- The Dockerfiles pin their BuildKit frontend (`docker/dockerfile:1.29.0`)
  by digest.

## v0.1.0 (2026-11-19)

The first release: a cost-aware, OpenAI-compatible LLM gateway you can run
in production and self-host (milestone M4 of [docs/PLAN.md](docs/PLAN.md)).
It was built in phases; each phase's acceptance criteria and outcome are in
the plan.

### Foundations (P0)

- One static binary, `switchyard`, with `serve`, `config validate`,
  `catalog lint`, `route explain`, `keys generate`, `eval`, `healthcheck`
  and `version`.
- Strict YAML configuration: unknown keys rejected, every error reported
  with its file, line and path, `${VAR}`, `${VAR:-default}` and
  `${file:…}` references, includes, and secrets that never appear in
  errors, logs or CLI output.
- JSON logs through a redacting handler, Prometheus metrics on a separate
  admin listener, `/healthz` and `/readyz`, graceful shutdown.
- A distroless image that runs as UID 65532.

### OpenAI-compatible proxy (P1)

- `POST /v1/chat/completions`, JSON and streaming, and `GET /v1/models`,
  behind gateway API keys (`sy_…`, stored only as SHA-256 hashes).
- The OpenAI SDK conformance suite passes through the gateway as it does
  against the upstream directly.
- Body, header and slow-client limits; one access-log line per request.

### Catalog and providers (P2)

- A model catalog with prices, capabilities, context windows, quality
  priors and aliases; 11 curated models across OpenAI, Anthropic, Gemini's
  OpenAI-compatible endpoint and Together, prices checked on 2026-11-11.
- The Anthropic adapter, translating requests, responses, streams, tool
  calls, errors and usage.
- A request is only ever sent to a deployment that can honor it;
  `model@provider` pins a provider.
- `POST /v1/completions` (natively or through the chat shim) and
  `POST /v1/embeddings`, which never changes model.

### Reliability (P3)

- An error taxonomy, retries with full-jitter backoff within a
  per-deployment retry budget, fallback plans that prefer provider
  diversity, circuit breakers, rate-limit cooldowns and per-provider
  concurrency limits, all within the request's deadline.
- A stream commits only at its first upstream event, so failures before it
  are retried; refusals are never shopped around.

### Cost accounting, ledger and budgets (P4)

- An exact cost for every request, from decimal prices, in
  `X-Switchyard-Cost-Usd` and a usage ledger in memory or Postgres, with
  tenant and admin usage reports.
- Daily and monthly budgets per tenant and key, in memory or Redis,
  admitted before the call and settled after it; `budgets.fail_mode`.
- A Postgres outage loses no requests and, within the queue, no events.

### Cost-aware routing and policies (P5)

- `model: "auto"` and `auto:<profile>`: the cheapest model whose estimated
  quality for the request clears the profile's bar, with an explanation of
  every decision (`/switchyard/v1/route/explain`, `switchyard route
  explain`) and savings measured against a baseline model.
- Policies with governance and quality rules, header tightening, budget
  soft-profile downgrades and an observe mode.

### Exact and semantic caching (P6)

- A per-policy exact response cache and an opt-in semantic cache, scoped to
  the tenant, key or user, purgeable per tenant, in memory or Redis, and
  failing open. Stream hits are replayed; identical concurrent misses
  share one upstream call.

### Production hardening (P7)

- **Rate limits:** per-key request rates (GCRA) and concurrent-stream caps,
  shared by every replica through the state Redis or kept in memory, with
  `rate_limits.fail_mode`; failed authentications, of API keys and admin
  tokens, limited per client address.
- **Tracing:** OpenTelemetry over OTLP/HTTP protobuf with W3C propagation,
  a span per pipeline step and GenAI attributes, never content; trace IDs
  in every log line.
- **Hot reload** on SIGHUP or `POST /admin/v1/reload`: validated, atomic,
  in-flight requests untouched, restart-only fields reported; a key or
  tenant a reload removes is never served, not even by a request that
  authenticated just before it.
- **Admin hardening:** an admin token of at least 32 characters, required
  off loopback; audit lines for reloads and cache purges, never dropped
  for a full log queue; `/healthz` and `/readyz` on the plain-HTTP admin
  listener too, for healthchecks behind TLS; TLS for the public listener.
- **Logs off the hot path:** a bounded asynchronous log writer.
- **Operations kit:** a compose stack (gateway, two Redis instances,
  Postgres, optional Prometheus, Grafana, Jaeger and TEI), alert rules with
  unit tests, a Grafana dashboard, a read-only, non-root image with a
  built-in healthcheck, a quickstart, a generated configuration reference
  and a runbook.
- **Load:** a 1,000 req/s overhead SLO bench and a soak test at that
  target load, both with rate limits and full tracing on
  ([test/load/RESULTS.md](test/load/RESULTS.md)).
- **Release:** GoReleaser archives for linux and darwin on amd64 and
  arm64, checksums, CycloneDX SBOMs and multi-arch images; actions pinned
  by commit and base images by digest.

### Quality feedback loop (P8)

- `switchyard eval run`, `fit`, `report` and `fit-weights`: measure quality
  priors on your own prompts with a pairwise LLM judge, under a cost cap,
  and write them as `quality_overrides`.
- Shadow sampling of live traffic under a daily budget, client feedback
  (`POST /switchyard/v1/feedback`), and verified savings in the usage
  reports.

### Known limitations

- No live provider check has run yet: the smoke test, fixture recording,
  a live judge-quality check and `make semantic-eval` need provider keys.
- The semantic cache and the shadow runner keep the provider adapters they
  started with until a restart; a deployment removed by a reload stays
  listed in `/admin/v1/providers`.
- Failed-authentication limits are per replica.
