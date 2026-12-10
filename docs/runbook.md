# Runbook

What to do when something goes wrong with a Switchyard deployment. Each
section gives the **symptom**, the **signal** (the metric, alert or log
line that shows it), the **impact** on clients, and **what to do**. The
alert rules are in [deploy/prometheus/alerts.yml](../deploy/prometheus/alerts.yml)
and link here; the panels named below are on the Switchyard Grafana
dashboard ([deploy/grafana/dashboards/switchyard.json](../deploy/grafana/dashboards/switchyard.json)).

The design rule behind every degraded mode (DESIGN §14.7): **optimizations
fail open** (caches, tracing) and **money and security fail closed** (auth,
hard budgets with `budgets.fail_mode: closed`, per-request cost caps). Rate
limits follow `rate_limits.fail_mode`, open by default.

Commands below assume the compose stack (`cd deploy`) and the admin token in
`$SWITCHYARD_ADMIN_TOKEN` (`. ./.env` loads it). Useful everywhere:

```sh
curl -s -H "Authorization: Bearer $SWITCHYARD_ADMIN_TOKEN" 127.0.0.1:9090/admin/v1/providers | jq .  # breakers, cooldowns, in-flight, budget store
curl -s localhost:8080/readyz                                    # readiness and the config version
docker compose logs --no-log-prefix --since 15m gateway | jq -c 'select(.level != "INFO")'
```

`--no-log-prefix` matters: without it compose prefixes every line with
`gateway-1  | ` and `jq` cannot parse it.

**Recreating the gateway.** A container's environment is fixed when it is
created, so a change to `.env` needs `docker compose up -d
--force-recreate gateway`, as several steps below say. If you started the
stack with the observability overlay (`--env-file .env --env-file
observability.env`, or `make compose-up PROFILES=observability`), pass
the same `--env-file` flags and `--profile observability` to every such
command, or the recreated gateway loses the overlay and tracing goes off:

```sh
docker compose --profile observability --env-file .env --env-file observability.env up -d --force-recreate gateway
```

Or set `SWITCHYARD_TRACING_ENABLED=true` in `.env` once, and the plain
commands keep it.

Logs are JSON. Every request line carries `request_id` and, when a trace
context exists, `trace_id`; search Jaeger by it. Logs never contain
prompts, responses, API keys, the admin token, DSNs or Redis passwords.

## Contents

- Dependencies: [Cache Redis down](#cache-redis-down) ·
  [State Redis down (budgets and rate limits)](#state-redis-down-budgets-and-rate-limits) ·
  [Postgres down](#postgres-down) ·
  [Control plane not syncing](#control-plane-not-syncing) ·
  [KMS unavailable](#kms-unavailable) ·
  [Embedding deployment down](#embedding-deployment-down)
- Providers: [Provider outage and open breakers](#provider-outage-and-open-breakers) ·
  [Hedging: tuning and alerts](#hedging-tuning-and-alerts) ·
  [Every candidate failing: 503 no_healthy_upstream](#every-candidate-failing-503-no_healthy_upstream) ·
  [Provider key rejected](#provider-key-rejected) ·
  [Tenant key rejected](#tenant-key-rejected) ·
  [KEK rotation and rewrap](#kek-rotation-and-rewrap) ·
  [A tenant endpoint is down](#a-tenant-endpoint-is-down) ·
  [Egress denials](#egress-denials) ·
  [Opening a VPC range for tenant endpoints](#opening-a-vpc-range-for-tenant-endpoints) ·
  [Gemini tool calls rejected: missing thought signature](#gemini-tool-calls-rejected-missing-thought-signature)
- Money: [Budget exhausted](#budget-exhausted) ·
  [Usage events dropped](#usage-events-dropped) ·
  [Prompt cache hit rate low / affinity errors](#prompt-cache-hit-rate-low--affinity-errors)
- Policies: [Rolling out a policy change](#rolling-out-a-policy-change) ·
  [A policy skipped after a reload](#a-policy-skipped-after-a-reload)
- The gateway: [Config reload failed](#config-reload-failed) ·
  [Catalog price change failed](#catalog-price-change-failed) ·
  [Gateway overhead high](#gateway-overhead-high) ·
  [Log lines dropped](#log-lines-dropped) ·
  [Trace spans dropped](#trace-spans-dropped) ·
  [Gateway down](#gateway-down) ·
  [Clients rate-limited](#clients-rate-limited)
- Security: [A key leaked](#a-key-leaked)

## Cache Redis down

**Symptom.** Responses that used to be cache hits are slower and cost
money again; `X-Switchyard-Cache` says `miss` for repeated requests.

**Signal.** `SwitchyardCacheErrorRateHigh` (layer `exact` or `semantic`);
`switchyard_cache_lookups_total{result="error"}` and
`switchyard_cache_writes_total{result="error"}` rise; the gateway logs a
warning at most every 10 s per layer. "Cache hit rate" panel drops.
`/readyz` stays 200: the cache is never a readiness dependency.

**Impact.** None on correctness. Every failed or timed-out lookup
(`cache.lookup_timeout`, default 25 ms; semantic `semantic_cache.lookup_timeout`,
150 ms) is served as a miss, so requests go upstream: cost rises by your
hit rate, and latency by at most the lookup timeout. Cached content is not
lost unless Redis lost it (the cache instance has no persistence).

**What to do.**

1. `docker compose ps redis-cache` and `docker compose logs redis-cache`.
   Out of memory is not an outage (it evicts, `allkeys-lru`); a crash or a
   network problem is.
2. Restart it: `docker compose restart redis-cache`. The gateway
   reconnects by itself; the cache refills as requests miss.
3. If it is slow rather than down (lookups at the timeout), check its CPU
   and `maxmemory`, and the semantic index size.

## State Redis down (budgets and rate limits)

Also the answer for **the rate-limit store being down**: rate limits,
budgets and the tenants' cache namespace versions all live in
`redis-state`.

**Symptom.** With the default fail modes, nothing visible to clients:
requests are served. With `fail_mode: closed`, clients get `503
budget_unavailable` or `503 rate_limit_unavailable`.

**Signal.** `SwitchyardStateStoreErrors` (critical);
`switchyard_budget_store_errors_total` and
`switchyard_ratelimit_decisions_total{result="error"}` rise ("State store
errors" panel); `GET /admin/v1/providers` reports
`"budget_store": {"status": "unavailable", ...}`; warnings in the log.
With `budgets.fail_mode: closed`, `/readyz` fails its `budget_store` check.

**Impact.**

- `budgets.fail_mode: open` (default): requests are served **without
  budget checks**. Per-request cost caps (`max_cost_per_request_usd`)
  still apply. Spend during the outage is still recorded in the usage
  ledger, but it is not added to the Redis budget counters, so budgets
  under-count it.
- `rate_limits.fail_mode: open` (default): requests are served **without
  rate or concurrent-stream limits**.
- `closed` for either: those requests get 503 until Redis answers.
- A failing store is marked unavailable for a few seconds after each
  failure, so requests do not each wait for it; then one request probes it
  again.
- Cache namespaces use the last version each replica knew, so a cache
  purge made during the outage may not take effect until it ends.
- The per-IP auth-failure limit is unaffected: it is in each replica's
  memory, never in Redis.

**What to do.**

1. `docker compose ps redis-state`, `docker compose logs redis-state`. It
   runs with `noeviction`: if it is out of memory, writes fail instead of
   evicting. Raise `maxmemory` or the host's memory; do not switch it to
   an evicting policy (an evicted namespace version brings purged cache
   entries back, and an evicted budget counter resets a budget).
2. Restart it: `docker compose restart redis-state`. The append-only file
   brings budgets and limits back.
3. If an outage was long and budgets matter, compare the ledger's spend
   (`GET /admin/v1/usage?group_by=day`) with the budgets; the counters do
   not backfill.
4. If you cannot accept unenforced spend during an outage, set
   `budgets.fail_mode: closed` (and reload): availability for money.

## Postgres down

**Symptom.** None for clients. Usage reports (`/switchyard/v1/usage`,
`/admin/v1/usage`) fail or miss the latest requests.

**Signal.** `SwitchyardUsageLedgerWriteErrors`;
`switchyard_usage_write_errors_total` rises and `switchyard_usage_queue_depth`
grows ("Usage ledger" panel). If it lasts long enough to fill the queue,
`SwitchyardUsageEventsDropped` follows.

**Impact.** Requests are unaffected: usage events are queued in memory
(`storage.ledger.queue_size`, default 100,000 per replica) and written when
Postgres is back, retried with backoff and never stored twice. A restart
of the gateway while Postgres is down flushes what it can within the
shutdown's bound (see [Gateway down](#gateway-down)) and drops the rest
(counted). A gateway **starting**
while Postgres is down exits: the ledger applies its migrations at
startup.

**What to do.**

1. `docker compose ps postgres`, `docker compose logs postgres`; check
   disk space first (`df` on the volume host).
2. Restart it: `docker compose restart postgres`. Watch the queue depth
   drain to 0.
3. Estimate the headroom: queue size divided by your request rate is how
   long an outage can last before events drop (100,000 at 100 requests/s
   is about 16 minutes). Raise `storage.ledger.queue_size` (restart
   required) if that is too short; queued events cost memory.
4. Do not restart gateways while the queue is deep unless you must.

With `control_plane.enabled`, see also
[Control plane not syncing](#control-plane-not-syncing).

## Control plane not syncing

**Admin requests refused with 403 `invalid_host`.** A loopback admin
listener accepts only `Host: localhost`, `127.0.0.1` or `[::1]` (DNS-rebinding
protection). Reach it through a port-forward to localhost (`ssh -L
9090:127.0.0.1:9090 host`, `kubectl port-forward`), not through a hostname or
a proxy that rewrites `Host`. A listener on other interfaces (with the admin
token) does not check `Host`.

**Symptom.** A tenant or key created, changed or revoked through the admin
API (docs/admin-api.md) does not take effect on some replicas; or, with
`control_plane.max_staleness` set, the control plane's keys get `503
control_plane_stale` (with `Retry-After: 1`) while the config's keys work.

**Signal.** `switchyard_control_plane_syncs_total{result="error"}` rises;
`time() - switchyard_control_plane_last_sync_timestamp_seconds` grows; a
WARN line `control plane: sync failed` when it starts (and INFO `sync
recovered` when it ends); `switchyard_control_plane_version` differs between
replicas; `switchyard_control_plane_stale_rejections_total` rises with
`max_staleness`. Entries skipped after a reload show in
`switchyard_control_plane_skipped_total{reason}` and with `"skipped"` in the
admin listings.

**Impact.** Each replica keeps serving its last directory: keys it knew keep
working, changes since then wait. With `max_staleness`, the control plane's
keys are refused once the last successful sync started longer ago than that;
those refusals are not counted as failed authentications, so clients sharing
an address with them are not locked out, and the config's keys keep working.
Admin writes fail with 503 `control_plane_unavailable` while Postgres is
down, and change nothing.

**What to do.**

1. Fix Postgres as in [Postgres down](#postgres-down); replicas catch up on
   their own within `control_plane.poll_interval` (default 5s), and their
   LISTEN connections reconnect.
2. If only some replicas lag while syncs succeed, notifications are being
   lost (a connection pooler in transaction mode drops LISTEN): changes
   still arrive within `poll_interval`. Point the DSN at Postgres directly,
   or lower `poll_interval`.
3. A skipped entry (`id_collision`, `hash_collision`, `dangling_policy`,
   `dangling_profile`) is the config winning after a reload: rename or
   delete the database entry, or restore the policy or profile it names.
4. A replica **starting** while Postgres is down exits, as the ledger
   does: the control plane's tenants and keys must be loaded before it is
   ready.

**After a restore or a failover.** Restoring the database from a backup, or
failing over to an asynchronous standby, can take its history back: rows
the replicas applied vanish, and new writes reuse versions they have seen.
Each replica notices when the database's version is below its own and
reloads everything at once (a WARN line `the database's version went back`,
`switchyard_control_plane_syncs_total{trigger="regression"}`), and every
replica also reloads everything every 5 minutes (`trigger="full"`), which
catches the case the version check cannot see (a standby whose sequence ran
ahead of the lost rows). So within 5 minutes at most, every replica matches
the database. Two consequences:

- A key the database lost (created after the backup, or in commits the
  standby never got) stops authenticating at the reload. It cannot be
  revoked, since it no longer exists; if its owner still needs it, create it
  again (from its hash, `{"hash":"sha256:…"}`, if you kept it, so the client
  needs no new key).
- A key **revoked** after the backup comes back to life with the restore:
  revoke it again. Review the audit lines (`action="key.revoke"`,
  `"tenant.delete"`) since the backup's time.

To converge at once rather than within 5 minutes, restart the gateways.

**A replica refuses the database (`wrong_installation`).** Every replica
remembers the installation id (`cp_meta`) of the database it loaded at
startup, and refuses to sync from one with another id: an ERROR line
`refusing to sync from another database`,
`switchyard_control_plane_syncs_total{result="wrong_installation"}`. It keeps
serving its last directory, which ages (and with `max_staleness` its
database keys start getting 503). This means its DSN or DNS now points at
another database: another environment's, or an empty one. If that is a
mistake, fix the DSN or DNS; the replica recovers on its next poll. If you
moved to a new database on purpose, restart the replicas: each loads the new
installation at startup. Meanwhile its admin writes answer `503
control_plane_unavailable` and change nothing (`GET /admin/v1/control-plane`:
`"writable": false`). `GET /admin/v1/control-plane` shows the id each
replica holds.

## KMS unavailable

**Symptom.** Tenants that bring their own key (`byok`) get
`503 credential_unavailable` ("cannot be decrypted right now") on some or
all of their providers, or, in `preferred` mode, are served by other
providers with the operator's key. Credential writes through the admin API
answer `503 credentials_unavailable` ("The KMS is unavailable").

**Signal.** `switchyard_kms_requests_total{result="error"|"timeout"}`
rising; `switchyard_credential_resolutions_total{result="failed"}` and
`{result="stale"}`; `switchyard_credential_ineligible_total{reason="credential_unavailable"}`;
WARN lines "a tenant credential cannot be used" (with `credential_id` and
the KMS's error: backend, operation and HTTP status, never a token).

**Impact.** Credentials a replica decrypted within the last
`control_plane.credentials.cache_ttl` (10 minutes) keep working, and for up
to one more TTL while the KMS fails (`stale`). An uncached credential —
a new one, one just replaced, a replica that just started — makes its
provider ineligible for its tenant: the gateway never falls back to the
operator's key for a tenant that expected to pay. Tenants without `byok`
and configuration tenants' credentials are unaffected; so is everything
else.

**What to do.** Check the KMS itself (Vault sealed or its token expired,
AWS credentials or STS, the GCE metadata server or the service account's
key, network policy). For Vault with `token_file`, make sure the agent
renews the file; the gateway reads it again every 30 seconds and after a
403. A static `vault.token` is **never renewed** by the gateway: a
non-periodic token expires (Vault's default max TTL is 32 days) and every
credential becomes unavailable; use a periodic token, or `token_file`
with a Vault agent. When the KMS refuses AWS temporary credentials as
expired or unknown, or answers 401 to a Cloud KMS token, the gateway drops
them and fetches new ones at once (one retry per call). A permission error
(`AccessDeniedException`, 403 `PERMISSION_DENIED`) is usually IAM or the
key policy, not the gateway: Cloud KMS keeps its token, and AWS with
temporary credentials (EKS web identity) assumes the role again at most
once a minute, then retries the call once. That is also how the gateway
recovers after IAM **Revoke active sessions** on its role (calls signed
with an older session get `AccessDeniedException`): within a minute, with
no restart. With static `AWS_ACCESS_KEY_ID` credentials, a denial is
returned as is: fix IAM, or rotate the keys and restart. With an AWS alias `key_id`
whose ARN does not name its account, the first unwrap after a restart
makes one Encrypt to learn the account. While the KMS fails, that shows
as unavailable, not as a retired key. The 503's message says
whether no KMS is configured, the credential is under a retired key (list
it in `previous_key_ids`, or rewrap), its ciphertext does not open, or the
KMS is unreachable. Failures are remembered for 10 seconds per credential, so recovery
shows within that once the KMS answers. If the outage will outlast the
cache, a tenant in `required` mode cannot be served: tell it, or switch it
to `preferred` (`PATCH /admin/v1/tenants/<id>` `{"byok":"preferred"}`)
only if it agrees to be served with your keys meanwhile.

## Embedding deployment down

**Symptom.** Near-duplicate requests stop being served from the semantic
cache; exact repeats still hit.

**Signal.** `switchyard_cache_lookups_total{layer="semantic",result="error"}`;
`SwitchyardCacheErrorRateHigh{layer="semantic"}`; upstream errors for the
embedding deployment (`text-embedding-3-small@openai`, or
`bge-small-en-v1.5@tei` with the tei profile) in
`switchyard_upstream_requests_total`.

**Impact.** The semantic cache is skipped (a miss), at most
`semantic_cache.lookup_timeout` (150 ms) added per eligible request while
lookups time out. Nothing else changes.

**What to do.** With TEI: `docker compose --profile tei ps tei` and its logs
(first start downloads the model; it is not ready until then). With a
provider: see [Provider outage and open breakers](#provider-outage-and-open-breakers).
To stop paying the timeout during a long outage, set
`SWITCHYARD_SEMANTIC_CACHE=false` and recreate the gateway, or disable
`cache.semantic` in the policy and reload.

## Provider outage and open breakers

**Symptom.** One provider is failing or slow. Clients mostly still get
answers, from other deployments, sometimes slower; `X-Switchyard-Route-Reason`
shows `fallback:<kind>` and `X-Switchyard-Attempts` is above 1.

**Signal.** `SwitchyardProviderErrorRateHigh` (more than 5 % of attempts
failing for 5 minutes; refusals, rate limits and 404s count only for the
operator's key, `credential="operator"`, since a tenant's own key being
refused, rate-limited or denied a model is that tenant's matter) and `SwitchyardCircuitBreakerOpen` (a breaker open
at least once every 3 minutes for 5 minutes: its probes keep failing; a
breaker that tripped and then got no traffic sits half-open, without
alerting, until a request probes it); "Upstream errors by provider", "Breaker states" and
"Fallbacks and retries" panels; `GET /admin/v1/providers` shows each
deployment's breaker state and next transition.

**Impact.** A deployment's breaker opens after 5 consecutive failures or a
50 % failure ratio over 20 requests in 30 s; the router then skips it and
uses the next cheapest eligible deployment, so cost can rise (routing
savings can go negative) and quality can differ. After 30 s it lets 3
probe requests through: one success closes it. 429s start a short
cooldown instead of counting toward the breaker. Requests pinned to that
provider (`model@provider`), or whose policy allows nothing else, fail.

**What to do.**

1. Check the provider's status page. Look at the outcome label: `timeout`
   and `transport` point at the network or the provider's capacity,
   `server_error` at the provider, `rate_limited` at your quota,
   `auth` at your key (see [Provider key rejected](#provider-key-rejected)),
   `not_found` at a model ID in the catalog the provider no longer serves.
2. Nothing needs to be done for routing: breakers close by themselves.
3. If the provider will be down for long, or is degrading quality, deny it
   for a while: add `"*@<provider>"` to the policy's `deny`, then reload.
   Remove it afterwards.
4. For `rate_limited`, raise your quota with the provider, or lower
   traffic to it with `max_concurrency` on the provider.

## Hedging: tuning and alerts

Hedged requests (DESIGN §14.9) are opt-in per policy (`hedging`). They
trade a few percent more upstream calls for a shorter tail; this section
is how to set them and what to watch.

**Signal.** `switchyard_hedges_total{deployment,outcome}` and
`switchyard_hedge_delay_seconds{deployment}`; the access log's `hedge`
and `hedge_delay_ms`; `X-Switchyard-Hedge` on responses; the ledger's
`hedge` and `hedge_overhead_cost_usd`; and `GET /admin/v1/providers`
(each deployment's `latency.stream_ttft_p95_ms`,
`latency.response_ttft_p95_ms` and `hedges.started`). Useful queries:

```promql
# The share of races (requests that could hedge) that started a hedge:
# about 5 % with delay auto, at most what budget_ratio allows.
sum by (deployment) (rate(switchyard_hedges_total{outcome="launched"}[15m]))
  / sum by (deployment) (rate(switchyard_hedge_delay_seconds_count[15m]))
# How often the hedge wins once started: near 0 means the delay is too short.
sum by (deployment) (rate(switchyard_hedges_total{outcome="won_hedge"}[1h]))
  / sum by (deployment) (rate(switchyard_hedges_total{outcome="launched"}[1h]))
# Why hedges did not start.
sum by (deployment, outcome) (rate(switchyard_hedges_total{outcome=~"skipped_.*"}[15m]))
```

**Tuning.**

1. **Start with `delay: auto`** and the defaults (`min_delay: 50ms`,
   `budget_ratio: 0.05`, `max_extra_cost_ratio: 1.0`). `auto` is the
   primary's p95 time to first token on each replica, so about 5 % of a
   healthy deployment's requests reach it, which `budget_ratio` matches.
   Give the catalog's deployments a `latency_hint` (`ttft_ms`, and
   `tokens_per_sec` for non-streaming requests), or the first 20 answers
   of each deployment after a start are not hedged
   (`skipped_no_estimate`).
2. **A low win rate** (the hedge seldom wins once started) means hedges
   are spent on requests the primary was about to answer: raise
   `min_delay`, or set a fixed `delay` above the p95. Non-streaming
   requests are timed to the whole answer, so a long generation looks
   slow: for JSON-heavy traffic set a fixed delay, or hedge only streams
   with a governance rule (`match: {stream: "true"}`, `set: {hedging: …}`).
3. **`skipped_budget`** high with a slow primary: hedging is capped as
   intended. Raise `budget_ratio` (to 0.1, say) only if the hedge target
   has the capacity, since every hedge is a full request to it; never go
   near 1 during an outage, when the breaker and fallback are the tools.
4. **`skipped_cost`**: the next deployment is pricier than the primary.
   Allow it with `max_extra_cost_ratio` (2.0 lets a hedge cost twice as
   much), or keep a same-price fallback in the plan.
5. **`skipped_spend`**: a blocking budget cannot hold the hedge's
   estimate as well as the primary's. Expected near a budget's limit.
6. **`skipped_keepalive`/`cut_keepalive`**: `routing.stream_keepalive` is
   shorter than the delay (or the race). A keep-alive commits the
   response, so it ends the race; keep the keep-alive interval well above
   the hedge delay.
7. **`skipped_tools`**: the request carries a hosted or server-side
   tool (anything but a `function` tool, or `web_search_options`), which a
   second attempt could run twice. Expected; nothing to tune. Such
   requests are slow by nature (the provider runs the tool), so they show
   in the p99 without being hedged.
8. **`skipped_no_candidate`**: the plan has no other deployment
   (`model@provider`, a single-deployment model, or
   `routing.fallback.max_deployments: 1`, which config validation warns
   about), or its breakers are open or providers saturated.

**Cost.** Each hedge that started and lost after reaching its upstream is
charged its estimated input as overhead (`hedge_overhead_cost_usd`); the
usage report's overhead shows the total. Its output is not charged: the
gateway cannot know how much was generated before the cancellation.

**Alerts to watch.** Hedging has no alert of its own: its effects show in
the existing ones. `SwitchyardProviderErrorRateHigh` and
`SwitchyardCircuitBreakerOpen` flag the hedge target taking the extra
traffic badly (hedges never go to an open breaker or a saturated
provider, but its errors still count); `SwitchyardBudgetAbove90Percent`
catches spend growing; `SwitchyardOverheadP99High` is unaffected, since
the race's waiting is upstream time. A sustained launched share above
`budget_ratio` cannot happen (the budget caps it); a launched share far
below it with a high p99 means `skipped_*` reasons are stopping hedges.

**Coalesced streams.** With the exact cache on, identical concurrent
streams share one upstream stream, which ends at its leading request's
deadline at the latest. A request joins only when that costs it at most a
tenth of its own timeout; otherwise it makes its own call (counted
`switchyard_cache_coalesced_streams_total{outcome="deadline"}`, expected
when clients send different `X-Switchyard-Timeout-Ms`). When the leading
request's client goes away, the others keep the stream (counted
`handed_off`), and the leading request's slots stay held until the shared
stream ends. A rise in `leader_gone` (streams stopped early) or `lagged`
(slow clients behind the buffer) is worth a look; raise
`cache.max_entry_bytes` for long streams.

**Emergency off.** Set `hedging.enabled: false` in the policy (or a
governance rule's `set.hedging`) and reload: requests in flight finish
their race, new ones are not hedged.

## Every candidate failing: 503 no_healthy_upstream

**Symptom.** Clients get `503` with code `no_healthy_upstream`; the error
lists the attempts.

**Signal.** "Error ratio (5xx)" panel; `switchyard_requests_total{status_class="5xx"}`;
usually `SwitchyardCircuitBreakerOpen` for every deployment of the
requested model, or `SwitchyardProviderErrorRateHigh` for several
providers.

**Impact.** Those requests fail. Other models may be fine.

**What to do.**

1. `GET /admin/v1/providers`: are all of the model's deployments open or
   cooling down? Then it is a provider outage (above) on every provider of
   that model, or your network: test egress from the gateway host to the
   providers.
2. If it started with a config change, check the policy's `allow`, `deny`
   and `require_tags` (`switchyard route explain` shows how a request
   would be routed, offline) and roll back with a reload.
3. Tell clients that use a pinned `model@provider` to use the model name
   or `auto`, which can fall back.

## Provider key rejected

**Symptom.** Calls to one provider fail with 401 or 403, and fall back to
other providers. Google answers a bad key with a 400 whose ErrorInfo
reason is `API_KEY_INVALID` (and an unbilled project in an unsupported
region with 400 `FAILED_PRECONDITION`); the gemini adapter counts both as
auth failures too.

**Signal.** `SwitchyardUpstreamAuthFailures`, from
`switchyard_credential_attempts_total{credential="operator",outcome="auth"}`
(a tenant's own key that its provider refuses is the tenant's to fix:
see [Tenant key rejected](#tenant-key-rejected));
`switchyard_circuit_state{scope="operator_key"}`.

**Impact.** That provider is effectively out for the operator's key.
After `breaker.consecutive_failures` refusals in a row, the deployment's
operator-key circuit opens for `breaker.open_for`. After that it is
half-open, and `breaker.half_open_probes` operator-key requests probe it:
one success closes it, one refusal opens it again. You can see the
circuit in three places:
- `operator_key` in `/admin/v1/providers`;
- `switchyard_circuit_state{scope="operator_key"}`;
- `switchyard_circuit_transitions_total{scope="operator_key"}`.

The deployment's own breaker (`scope="deployment"`) stays closed, so
tenants with their own keys keep the deployment. The operator's traffic
moves to the others, at their price. A deployment that refuses every key
for a reason other than the key (an egress or WAF block) no longer trips
its breaker: each tenant with its own key finds that out separately, its
credential rejected after one attempt.

**What to do.** The key is missing, wrong, revoked or out of credit. With
the compose stack, a provider whose key is not in `.env` gets an empty key:
either set it, or keep `auto` off that provider with `SWITCHYARD_ALLOW`
(for example `*@openai`). Fix the key in `.env` and run
`docker compose up -d --force-recreate gateway`; with `${file:...}`
secrets, replace the file and reload.

## Tenant key rejected

**Symptom.** A tenant that brings its own key gets `400
tenant_credential_rejected` ("The upstream provider rejected your
organization's own API key"), or, in `preferred` mode, is served by other
providers; `429 tenant_credential_rate_limited` while its key cools down
after a 429.

**Signal.** `switchyard_credential_attempts_total{credential="tenant",outcome="auth"}` (and `{credential="tenant",outcome="rate_limited"}` for its 429s, `{credential="tenant",outcome="not_found"}` for 404s: a model the tenant's organization or project may not use, which takes the credential out of that deployment only, like a 403);
`switchyard_credential_ineligible_total{reason="credential_rejected"}`;
WARN "upstream rejected a tenant's own credential" with `credential_id`;
the credential's `status` is `rejected` (or `rate_limited`) on
`GET /admin/v1/tenants/<id>/credentials/<cred>` (as the replica that
answers sees it).

**Impact.** That tenant only: its key is out of its routing until the
credential is replaced, or until `control_plane.credentials.recheck_interval`
(5 minutes) passes, when one request tries it again. The deployment's
breaker and cooldown are untouched: other tenants keep being served there,
with the operator's key or their own.

**What to do.** It is the tenant's to fix (a revoked key, no credit, the
wrong project). The tenant, or you, replaces it:
`PUT /admin/v1/tenants/<id>/credentials/<cred>?verify=true` with
`{"api_key":"…"}`, which checks the new key with the provider before
storing it. A configuration tenant's key is in the file
(`tenants[].credentials`): fix it and reload.

## A tenant endpoint is down

**Symptom.** A tenant with its own endpoint (DESIGN §17.3) is served by the
catalog's deployments instead (`X-Switchyard-Route-Reason: fallback:…`,
`X-Switchyard-Provider` not its `~<tenant>.<endpoint>`), or, for a model
of its own that only its endpoints serve, gets `502`/`503`
(`no_healthy_upstream` once the endpoint's breaker opens),
`429 tenant_credential_saturated` (its `max_concurrency` reached), or
`503 credential_unavailable` ("your endpoint needs a key and none is
stored for it").

**Signal.** `switchyard_upstream_requests_total{provider="tenant_endpoint"}`
by `outcome` (`transport`, `timeout`, `server_error`, `auth`);
`switchyard_circuit_transitions_total{deployment="tenant_endpoint"}`;
`switchyard_credential_ineligible_total{provider="tenant_endpoint"}` by
`reason`. Metrics never name the tenant or the endpoint: the request's
access-log line and usage event do (`provider`, `deployment`), and
`POST /switchyard/v1/route/explain` with the tenant's key shows each
candidate with `"source": "tenant_endpoint"` and why it was excluded.

A `508 loop_detected` on a client's request means an endpoint points back
at the gateway (its own public URL, or another gateway that routes back):
fix or delete that endpoint. Loop protection relies on the
`X-Switchyard-Hop` header surviving the round trip: an intermediary that
strips unknown headers (some CDNs, WAFs, API gateways) between the
endpoint and the gateway defeats it, and only the endpoint's concurrency
limit and the key's rate limit then bound the loop; consider listing your
own ingress addresses in `deny_cidrs`. The hop id it sends to tenant
endpoints is a stable hash of the installation id (or of
`control_plane.endpoints.loop_id`). Two separately operated deployments
that share an installation id (a staging restored from a production
backup, regions sharing one control plane) refuse each other's
tenant-endpoint traffic with 508 unless each sets its own `loop_id`.

**Impact.** That tenant only. The endpoint has its own breaker, cooldown
and concurrency handle on each replica; the operator's providers and other
tenants are untouched.

**What to do.** It is the tenant's endpoint: tell the tenant (its own
monitoring, its own provider's status page). Check the endpoint is still
reachable through the policy: `PUT …/endpoints/<id>?verify=true` with the
same body. If the tenant's key is refused, replace the credential
(`PUT …/credentials/<cred>?verify=true`). A tenant that wants traffic off
it at once deletes the endpoint, or the operator does
(`DELETE /admin/v1/tenants/<id>/endpoints/<endpoint>`), which also
shreds its key; every replica forgets it at its next sync.

## Egress denials

**Symptom.** `SwitchyardEgressDenied` fires; a tenant reports its endpoint
"unreachable" (`502 endpoint_unreachable` on `?verify=true`, failovers on
requests) although it answers from the internet; or an endpoint create is
`400 egress_denied`.

**Signal.** `switchyard_egress_denied_total{reason}`: `address` (a host
resolved to, or a socket would have connected to, a denied range),
`redirect` (the endpoint answered with a redirect, which is never
followed), `resolve` (no address), and the URL rules (`scheme`, `port`,
`userinfo`, `host`, `literal_ip`, `url`) at create time or when a stored
endpoint no longer passes a tightened policy (WARN "the egress policy
refuses a tenant endpoint's URL"). With `logging.level: debug`, each
refusal is logged with its reason and the host name (never the address).

**Impact.** The refused connection never happens. A dial-time `address`
denial means the endpoint's host name resolves into a private, loopback,
link-local or metadata range, or another denied one: either a tenant
pointing at its own private network (needs `allow_cidrs`, below), or an
attempt to reach the operator's network through the gateway (a DNS name
that rebinds between the create-time check and the request). Treat
repeated ones from one tenant as the latter until shown otherwise.

**What to do.** Find the endpoint from the INFO log line (tenant, endpoint, host), or list the
tenant's endpoints. If the tenant's host legitimately resolves to a
private range it peers with you, open that range (next section). If not,
delete the endpoint and talk to the tenant; with `allow_hosts`, restrict
tenants to the host names you expect (`*.openai.azure.com`). Never answer
by adding the cluster's own ranges to `allow_cidrs`.

## Opening a VPC range for tenant endpoints

Some tenants reach their endpoints over a peered network or a private link
whose addresses are private (RFC 1918). The egress policy denies every
private range by default; `control_plane.endpoints.egress.allow_cidrs`
opens one:

1. Get the exact range the tenant's endpoints use (its peered VPC or
   private-link subnet, such as `10.200.0.0/16`): the smallest prefix that
   covers it. Validation refuses anything broader than /8 (IPv4) or /32
   (IPv6), and the metadata and link-local addresses (169.254.0.0/16,
   `fe80::/10`, `fd00:ec2::254`, 100.100.100.200, 192.0.0.192) stay denied
   whatever you open. Never a range that holds your own services, nodes, pods,
   Redis, Postgres, the KMS or the metadata address (`169.254.169.254`):
   `allow_cidrs` is checked on the dialed address, so a range you open is
   reachable by every tenant with endpoints.
2. Add the ranges of your own that overlap it, if any, to `deny_cidrs`:
   `deny_cidrs` always wins over `allow_cidrs`.
3. Prefer HTTPS on that network too; `allow_http` lets tenants' keys and
   prompts travel unencrypted, and is for networks you control.
4. If tenants should reach only that network, set `allow_hosts` to its
   host names.
5. `control_plane.endpoints` is restart-only: roll the replicas. Verify
   with `PUT …/endpoints/<id>?verify=true` from a tenant there, and watch
   `switchyard_egress_denied_total{reason="address"}` stop growing.
6. With a Kubernetes NetworkPolicy restricting egress
   (`networkPolicy.egress` in the chart), allow that range there as well:
   the two are independent layers.
7. On an IPv6-only network whose DNS64/NAT64 uses a network-specific
   prefix in your own global address space (not `64:ff9b::/96`), list that
   prefix in `deny_cidrs`: the policy reads it as ordinary global unicast,
   so through it any tenant name would reach any IPv4 address the
   translator routes to, private ones included. Each `allow_cidrs` entry
   is checked for breadth on its own (at most 64 entries of /8 or /32 at
   most): list only the ranges you mean.

## KEK rotation and rewrap

To rotate the key-encryption key that wraps the credentials' data keys:

1. **Make a new key active**, keeping the old one readable.
   `local`: add a key (`openssl rand -base64 32`) to
   `control_plane.credentials.kms.local.keys`, set `active` to its id, keep
   the old entry, and restart (the KMS settings are restart-only). Vault:
   `vault write -f transit/keys/<key>/rotate` (no restart). AWS has three
   cases:
   - **Automatic rotation** (KMS's own yearly rotation, or
     `RotateKeyOnDemand`) is transparent. The key's ARN does not change,
     KMS decrypts with every earlier backing key, and nothing needs moving.
   - **Re-pointing an alias.** With `key_id` an alias (`alias/<name>` or
     its ARN), `aws kms update-alias` to another key of the same account
     and region needs no config change and no restart. Every replica keeps
     opening the credentials under the alias's previous key, because with
     an alias, unwrap accepts any key of the alias's account and region.
     New credentials go to the new key, and the rewrap (step 2) moves the
     old ones: it asks KMS which key the alias names now. Keep the old key
     enabled until step 3.
   - **Changing `key_id` to another key ARN or key id.** That key is the
     only one unwrap accepts, so first add the old key's ARN (or key id) to
     `previous_key_ids`, keep the old key enabled, and restart.
     `previous_key_ids` takes key ARNs or key ids, never an alias
     (validation refuses one): a credential records the key ARN that
     wrapped it. When the old `key_id` was an alias, list the key or keys
     it pointed to (`aws kms describe-key --key-id alias/<name>` shows the
     current one; the rewrap's `failed_ids` and the log name any other).

   Cloud KMS: rotate the key (a new primary version); the old versions stay
   enabled, and every version of `key` is accepted.
2. **Rewrap** every credential to the active key, page by page, until
   `has_more` is false:

   ```sh
   after=""
   while :; do
     r=$(curl -s -H "$AUTH" -H "$JSON" $ADMIN/admin/v1/credentials/rewrap -d "{\"after\":\"$after\",\"limit\":500}")
     echo "$r"
     [ "$(echo "$r" | jq -r .has_more)" = true ] || break
     after=$(echo "$r" | jq -r .next_after)
   done
   ```

   It only replaces each credential's wrapped data key (the ciphertext
   stays), is idempotent, and each moved credential gets a new version, so
   every replica decrypts it again on its next use. Run it again for any
   `conflicts`; `failed_ids` are credentials whose data key could not be
   unwrapped (their key id is gone: re-create them).
3. **Retire the old key** only once a full run reports `rewrapped: 0` and
   `failed: 0`. For a changed AWS `key_id`, or a Cloud KMS `key` changed to
   another key, keep the old key in `previous_key_ids` until then, because
   unwrap refuses any other key. Then remove it from `local.keys` and
   restart, or disable it in Vault (`min_decryption_version`) or the cloud
   KMS (and drop it from `previous_key_ids`).

## Gemini tool calls rejected: missing thought signature

**Symptom.** Multi-turn tool use on a Gemini deployment (Gemini 3 or 4)
fails on the turn that sends tool results back: clients get a 400 whose
message says a function call "is missing a thought_signature", or
`missing_thought_signature`. Other requests work.

**Signal.** `switchyard_upstream_requests_total{outcome="client_error"}`
for the google provider, on requests with tool messages; request lines
with `error_code` set and status 400.

**Impact.** Only the affected conversations fail. A 400 does not fall back,
since it is the request's.

**What to do.** The gemini adapter carries each thought signature inside
the tool-call id it returned (DESIGN §6.2) and puts it back on the first
call of its step. Every first call that has no signature for the model
(ids the client replaced, cut or reordered, ids from another provider or
Gemini model, calls Gemini returned unsigned) gets Google's skip value,
which Google accepts, so a client's handling of the ids does not cause
this error; at worst it costs some answer quality. The usual cause is:

- a provider of `type: openai` pointed at Google's OpenAI-compatible
  endpoint, which needs a field standard clients drop: switch it to
  `type: gemini` with `base_url: https://generativelanguage.googleapis.com/v1beta`.

With `type: gemini`, the error means Google rejected a signature itself
(for example one edited inside a still-valid id) or changed its rules;
capture the request line's `request_id` and report it. A client that drops
the assistant message with the calls gets a different 400 from the
gateway, "tool_call_id does not match a tool call".

Ids are long (about 4/3 of the signature, often a few kilobytes). A client
that cuts them gets the skip value, not an error. When the conversation
moves to an OpenAI or Anthropic deployment, the gateway shortens them to a
hash (OpenAI rejects ids over 40 characters), so that does not fail
either.

## Budget exhausted

**Symptom.** Clients of one tenant or key get `429` with code
`budget_exceeded` and a `Retry-After` until the window resets (the next
UTC day or month). Before that, at `soft_at`, `auto` requests move to the
budget's `soft_profile` (`X-Switchyard-Route-Reason: budget_downgrade`).

**Signal.** `SwitchyardBudgetAbove90Percent` (from
`switchyard_budget_utilization_ratio{scope}`); `switchyard_budget_rejections_total`;
`switchyard_budget_notifications_total` (soft threshold reached, and
requests admitted over a `notify` budget); "Budget utilization" panel.

**Impact.** With `on_exhausted: block`, requests that would exceed the
limit are rejected until the window resets. With `notify`, they are served
and counted. Budgets admit on estimated cost and settle on actual cost, so
utilization can end slightly above 1.

**What to do.**

1. Decide whether the spend is legitimate: `GET
   /admin/v1/usage?tenant=<id>&group_by=key,model` shows who and what.
2. Legitimate: raise `limit_usd`, or move the tenant to a cheaper
   profile. In the compose stack the limit comes from
   `SWITCHYARD_MONTHLY_BUDGET_USD` in `.env`: change it there and recreate
   the gateway (`docker compose up -d --force-recreate gateway`, with the
   `--env-file` flags of the note at the top if you use the overlay). A
   reload alone does not apply it:
   it reads the file again, but the container's environment still holds
   the old value. Or, without a restart, replace
   `${SWITCHYARD_MONTHLY_BUDGET_USD:-100}` in
   `deploy/config/switchyard.yaml` with the new amount and reload.
3. Not legitimate (a runaway job, a leaked key): leave the budget in place
   and see [A key leaked](#a-key-leaked).

## Usage events dropped

**Symptom.** Usage reports and savings are missing requests.

**Signal.** `SwitchyardUsageEventsDropped` (critical, any increase of
`switchyard_usage_events_dropped_total`). Usually preceded by
`SwitchyardUsageLedgerWriteErrors` and a full `switchyard_usage_queue_depth`.

**Impact.** The dropped events are gone: the ledger, reports, verified
savings and per-tag attribution undercount. Budgets are not affected
(they are counted in Redis at request time), and neither are clients.
Events are also counted as dropped when the database rejects them or when
a shutdown cannot flush them in time (the gateway then exits with status
1).

**What to do.** Fix the cause, usually [Postgres down](#postgres-down) or
Postgres too slow for the write rate (check its CPU, disk and locks).
Raise `storage.ledger.queue_size` for more headroom, or
`storage.ledger.batch_size` for throughput (restart required). The
Prometheus counters `switchyard_cost_usd_total` and
`switchyard_tokens_total` were still counted, so they bound what was lost.

## Prompt cache hit rate low / affinity errors

**Symptom.** Multi-turn or agent traffic costs more than expected; the
request lines' `cached_tokens` stay 0 on later turns, or conversations
hop between deployments of the same model (`X-Switchyard-Route-Reason`
rarely `prefix_affinity`).

**Signal.** `switchyard_prompt_cache_affinity_total`: a low `hit` share
of lookups, `skipped` (the Redis store's circuit is open after 10 consecutive
failures or timeouts; it probes again after 2 s), or `error` rising (the store failed or took longer than
`prompt_cache.lookup_timeout`, 20 ms by default; the gateway warns at
most once a minute); `switchyard_prompt_cache_lookup_seconds` near the
timeout; `switchyard_prompt_cache_records_total{result="dropped"}` (the
write pool is full or the circuit open) or `{result="error"}`; `switchyard_tokens_total{class="cached_input"}` flat while
`class="input"` grows; `switchyard_prompt_cache_breakpoints_total` at 0
for an Anthropic provider whose policy should place them.

**Impact.** Cost only. A failed or slow lookup is a miss, never an
error: the request is routed as without affinity (the cheapest
deployment, ties by latency), and providers may still cache on their own.

**What to do.**

1. Errors: the store is the state Redis with `storage.mode: redis` (see
   [State Redis down](#state-redis-down-budgets-and-rate-limits)), in
   memory otherwise. Check its latency; a lookup is one MGET, a record one
   pipelined SET per response.
2. No hits at all: is affinity on for the request's effective policy
   (`policies[].prompt_cache.affinity`, or a governance rule's
   `set.prompt_cache`)? The request line omits `prompt_cache` when it is
   off. With several replicas in memory mode each keeps its own entries:
   use `storage.mode: redis` to share them.
3. Hits but `cached_tokens` 0: the provider did not cache. For Claude,
   requests need breakpoints: the client's `cache_control`, or
   `prompt_cache.breakpoints: auto`. Prompts below the model's minimum
   (512 to 4,096 tokens) are never cached; such entries are dropped after
   the first response that reports nothing cached. An entry lasts
   `prompt_cache.affinity_ttl` (5m, an hour after 1-hour markers) from the
   last response that reported cached or written tokens, matching the
   providers' lifetimes; idle conversations start cold.
4. Clients that rebuild earlier messages (timestamps, ids or reordered
   tool results in the history, a changing or added system message, a
   `response_format` or `tool_choice` that changes between turns) change
   the prefix: the hash chain covers every message's content, and tools,
   `tool_choice`, `response_format` and every system message wherever it
   is, as Claude renders them first.
   On Claude, entries exist only where a breakpoint sat, and a request
   gets the discount only through a breakpoint at or after the matched
   position: a client that marks only some requests, or a policy with
   `breakpoints: off`, gets none on the others. Key order,
   whitespace, string escapes and moved `cache_control` markers do not
   matter.
5. Agent loops that add 20 or more blocks between turns outrun
   Anthropic's 20-block lookback; add a client marker mid-conversation.
   A lookup reads only the last `prompt_cache.lookback` positions (8,
   counting non-system messages; a tool step is one plus its number of
   tool calls) plus the tools-and-system prefix; raise it (restart) for
   long or wide tool runs.
6. A 400 `invalid_request_error` from Anthropic about `cache_control`
   (more than 4 markers, or a 1-hour marker after a 5-minute one) is the
   client's markers, forwarded as written; the gateway adds none to a
   request that has its own.

## Rolling out a policy change

A database policy change (DESIGN §13.5) reaches every replica within the
control plane's sync, usually milliseconds, and applies to the next
request: there is no canary of its own. To roll one out safely:

1. **Dry run.** `PUT /admin/v1/policies/{id}?dry_run=true` (or `POST` for a
   new one) validates the body against the configuration in force and
   answers the flattened policy, its `chain` and content `hash`, and
   `warnings`, storing nothing. Read `flattened`: it is what requests will
   get, inherited fields included.
2. **Try it on one key.** Create the change as a new policy that `extends`
   the current one (or a copy), assign it to one key
   (`PATCH /admin/v1/keys/{id}` `{"policy": "…"}`), and explain a request
   as that key with `POST /admin/v1/explain` (`{"tenant": …, "key": …,
   "headers": {…}, "request": {…}}`, admin token, no API key needed): the
   answer shows `policy_chain`, `policy_hash` and a `rule_trace` with each
   rule's outcome (matched, applied, or the first condition that failed,
   the operator's rules included), as the live directory routes it. Watch
   that key's traffic (`switchyard_route_decisions_total`, the usage
   report).
3. **Move the traffic.** Point the tenants (`PATCH /admin/v1/tenants/{id}`)
   at the new policy, or replace the old one's body with `PUT` and its
   `ETag` in `If-Match`; then move the trial key back.
4. **Roll back** by putting the previous body back (`GET` it first and keep
   it) or by pointing the tenants back. A policy cannot be deleted while a
   tenant, key or child policy names it (`409 policy_in_use` lists them).

**Before you start:** roll every replica out to the same version before
using policy fields a release adds: a replica that does not know a field
skips the policy that uses it (`unreadable`) and its tenants' keys are
refused there. A `PUT` that would invalidate policies extending the one you
change answers `409 policy_breaks_children` with their ids (the dry run
lists them as `breaks_children`); fix them first, or pass `?force=true`
knowing they will be skipped. That check reads this replica's directory
and is best effort (a child just created on another replica may be
missing): the directory build is the authority, and skips any child the
change invalidates with a reason and a log line (below).

**Moving a configuration policy to the database.** A tenant or key that
names an id no policy defines fails closed, and creating a database
policy with an id that tenants, keys or policies already name answers
`409 policy_id_referenced` listing them, so that none silently starts
routing by it. To move policy `gold` from the configuration to the
database, either create it under a new id (`gold-db`), repoint the
tenants and keys, then remove `gold` from the configuration (no window);
or remove `gold` from the configuration, reload, and at once `POST
/admin/v1/policies?adopt=true` with `{"id": "gold", …}` (its tenants are
refused in between; the audit line says `adopt: true`).

**A tenant's rules on headers.** A tenant's globs never match a value
over 4 KiB, and end users choose their headers, so a rule that tightens
only when a header matches can be avoided by padding the header. Tenants
should tighten unless the header is present and matches (`"when":
"!glob(header(\"X-Team\"), \"payments-*\")"`), never the other way
round.

Cached auto-routed answers are keyed by the policy's content hash, so
after any edit of a policy or an ancestor they miss once and fill again;
expect a dip in the cache hit rate for that traffic. Edits of a
configuration policy that database policies extend change their hashes
too, and are checked against them at the next directory build (below).

## A policy skipped after a reload

**Symptom.** After a config reload, or a policy write, some tenants' keys
answer `401 invalid_api_key`.

**Signal.** `switchyard_policy_skipped{policy, reason}` above 0 (an
operator policy by id; every tenant policy under `tenant_policy`); a WARN
line `control plane: a database policy is skipped` with the policy id, the
`reason` and the first `problem`; the policy's `skipped` in
`GET /admin/v1/policies/{id}` (or `…/tenants/{id}/policies/{name}`), and
`skipped: dangling_policy` on the tenants and keys that name it.

**Impact.** Fail closed: tenants and keys that name a skipped policy cannot
authenticate until it validates again. Other tenants are unaffected.

**Reasons.**

- `invalid_policy`: the policy, flattened, no longer validates against the
  configuration in force: a reload removed a profile, a model, the
  embedding model, or the judge it uses. The log line's `problem` names the
  field.
- `bad_extends`: an ancestor is missing, skipped itself, out of scope, or
  the chain became a cycle or deeper than 4 (a configuration policy it
  extends now extends others).
- `id_collision`: the configuration now defines a policy with the same id;
  the configuration's wins, and whatever names the id uses it. Delete the
  stale row with `DELETE /admin/v1/policies/{id}?source=database`, which
  is not refused by those references, but only once every replica runs
  the configuration that defines the id: during a rolling reload, a
  replica still on the old configuration routes those tenants by the row,
  and deleting it leaves them failing closed there until it reloads.
- `dangling_tenant`: a tenant policy whose tenant is not in the directory.
- `unreadable`: the stored body uses a field this replica's version does
  not know (a newer replica wrote it): finish the rollout.

**Not skipped, degraded.** `switchyard_policy_degraded{policy,
reason="feature_not_enabled"}` counts database policies this replica
compiles with a feature off (the exact cache's shared store, the semantic
cache, shadow sampling or prompt-cache affinity) because it did not start
with it, with a WARN line naming the features. Their tenants keep working,
without the feature on this replica; give the replicas the same
configuration and restart them to turn it on everywhere.

**Policies turned off.** With `control_plane.policies.enabled: false`
(restart-only), no database policy is in force: every tenant and key that
names one is refused (`skipped: dangling_policy`). Point them at
configuration policies, or turn the flag back on.

**What to do.** Either put back what the reload removed and reload, or fix
the policy: `PUT` a body that validates (try `?dry_run=true` first), or
point its tenants and keys at another policy. For `id_collision`, recreate
the database policy under another id and move its referrers. The skip
clears on the next directory build, at once on every replica.

## Config reload failed

**Symptom.** A config change does not take effect. `POST /admin/v1/reload`
answers `400 {"result":"error","error":"..."}`.

**Signal.** `SwitchyardConfigReloadFailed`;
`switchyard_config_reloads_total{result="error"}`; a log line `msg="audit"`
with `action="config.reload"` and `result="error"`, and the validation
messages (file, line and path; never secret values). `/readyz` keeps
reporting the old `config_version`.

**Impact.** None: the previous config keeps serving, in full. Replicas may
now differ (compare `config_version` across `/readyz` responses).

**What to do.**

1. Read the error, from the reload response or the log, or run the same
   checks offline: `switchyard config validate -c switchyard.yaml` (with
   the same environment).
2. Fix the file and reload again. A required `${VAR}` that is not set in
   the gateway's environment cannot be fixed by a reload: set it in `.env`
   and recreate the container.
3. A reload that succeeds but reports `restart_required` applied
   everything else; restart to apply the fields it lists. They are the
   listeners and every other `server.*` setting except `admin_token`
   (TLS included), `storage`, `logging`, `telemetry`, `evaluation`,
   `cache`, `semantic_cache`, the health tracker's settings
   (`routing.breaker`, `routing.rate_limit_cooldown`,
   `routing.fallback.retry_budget_*`), and features a reload turns on that
   are built only at startup: the semantic cache
   (`policies[].cache.semantic`), shadow sampling
   (`policies[].shadow.sample_rate`) and, with `storage.mode: redis`, a
   response cache when none was on at startup (`policies[].cache`).
   Everything else applies at once: tenants and keys, the admin token,
   policies, the catalog, aliases, routing, budgets, cache policies, rate
   limits (`rate_limit` and `rate_limits.*`) and quality overrides. A
   reload also revalidates the database's policies: one it invalidates is
   skipped (see [A policy skipped after a reload](#a-policy-skipped-after-a-reload)).
   `control_plane.policies.enabled` needs a restart.

**Startup-only parts.** The semantic cache's embedder and the shadow
runner's judge and comparison calls keep the adapters built at startup,
so a provider key rotated by a reload (through `${file:...}`) reaches
them only after a restart; the request path uses the new key at once. A
deployment a reload removes stays listed, with its last health state, in
`GET /admin/v1/providers` until a restart; it is never chosen.

## Catalog price change failed

**Symptom.** A dated price change (`pricing.changes` in the catalog) is
past its `from` time, but requests are still costed at the old prices:
usage events and budget spend show the old prices for the deployment.

**Signal.** `SwitchyardCatalogPriceSwitchFailed`;
`switchyard_catalog_price_switches_total{result="error"}` rising about
once a minute; `switchyard_catalog_next_price_change_timestamp_seconds`
stuck at a time in the past; an ERROR log line `msg="catalog price change
failed; the prices in force keep serving and the change is tried again at
the next check"` with the error (never secret values). A successful
switch logs `msg="catalog prices changed"` with the deployments and their
old and new prices.

**Impact.** Requests keep being served, at the old prices: costs, budgets,
routing and cost caps lag the provider's billing until the switch
succeeds. Nothing else changes.

**What to do.**

1. Read the error in the log line. The rebuild stages the configuration
   in force again, with the new prices, as a reload stages one, but
   without the reload's judge and embedding-deployment checks, which no
   price change can fail (the judge and the embedding deployment are the
   cheapest ones the policies permit). It should not fail; an error here
   is a bug or a resource problem, such as an adapter that could not be
   built.
2. Reload (`POST /admin/v1/reload` or `SIGHUP`), with the file unchanged
   or fixed. A successful reload after the change's time puts the new
   prices in force at once; the reload logs `msg="catalog prices changed"`
   with `trigger="reload"`.
3. If the reload fails too, restart the replica: it builds its catalog with
   the prices in force at startup. A price change cannot make a startup
   fail; if it fails, its error names the config problem.

## Gateway overhead high

**Symptom.** Requests are slower than the upstream explains.

**Signal.** `SwitchyardOverheadP99High` (overhead p99 above 25 ms for 10
minutes; the SLO is p50 ≤ 2 ms and p99 ≤ 10 ms); "Overhead" panels;
`switchyard_overhead_duration_seconds`.

**Impact.** Added latency on every request.

**What to do.**

1. CPU: is the gateway container throttled or the host saturated? Add
   replicas or CPU.
2. Dependencies on the request path: state Redis latency (budgets and rate
   limits are checked per request) and cache lookups ("Cache lookup
   latency p99" panel). A slow Redis shows here before it fails.
3. Logging: debug level, or [Log lines dropped](#log-lines-dropped),
   means the log sink is a bottleneck.
4. Very large requests (bodies near `server.max_request_bytes`) cost
   decoding time; compare by endpoint.

## Log lines dropped

**Symptom.** Gaps in the gateway's logs.

**Signal.** `SwitchyardLogLinesDropped`;
`switchyard_log_lines_dropped_total`.

**Impact.** The access log is written asynchronously so that a slow log
sink never slows requests; when its queue is full, lines are dropped and
counted. Metrics and the usage ledger are complete; only log lines are
missing.

**What to do.** The log consumer (Docker's logging driver, a sidecar or
the terminal) is not keeping up. Use a faster driver (`local` or a
buffered shipper), drop the level to `info` if it is at `debug`, or
spread the load over more replicas.

## Trace spans dropped

**Symptom.** Traces in Jaeger (or your collector) are missing or have
gaps.

**Signal.** `SwitchyardTracingSpansDropped`;
`switchyard_tracing_spans_dropped_total` rises while
`switchyard_tracing_spans_exported_total` stalls; a rate-limited warning
in the log about the export (the collector's address is never logged).

**Impact.** None on requests: tracing fails open. Spans wait at most 5 s
in a bounded queue (2,048 spans) and are posted once, without retries;
a batch the collector refuses or does not answer within 10 s is dropped,
and so are new spans while the queue is full. Both count in
`switchyard_tracing_spans_dropped_total`.

**What to do.** Check that the collector at `telemetry.tracing.endpoint`
is up and reachable from the gateway (OTLP/HTTP protobuf, on
`<endpoint>/v1/traces`; with compose, `docker compose ps jaeger`). Its
credentials can only be the URL's userinfo, sent as Basic auth: headers
such as `OTEL_EXPORTER_OTLP_HEADERS` are not supported. Under sustained
high traffic, lower `telemetry.tracing.sample_ratio` (it needs a
restart).

## Gateway down

**Symptom.** Clients cannot connect, or get errors from your load
balancer.

**Signal.** `SwitchyardDown` (Prometheus cannot scrape the admin
listener); `docker compose ps` shows the gateway restarting or unhealthy.

**What to do.**

1. `docker compose logs --tail 100 gateway`. At startup the gateway
   validates its config and exits with the reasons when it is invalid, or
   when Postgres is unreachable (the ledger migrates at startup), or when
   a listener's port is taken.
2. Check its environment: a `${VAR}` without a default that is not set is
   a startup error naming the variable.
3. After SIGTERM the gateway fails `/readyz` and keeps serving for
   `server.shutdown_delay` (0 s by default), drains in-flight requests for
   up to `server.shutdown_grace` (60 s), then has at most 15 s for the
   rest: shadow samples and cache writes, then the usage queue's flush,
   then the span flush (at most 2 s) and the log drain (at most 2 s). So
   it exits within `shutdown_delay + shutdown_grace + 15s` of SIGTERM:
   75 s with the defaults, compose's `stop_grace_period`. Size
   Kubernetes' `terminationGracePeriodSeconds` the same way (plus your
   preStop hook, if any). A container killed earlier loses its queued
   usage events.

## Clients rate-limited

**Symptom.** Clients get `429` with code `rate_limit_exceeded` and a
`Retry-After` in whole seconds.

**Signal.** `switchyard_ratelimit_decisions_total{result="limited"}`
("Rate-limit decisions" panel), by `kind`: `request` (the key's
requests per minute) or `stream` (its concurrent streams).
`switchyard_ratelimit_auth_limited_total` counts client addresses limited
for repeated authentication failures (`rate_limits.auth_failures_per_minute`,
default 30): they get 429 whatever key they send.

**Impact.** Working as configured; cache hits count too.

**What to do.** Raise the key's or tenant's `rate_limit` and reload (it
applies at once: a raised rate within one new interval), or ask the
client to back off and honor `Retry-After`. With `storage.mode: redis`
the request rate and the stream cap are shared by every replica through
`redis-state`; in memory mode each replica has its own. A stream slot of
a replica that crashed frees itself within a minute (the lease TTL).

The auth-failure limit is per replica, in memory, by the connection's
address (IPv4, or the IPv6 /64): with n replicas an address can fail up to
n times the limit. It counts failed admin tokens as well as failed API
keys. Each attempt is checked and, if it failed, counted in one step, so
concurrent failed attempts cannot get past the limit; valid keys never
count against it. Once over it, an address gets 429 whatever it sends, so
a refused guess learns nothing. Switchyard never trusts `X-Forwarded-For`, so behind a
reverse proxy or load balancer that does not preserve the client address
every client shares the proxy's address and one client's failures lock
out everyone: set `rate_limits.auth_failures_per_minute: -1` there and
limit at the proxy instead. Many limited addresses at once suggest key
guessing; see [A key leaked](#a-key-leaked).

## A key leaked

### A gateway API key

A gateway key (`sy_...`) leaked into a repository, a log or a ticket.

1. **Revoke it now.** A control-plane key: `DELETE /admin/v1/keys/<id>`
   (or `POST /admin/v1/keys/<id>/rotate` without a grace period, which
   also issues its replacement); every replica refuses it within about a
   second. A config key: delete its entry (by `id`; the config holds only
   its hash) from `tenants[].keys` and reload: `docker compose kill -s HUP
   gateway` or `POST /admin/v1/reload`. Either way requests in flight
   finish, and from that moment the key gets 401. Check the reload
   response says `"result":"ok"`.
2. **Issue a replacement** with `switchyard keys generate --tenant <id>
   --key-id <new-id>`, add its entry, reload, and hand the key to its
   owner. To rotate without downtime, add the new key first, let the
   client switch, then remove the old one.
3. **Assess the damage**: `GET /admin/v1/usage?tenant=<id>&group_by=key,day`
   shows what the old key spent, and the access log (`key_id`) when and
   from where.
4. If the tenant's budget was used up by the abuse, consider resetting
   expectations rather than the limit; see [Budget exhausted](#budget-exhausted).

### A provider key

1. Revoke it at the provider and create a new one.
2. Put the new key where the gateway reads it (`.env`, or the secret file
   behind `${file:...}`). An environment variable needs a container
   restart (`docker compose up -d --force-recreate gateway`); a secret
   file needs only a reload.
3. Until then, the provider answers 401: see
   [Provider key rejected](#provider-key-rejected). Traffic falls back to
   other providers.
4. The semantic cache's embedding calls and shadow sampling keep the key
   they started with until a restart (see
   [Config reload failed](#config-reload-failed)): restart the gateway if
   either uses that provider.

### A tenant's provider key (bring your own key)

A tenant's own provider key leaked (it never leaves the gateway in the
clear, so the leak is the tenant's or its provider's):

1. The tenant revokes it at the provider and creates a new one.
2. Replace the credential: `PUT /admin/v1/tenants/<id>/credentials/<cred>?verify=true`
   with `{"api_key":"<new>"}` (the tenant can, with its admin token). Every
   replica uses the new key on its next request for it (a new version is
   never served from the old cache entry). For a configuration tenant,
   replace the secret behind `tenants[].credentials` and reload.
   Deleting a credential clears its sealed key from the live row; dead
   tuples, the WAL and backups keep the sealed blob until they expire
   (never the plaintext), readable only with the KEK.
3. If the database or a backup of it leaked too: the credentials in it are
   sealed under the KMS and useless without it. If the KMS (or a `local`
   KEK) leaked with it, rotate the KEK and rewrap (see
   [KEK rotation and rewrap](#kek-rotation-and-rewrap)), and have every
   tenant whose credentials were in that database rotate its provider keys.

### A tenant admin token

A tenant admin token (`sya_...`) leaked:

1. Revoke it: `DELETE /admin/v1/tenants/<id>/admin-tokens/<token id>`
   (the operator, or the tenant with another of its tokens). Every replica
   refuses it within about a second.
2. Create a replacement for the tenant
   (`POST /admin/v1/tenants/<id>/admin-tokens`; the value is in that answer
   only).
   A replica that cannot reach the database keeps honoring the token
   until it syncs again (it was valid when it last did): set
   `control_plane.max_staleness`, or restart a partitioned replica.
3. Assess: audit lines with `"actor":"<token id>"` show everything it did
   (key and credential writes, purges). A tenant token could not reach
   another tenant or any operator route, nor set a key's policy, tags or
   rate limit; check the keys it created (`GET /admin/v1/tenants/<id>/keys`)
   and revoke any you do not recognize.

### The admin token

Generate a new one (for example with `switchyard keys generate`, using the
printed key; it must be at least 32 characters, with no whitespace), set
`SWITCHYARD_ADMIN_TOKEN` in `.env`, and recreate the
gateway (`docker compose up -d --force-recreate gateway`): the container
reads its environment only when it starts. With `${file:...}`, replace
the file and reload. Confirm the admin
listener was never published beyond loopback or your private network, and
check the audit log lines (`msg="audit"`) for reloads and cache purges you
did not make.
