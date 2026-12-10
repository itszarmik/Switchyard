# Switchyard: Delivery Plan

| | |
|---|---|
| Status | Design approved. **P0–P18 complete** (P8 was done ahead of P6/P7 at the user's request). v0.1.0 released on 2026-11-19 and v0.2.0 (the Helm chart) on 2026-11-21 and v0.3.0 (dated catalog prices) on 2026-11-23 and v0.4.0 (the native Gemini adapter) on 2026-11-26 and v0.5.0 (prompt-cache-aware routing) and v0.6.0 (the Responses API) on 2026-11-29 and v0.7.0 (the dynamic control plane) on 2026-11-30 and v0.8.0 (tail latency: hedged requests and streaming coalescing) on 2026-12-01 and v0.9.0 (bring your own key) on 2026-12-02 and v0.10.0 (tenant endpoints) on 2026-12-04 and v0.11.0 (policies at runtime) on 2026-12-10 (github.com/itszarmik/Switchyard); CI and the release workflow pass on GitHub. The live smoke tests, a live judge-quality check, a live semantic-cache check (`make semantic-eval`) and a quickstart with a real provider key have not run yet (no provider keys on the build machine). |
| Version | 0.1, 2026-11-09 |
| Companion | [DESIGN.md](DESIGN.md) |

## Working agreement

- **Phases are delivered one at a time.** At the end of each phase I report what changed, give you commands to verify it yourself, share the test results, and note any decisions I made.
- **Since 2026-11-29 I don't wait for a go-ahead** (your instruction): I commit and push each finished, verified phase, fix CI, and move on to the next phase, choosing it from the backlog by the value it adds. Releases are cut at milestones and reported. The standing constraints still hold: CI and tests never call a real provider, and no downloads without your OK.
- **Every phase leaves the repo releasable.** It builds, all tests pass, and the docs are current.
- **Scope changes are written into this file first**, so the plan stays the source of truth.

**Definition of done, for every phase:**

- The acceptance criteria are demonstrated by automated tests where that's feasible, and otherwise by a documented manual check.
- `make check` passes cleanly: build, unit tests, lint and `govulncheck`.
- New behavior comes with its metrics and log fields. New config is documented in the reference and the example config.
- CI never calls a real provider. Live smoke tests are opt-in.
- If a decision changed, the decision log in DESIGN §21 is updated.

## Prerequisites (this machine, set up at the start of Phase 0 on 2026-11-09)

| Tool | Status |
|---|---|
| Go ≥ 1.26 | Go 1.27.2 installed with `brew install go` |
| golangci-lint | 2.14.0 installed with `brew install golangci-lint` |
| govulncheck | Pinned as a Go tool in go.mod; run it with `go tool govulncheck` |
| Docker | CLI 29.8 with the Colima context. `colima start` runs the daemon (Docker 29.5). |
| Docker Compose | The standalone `docker-compose` 5.6.0 is installed with Homebrew, and the Makefile falls back to it. Registering the `docker compose` plugin form is optional: add the `cliPluginsExtraDirs` line that Homebrew prints to `~/.docker/config.json`. |
| Postgres 16 | Installed via Homebrew and usable for local development. Tests and `make dev-up` use containers. |
| Redis 8 | Runs in a container (`redis:8`) |
| Provider API keys | Not set up. Optional; needed only for live smoke tests and fixture recording. |

`testcontainers-go` on Colima needs `DOCKER_HOST=unix://$HOME/.colima/default/docker.sock` and `TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock`. Both will be documented in the README.

## Milestones

| Milestone | Reached after | What you can do at that point |
|---|---|---|
| **M1** Transparent proxy | P1 | Point an OpenAI SDK at Switchyard and it behaves like OpenAI. |
| **M2** Multi-provider and resilient | P3 | Use one API across OpenAI, Anthropic, Gemini and open-source models, and survive provider outages. |
| **M3** Cost-aware MVP | P5 | Requests go to the cheapest model that's good enough, with cost and savings reports. |
| **M4** v0.1 release | P7 | Cached, observable and hardened, and it starts with `docker compose up`. |

## Phase overview

| Phase | Theme | Size | Depends on |
|---|---|---|---|
| P0 | Foundations | S | none |
| P1 | Transparent OpenAI-compatible proxy | M | P0 |
| P2 | Catalog and multi-provider adapters | L | P1 |
| P3 | Reliability: retries, fallback, circuit breakers | M | P2 |
| P4 | Cost accounting, ledger and budgets | M | P2 |
| P5 | Cost-aware routing, quality scoring and the rule engine | L | P3, P4 |
| P6 | Exact and semantic caching | M | P4 |
| P7 | Production hardening and v0.1 | M | P5, P6 |
| P8 | Quality feedback loop (the first post-MVP phase) | M | P5 |
| P9 | Helm chart for Kubernetes | M | P7 |
| P10 | Dated catalog prices | S | P4 |
| P11 | Native Gemini adapter | L | P2, P10 |
| P12 | Prompt-cache-aware routing | L | P5, P11 |
| P13 | Responses API (stateless) | L | P12 |
| P14 | Dynamic control plane: tenants and keys in Postgres behind the admin API | L | P4, P7 |
| P15 | Tail latency: hedged requests and streaming coalescing | L | P3, P6 |
| P16 | Bring your own key: tenant provider credentials under KMS envelope encryption, and tenant-scoped admin tokens | L | P14 |
| P17 | Tenant endpoints: tenants' own provider endpoints behind an SSRF-safe egress policy, and per-credential concurrency limits | L | P16 |
| P18 | Policies at runtime: policies in Postgres, inheritance, tenant-tightened policies, rule expressions | L | P14, P17 |

Sizes are relative (S < M < L), not calendar estimates.

---

## P0: Foundations

**Goal:** an empty but production-shaped service that builds, loads config, logs, serves health checks, and ships as a container.

**Scope**

- **Repo.** `git init`, the Go module, the layout from DESIGN §19, and a Makefile with `build`, `test`, `lint`, `check`, `run` and `dev-up` targets. Also a `golangci-lint` config, and GitHub Actions CI that runs build, test, lint and `govulncheck`.
- **Config.** The schema skeleton and strict YAML decoding. Expansion of `${VAR}`, `${VAR:-default}` and `${file:…}`, plus `include:` globs. Validation that reports every error with its path, the immutable `Snapshot`, and `switchyard config validate`.
- **Server.** Public and admin listeners. Middleware for UUIDv7 request IDs, panic recovery, header and body limits, and the access log. `/healthz` and `/readyz` on the public listener, `/metrics` on the admin listener, and graceful shutdown.
- **Telemetry.** JSON `slog` output with the redacting handler, and a Prometheus registry with build info and HTTP metrics.
- **Packaging.** A multi-stage Dockerfile (distroless, static, non-root), and `deploy/compose.yaml` with the dev dependencies: two Redis instances and Postgres.
- **Docs.** A README with a developer quickstart. DESIGN and PLAN committed.

**Acceptance**

- [x] `make check` passes locally. *CI is unverified until the repo is pushed.*
- [x] `switchyard serve -c configs/quickstart.yaml` starts. `/healthz` returns 200, `/readyz` returns 200 with the config version, and `/metrics` is served only on the admin listener.
- [x] A config with three deliberate mistakes (an unknown key, a bad reference and a missing env var) fails `config validate`, which lists all three with their paths and exits non-zero.
- [x] On SIGTERM, readiness starts failing immediately, a slow in-flight request still completes within `shutdown_grace`, and the process exits 0.
- [x] Every log line for a request carries `request_id`, and a test proves configured secrets never appear in log output.
- [x] The container image builds, runs as non-root, and is ≤ 40 MB.

**P0 outcome.** All criteria are met locally. An independent security review and a correctness review found 17 issues. 16 are fixed with regression tests. The 17th, pinning CI actions and base images to digests, is deferred until the repo has a remote and Dependabot. The image is 4.6 MB and runs as UID 65532. Total test coverage is 91%.

## P1: Transparent OpenAI-compatible proxy

**Goal:** an OpenAI SDK pointed at Switchyard behaves exactly as if it were talking to an OpenAI-wire upstream directly.

**Scope**

- **Canonical types.** The `schema` package: lossless Chat Completions request, response and chunk types that keep unknown fields, plus validation and extraction of the capabilities a request needs.
- **Endpoints.** `POST /v1/chat/completions`, both non-streaming and streaming over SSE, and `GET /v1/models`.
- **`openai` adapter.** Serves OpenAI and any OpenAI-compatible upstream, with a separate HTTP transport per provider and timeouts for connect, first token, idle and total.
- **Model mapping.** A minimal mapping from model name to provider in config, which grows into the catalog in P2.
- **Auth.** Tenants and keys defined in config and stored as SHA-256 hashes, plus `switchyard keys generate`. Every gateway error uses the OpenAI error envelope.
- **Streaming.**
  - Commit on the first upstream event and flush after every chunk.
  - Cancel the upstream when the client disconnects.
  - Always request `stream_options.include_usage` upstream, and forward the usage chunk only if the client asked for it.
- **Fake upstream** in `test/fakeupstream`: a scriptable OpenAI-wire server with configurable latency, TTFT, errors and mid-stream drops.
- **Conformance suite** in `test/conformance`, using the official `openai-go` SDK.
- **Observability.** Access-log fields, plus metrics for requests, durations, upstream outcomes, TTFT and gateway overhead.

**Acceptance**

- [x] The conformance suite passes for plain chat, streaming, tool calls (including parallel tool calls while streaming), JSON mode, `n > 1` and stop sequences. The SDK reports gateway errors (400, 401, 404, 429) the same way it reports OpenAI's: same status, `type` and `code`.
- [x] Non-streaming responses from an OpenAI-wire upstream pass through semantically identical, unknown fields included (golden comparison).
- [x] A client disconnect mid-stream cancels the upstream request within 100 ms, verified against the fake.
- [x] Usage is captured for every streaming request, and clients that didn't ask for `include_usage` don't receive the usage chunk.
- [x] Overhead benchmark (`make bench-overhead`): p99 added latency ≤ 5 ms with 100 concurrent non-streaming requests against a zero-latency fake upstream, on a single machine. The numbers are recorded in `test/load/RESULTS.md`. *Restated from concurrency 200 on 2026-11-11. At 200, the load generator, the fake and the gateway saturate one machine's CPU (8–10.5 ms p99 added), while Switchyard's own processing stays ≤ 0.25 ms p99. That run stays in RESULTS.md as a reference number. Off-box measurement at high load is part of P7's 1,000 req/s criterion.*
- [ ] The opt-in live smoke test (`make smoke`) works against one real OpenAI-compatible provider using your key. *Not verified: no provider key on this machine. The test skips cleanly.*

**P1 outcome.** Independent security and correctness reviews found 11 issues, and all are fixed with regression tests. They included:
- an unauthenticated slow-body attack that pinned connections (high);
- stalled request bodies and responses;
- upstream keep-alive connections discarded after every stream;
- 401s missing from the request metric.

The access log and completion log are now one line per request (DESIGN §15.1). Total test coverage is 91%.

## P2: Catalog and multi-provider adapters

**Goal:** one API across OpenAI, Anthropic, Gemini, OpenAI-compatible hosts and self-hosted servers, where a request is only ever sent to a deployment that can honor it.

**Scope**

- **Catalog.** Models, deployments, prices, capabilities, context windows, quality priors, tags, latency hints and aliases, with validation and `switchyard catalog lint`. An initial curated catalog whose prices are checked against the providers' pricing pages, with each source link and check date recorded.
- **Anthropic adapter.** Every mapping in DESIGN §6.2, including full streaming translation of text and tool-call argument deltas and of usage, plus error mapping (including 529).
- **Other providers.**
  - Gemini through Google's OpenAI-compatible endpoint.
  - Together, Fireworks, vLLM and Ollama through the `openai` adapter, with capabilities declared per deployment.
- **Routing basics.**
  - Requirement extraction drives deployment filtering, and `drop_unsupported_params` is honored.
  - A pinned model is served by its cheapest deployment. `model@provider` pins the provider too.
- **Endpoints.** `POST /v1/completions`, served natively or through the chat shim, and `POST /v1/embeddings`, which may change provider but never model.
- **Fixtures.** A fixture recorder (`make record-fixtures`, opt-in with your keys). Until it has been run, fixtures are handcrafted from provider documentation.

**Acceptance**

- [x] The P1 conformance suite passes unchanged against the Anthropic adapter, using a fake Anthropic upstream that replays fixtures, streaming tool calls included.
- [x] Golden tests cover every row of the Anthropic mapping table: requests, responses, stream events, errors and usage.
- [x] A request that needs a capability a deployment lacks is never sent there. Examples: `n = 2` on Anthropic, images on a text-only model, temperature 1.5 on a model limited to 1.0. It goes to a capable deployment instead, or fails with a 400 that names the reason.
- [x] A model offered by two providers is served by the cheaper one, and `model@provider` pins the other.
- [x] `/v1/completions` works against a chat-only deployment through the shim, marked by `X-Switchyard-Shim: chat`. Legacy parameters the shim can't honor (`echo`, `suffix`, `logprobs`) return 400.
- [x] `/v1/embeddings` never switches to a different model.
- [x] `catalog lint` flags missing prices, quality values outside [0, 1], unknown providers and duplicate IDs.

**P2 outcome.**

- **Conformance through Anthropic:** the P1 conformance suite runs through the binary against a fake Anthropic upstream. Two skips are named and inherently OpenAI-only (unknown request fields and unknown response fields), and n > 1 is asserted as `no_eligible_model`.
- **Catalog:** 11 models across OpenAI, Anthropic, Gemini (compat endpoint) and Together. Prices were verified on 2026-11-11 against the providers' official pricing pages. The self-hosted entry is commented out until the operator supplies an amortized price.
- **New capabilities:** research found `sampling` and `forced_tools`.
  - Several current models reject temperature/top_p or a forced tool_choice.
  - Missing `sampling` always drops temperature and top_p.
- **Capability definition:** `json_schema` means native structured output.
- **Reviews:** independent security and correctness reviews found 11 issues. All are fixed with regression tests. The main ones:
  - a JSON-escaped provider key slipping past the echo guard (high);
  - base64 images counted as text tokens (high);
  - case-folded JSON keys hiding an image from the vision filter.
- **Overhead regression check:** borderline on this machine. The c100 run measured 4.8–5.3 ms p99 added at load averages of 6–21, and A/B runs against the P1 binary under the same load measured the same. Re-check on a quiet machine.
- **Follow-ups:**
  - strict tool `input_schema` is not transformed for Anthropic yet;
  - long-context price tiers and cache-write token accounting are Phase 4.

## P3: Reliability (retries, fallback, circuit breakers)

**Goal:** retries and fallbacks absorb provider failures without causing retry storms, and a stream is never corrupted.

**Scope**

- **Failure handling.**
  - The error taxonomy (DESIGN §14.1).
  - Retries: exponential backoff with full jitter, honoring `Retry-After`, within a per-deployment retry budget.
  - Plans with fallback chains that prefer provider diversity.
  - Circuit breakers per deployment, and cooldowns after a 429.
- **Limits.** Deadline propagation, and per-deployment `max_concurrency` with spillover.
- **Streaming.** Optional SSE keep-alives.
- **Visibility.** The `X-Switchyard-Attempts` header and upstream request IDs, metrics for retries, fallbacks and breakers, and `/admin/v1/providers`.

**Acceptance** (all tested against scripted fake upstreams)

- [x] When the primary returns 503, the fallback serves the request and the client sees 200. Headers and logs show the chain.
- [x] A 429 with `Retry-After: 1` is retried after at least 1 s when the deadline allows. Otherwise the next candidate is tried immediately.
- [x] A 400 is never retried or failed over: exactly one upstream call is made.
- [x] Refusals and content-filter responses are never retried on another provider.
- [x] Nothing is retried after the first byte has been sent. If the upstream drops mid-stream, the client's stream ends with an error event that the SDK raises.
- [x] A breaker opens after the configured number of failures, traffic shifts away, and a half-open probe restores it.
- [x] Total request time never exceeds the deadline by more than 50 ms.
- [x] In a full-outage simulation, retries stay within the retry budget, with no amplification beyond the configured ratio.
- [x] When a self-hosted deployment reaches `max_concurrency`, traffic spills over to the next cheapest deployment.

**P3 outcome.**

All nine criteria pass. Each has its own test that runs the real binary against scripted fake upstreams.

Independent security and correctness reviews found 9 issues, and all are fixed with regression tests. The main ones:

- A slow-reading client could trip a deployment's circuit breaker for every tenant. The idle timer now measures only time spent waiting on the upstream.
- Long non-streaming generations hit the first-token timeout and triggered repeated, billed retries. Non-streaming calls are now bounded by the total timeout, and a total timeout is never retried on the same deployment.
- An Anthropic-side translation limit stopped fallback to other providers.
- A panic could leak concurrency slots and half-open probe slots.

The rules that came out of the fixes:

- A half-open probe is released, and the breaker closed, at the first event.
- Genuine upstream failures after the first event still count toward the breaker.
- A total timeout or a slow client after the first event does not count.

Overhead is about +0.1 ms p99 against P2, measured alternating with the P2 build. The noisy machine fails the 5 ms gate for both builds.

## P4: Cost accounting, ledger and budgets

**Goal:** every request has an exact cost on record, and budgets are enforced without overshoot.

**Scope**

- **Cost.** A calculator covering every token class with snapshotted prices, usage normalization across providers, and estimation when usage is missing.
- **Ledger.**
  - Usage events go through an asynchronous batched sink.
  - The Postgres sink has embedded migrations and monthly partitions; there's also a memory sink.
- **Reporting.**
  - The tenant-scoped reporting API and the admin usage API, grouped by day, model, provider, key, tag, profile or cache status.
  - `X-Switchyard-Tags` for cost attribution.
- **Budgets.** Scopes and windows; Lua scripts for admission and settlement; the soft-threshold hook; the `block` and `notify` actions; `fail_mode`.
- **Visibility.** Cost and token metrics, and the `X-Switchyard-Cost-Usd` header.
- **Savings fields.** Recorded from the start. Until P5 adds `auto` and observe mode, the baseline is the requested model.

**Acceptance**

- [x] For each provider, fixture requests produce costs equal to hand-computed decimals, including cached input and cache writes.
- [x] Over a test run, the sum of ledger costs equals the `cost_usd_total` metric to within 1e-6.
- [x] With 1,000 concurrent requests against a small budget and a fake upstream that reports exactly the estimated usage, final spend never exceeds the limit. When usage is under-estimated, the overshoot is at most the sum of the admitted requests' under-estimates. Rejected requests get `429 budget_exceeded` with `Retry-After`.
- [x] Stopping Postgres for 60 s under load fails no requests. Queued events land after recovery, and an overflow (forced with a tiny queue in the test) increments the drop counter.
- [x] Reports return correct aggregates for seeded data. Tenant A can't read tenant B's usage, verified with both API tests and store-layer tests.

**P4 outcome.**

- **Exact cost per request.** Every request has an exact cost on record. Costs are computed in femto-USD from the catalog's decimal prices and stored as NUMERIC in Postgres. They are returned in `X-Switchyard-Cost-Usd` and in the tenant and admin usage reports.
- **Budgets.**
  - 1,000 concurrent requests against a budget with room for 50 admitted exactly 50, on both memory and Redis budgets.
  - With under-estimated usage, the overshoot equals the sum of the under-estimates, as designed.
- **Postgres outage.** A 66-second Postgres outage under load lost no requests and no events.
- **Review fixes.** Independent security and correctness reviews found 8 issues, and all are fixed with regression tests. Two more fail-open issues came from integration. The fixes:
  - **Cancelled requests:** a request the upstream received but never finished is now charged its admitted estimate. Before, it was free, which let a client bypass a blocking budget by disconnecting.
  - **Broken streams:** a stream that broke mid-way under-counted output; output is now estimated.
  - **Multi-output requests:** `n`, `best_of` and multi-prompt requests are now counted in the budget estimate.
  - **Unpriced deployments:** these are now refused by an exhausted blocking budget.
  - **Usage reports:** reports can no longer stall other tenants or starve the ledger writer. `group_by` is capped, and reports use a separate connection pool with per-tenant limits and a statement timeout.
  - **Redis outages:** with fail-open budgets, a Redis outage no longer fails readiness. A 5-second circuit stops a dead Redis from adding 1–2 s to every request.
- **Overhead.** The bench is noisy on this machine, so the 5 ms p99 gate fails for both builds. Throughput and p50/p90 improved compared with P3.

## P5: Cost-aware routing, quality scoring and the rule engine

**Goal:** each request goes to the cheapest deployment that meets its requirements, the decision can be explained, and the savings are measured.

**Scope**

- **Policies.** The full policy model from DESIGN §13, first-match rules, and header tightening.
- **Profiles and virtual models.** Profiles (constraints plus an objective), `auto` and `auto:<profile>`, and aliases exposed as virtual models in `/v1/models`.
- **Quality.** The heuristic assessor (signal weights in config) with client hints, the estimator from DESIGN §10.4, and the latency tracker (EWMAs seeded from the catalog).
- **Router.** Filters, estimates, soft checks with relaxation, ranking, and the plan.
- **Modes.**
  - Substitution modes `pinned` and `equivalent`.
  - `routing_mode: observe`.
  - Downgrading to the soft profile when a budget's soft threshold is crossed.
- **Savings and explainability.**
  - Savings against the baseline, broken into routing, cache and overhead.
  - The explain endpoint and the `switchyard route explain` CLI.
  - Route metrics and log fields.

**Acceptance**

- [x] Table-driven router tests show three things: the chosen deployment satisfies every hard constraint, no cheaper eligible deployment exists in the same preference tier, and every exclusion carries the correct reason.
- [x] A property test over random catalogs and requests checks the first two invariants.
- [x] Headers can tighten the policy but never loosen it. Requests for a denied model, a higher cost cap or a disallowed profile are ignored with a warning header, or rejected.
- [x] On a committed sanity set of about 100 labeled prompts, at least 80 % land in their labeled difficulty band. Test output lists the misclassified prompts for tuning.
- [x] Mixed-workload demo (`make demo-routing`): with `auto:balanced`, easy prompts go to the cheap tier and hard ones to stronger tiers, and the usage API reports savings against the baseline.
- [x] In observe mode, 100 % of responses come from the requested model (or the baseline for `auto`), and projected savings are reported separately.
- [x] Routing adds ≤ 1 ms at p99 with a 200-deployment catalog, measured by a benchmark.
- [x] `switchyard route explain` (offline) and the explain endpoint agree, given the same input and snapshot.
- [x] Crossing a budget's soft threshold switches to the soft profile, and the switch is visible in explanations and metrics.

**P5 outcome.**

All nine criteria pass.

**Routing demo** (`make demo-routing`, 90 prompts from the sanity set as `auto:balanced`):
- all 30 easy prompts went to the cheap tier;
- 21 of the 30 hard prompts went to the strong tier;
- cost came out 58% below sending everything to the strong model.

**Supporting measurements:**
- The quality assessor puts 99 of 105 labeled prompts in their band.
- A routing decision over 200 deployments takes about 72 µs (p99 about 0.2 ms).
- Observe mode serves only the requested or baseline model while reporting projected savings separately.

**Review fixes.** Independent security and correctness reviews found 12 issues. All are fixed with regression tests.
- **Rule layering.** Rules are split into two layers so that prompt content can't skip a cost cap. Governance rules match only on trusted facts and set anything. Quality rules match on content or hints and may only set `min_quality` and `prefer`.
- **Per-model token ratio.** Auto routing now applies each model's `token_ratio`; before, cost caps and budgets could be underestimated by up to 10×.
- **Embeddings** now obey cost caps.
- **Quality header clamp.** `X-Switchyard-Min-Quality` is clamped to the caller's allowed profiles and to any soft downgrade.
- **Rule profiles** now override the client's choice.
- **Exact cost caps.** Caps are exact, in nano-USD.
- **Offline explain** no longer needs production secrets.

**Overhead.** P5 adds roughly 0.5 ms p99 at the gateway level on this loaded machine, and both builds miss the 5 ms gate there. The routing step itself is about 0.09 ms; profiling puts most of the CPU in the synchronous access-log write, which P7 addresses.

## P6: Exact and semantic caching

**Goal:** repeated and near-repeated requests are served from cache, safely.

**Scope**

- **Exact cache.**
  - Canonical key derivation, with tenant, key and end-user scopes and namespace versions.
  - Stored in Redis with TTLs, a size cap, opt-outs and `deterministic_only`.
- **Streaming and coalescing.** Stream replay, aggregate-then-store for streamed responses, and singleflight coalescing.
- **Semantic cache.**
  - An embedding client that uses the catalog's embedding deployment.
  - The partition fingerprint, and a Redis query-engine index with a versioned name.
  - The similarity threshold and a timeout that fails open.
- **Operations.** Memory implementations, the purge API, and cache savings attribution.
- **Visibility.** Cache metrics including similarity histograms, and embedding cost recorded as overhead in the ledger.

**Acceptance**

- [x] Key tests: identical requests get the same key, and every output-affecting field changes it, while `stream` and `user` don't. Different tenants never share entries.
- [x] An exact hit takes ≤ 5 ms at p99 with local Redis, and the ledger shows a cost of 0 with full baseline savings.
- [x] A streaming client receives a replay that the `openai-go` SDK parses into the same final message as the original response.
- [ ] Semantic cache: a committed paraphrase set hits at the default threshold with the default embedding model, and a committed near-miss set (the same question about different entities) doesn't.
- [x] With Redis stopped, requests still succeed, cache errors are counted, and the added latency is at most the lookup timeout.
- [x] 100 identical concurrent non-streaming requests make exactly 1 upstream call.
- [x] Purging removes all of one tenant's entries (by bumping the namespace version) without touching other tenants.

**P6 outcome.**

Six of the seven criteria pass. The semantic criterion passes offline but has not yet run against a real embedding model.

**Keys.**
- Identical requests share a key, and each of 27 output-affecting fields changes it; `stream`, `user`, `metadata`, `store` and `service_tier` don't.
- Tenants, keys and users are isolated end to end through the binary.
- On every hit (exact, semantic or coalesced), the entry's deployment must also pass the requesting key's own policy before it is served.

**Exact hits** (`make bench-cache`, the real Redis 8 cache instance through Colima, 20,000 hits per level, 3 runs):

| Concurrency | p99 |
|---|---|
| 1 (the gate) | 1.65–2.67 ms |
| 8 | 1.8–4.5 ms |

- The ledger records a hit at cost 0 with its full baseline cost as cache savings, and memory and Postgres agree.

**Streaming replay.** The openai-go SDK reassembles a replayed stream into the original message, both for content and for parallel tool calls, after either a streamed or a non-streamed miss.

**Semantic cache.**
- The committed sets hold 48 paraphrase pairs and 48 near-miss pairs.
- With scripted embeddings, every paraphrase hits and no near miss does, both offline and through the binary.
- The real-model check is `make semantic-eval`. It needs an embedding deployment, either an OpenAI key or a local Ollama or TEI model, and hasn't been run.

**Redis down.**
- With a hung cache Redis, requests succeed, adding about the 25 ms lookup timeout, and the errors are counted.
- With the Redis container stopped mid-run, every request succeeds as a counted miss, and caching resumes after a restart.

**Coalescing.** 100 identical concurrent requests make 1 upstream call.

**Purge.** Purging a tenant removes its exact and semantic entries and leaves other tenants' entries in place, in both memory and Redis.

**Review fixes.** Independent security and correctness reviews found no cross-tenant leak, no cached errors and no logged content. Every finding listed here is fixed with a regression test.
- **Policy check on hits.** Hits bypassed the requesting key's policy; now every hit is checked against it (allow, deny, `require_tags`, pinned model).
- **Dropped parameters.** Hits now replay the dropped-parameters header.
- **Embeddings.**
  - They obey policy filters, both at validation and at runtime.
  - They count against budgets, and the semantic layer is skipped while a budget is exhausted.
- **Cache keys.**
  - Budget-downgraded answers aren't cached.
  - `auto` keys include the quality, TTFT and cost constraints set by headers.
- **Robustness.**
  - Stream aggregation is bounded in raw bytes.
  - The in-memory semantic index honours its timeout and no longer serializes lookups.
  - The database-0 check can't be bypassed with `?db=`.
  - Redis socket timeouts no longer cap the configured lookup timeouts.
  - In-memory caches are bounded at 256 MiB.

**Overhead.**
- With caching off, the miss path is within noise of the previous build.
- With the exact cache on and every request missing, it adds about 0.15 ms p50.
- The 5 ms p99 gateway gate (`make bench-overhead`) still fails on this machine for every build. That's the access-log write, which P7 addresses.

---

## P7: Production hardening and v0.1

**Goal:** something you can run in production and hand to people who self-host.

**Scope**

- **Tracing.** OpenTelemetry over OTLP, with W3C propagation and GenAI attributes.
- **Limits.** Per-key rate limits (GCRA) and caps on concurrent streams.
- **Config and admin.** Hot reload, through SIGHUP and the admin endpoint, and admin hardening.
- **Security review** against DESIGN §17: redaction, limits, header allow lists and TLS options.
- **Operations kit.**
  - A Grafana dashboard and Prometheus alert rules.
  - The full `compose.yaml`: gateway, two Redis instances and Postgres, with optional Prometheus, Grafana, Jaeger and TEI.
- **Load testing.** Load tests and a 1-hour soak test.
- **Docs.** Operator docs: a quickstart, the config reference, and a runbook that covers the degraded modes.
- **Release.** GoReleaser producing multi-arch binaries and images, checksums and an SBOM.

**Acceptance**

- [ ] On a fresh machine, following the README, `docker compose up` plus one provider key gives a working gateway in under 5 minutes.
- [x] A single trace shows the auth, cache, route, upstream-attempt and usage spans for a request.
- [x] An invalid reload is rejected and the old config keeps serving. A valid reload takes effect without dropping in-flight streams.
- [x] Over a 1-hour soak at target load, memory and goroutine counts stay flat, and the error rate matches the injected upstream error rate.
- [x] The overhead SLO holds at 1,000 requests/s on documented hardware: p50 ≤ 2 ms and p99 ≤ 10 ms.
- [x] Rate limits are enforced across two replicas that share Redis.
- [x] `govulncheck` is clean, the image runs as non-root with a read-only root filesystem, and an automated test confirms no secrets appear in logs.
- [x] The v0.1.0 release artifacts are tagged. *Tagged `v0.1.0` on 2026-11-19; the artifacts build locally (`make release-snapshot`). The release workflow ran on the pushed tag and published the GitHub release and the images at `ghcr.io/itszarmik/switchyard`.*

**Outcome (2026-11-19)**

**Fresh machine.** The working tree was copied without `.git`, binaries or `.env`, then the README was followed literally: `init.sh` with a fake OpenAI key, then `docker compose up`, with a test-only override pointing the provider at a containerised fake upstream. The first successful `/v1/chat/completions` came 13 s after `up` with the image layers cached, and 37 s with `docker compose build --no-cache`. Base images and the Go module cache were cached. A cold pull of about 540 MB plus a cold compile is estimated at 2–3 minutes but wasn't measured, and a real provider key wasn't used, so the box above stays unticked.

**Tracing.** `TestTraceSpanTree` runs the binary against a fake OTLP/HTTP collector that decodes the protobuf. One chat request, with the exact cache, a rate limit and a budget, gives one trace whose root has the children `auth`, `ratelimit`, `policy`, `cache.exact`, `route`, `budget.admit`, `upstream.attempt` and `usage.record`, with GenAI and `switchyard.*` attributes and no content. A semantic request adds `cache.semantic` with `embed` and `search`. The same tree showed in Jaeger 2.23 through `make compose-up PROFILES=observability`.

**Reload.** Conformance and app tests cover:
- a stream in flight across a reload;
- invalid reloads, by SIGHUP and through the admin endpoint;
- key rotation and the `restart_required` report;
- admin-token changes;
- rate-limit changes that apply at once;
- a reload rejected after staging, which leaves nothing behind;
- a reload between authentication and the gateway, which refuses a revoked key.

**Soak.** 1 hour at 1,000 req/s, in Redis mode. The key rate limit and stream cap were set but never reached, and tracing was on at `sample_ratio: 1`. Workload: 3.6 M requests, 10% cacheable repeats, 20% of the rest streaming, 2% injected upstream 500s.
- Goroutines: median 237 → 238.
- RSS peak: 230 → 244 MiB (+6.2%).
- GC goal: median 205 → 210 MiB (+2.4%), rising to 223 MiB in the last 10 minutes as the machine's load average climbed past 8.
- Errors seen by clients: exactly the 64,727 injected.
- Spans: 31.3 M exported, 0 dropped.
- Log lines dropped: 0.
- Rate-limit store errors: 18, served under `fail_mode: open` (16 requests, 2 streams). Refusals: 0.

A 10-minute memory-mode smoke also passed.

**SLO.** `make bench-slo` ran 1,000 req/s open loop on an Apple M5 (10 cores, 16 GiB, macOS 26.4.1, recorded in test/load/RESULTS.md), with the rate limit, stream cap and full tracing on.
- Three runs: added p50 0.26–0.29 ms, p99 1.0–4.5 ms, zero errors.
- Before the tracing and rate limits were added to the hot path: p50 about 0.3 ms, p99 0.9–1.9 ms, with one run flagged as a machine stall.

The closed-loop `make bench-overhead` 5 ms gate still fails on this shared machine for every build, HEAD included. The machine saturates at about 50 k req/s.

**Two replicas.** `test/integration/ratelimit_test.go` runs two binaries on one real Redis.
- **Shared request rate:** requests alternating between the replicas are limited in total, not per replica, with the expected `Retry-After`.
- **Shared stream cap:** a stream held on one replica makes the other answer 429.

**Security.**
- **govulncheck:** clean.
- **Image (`make docker-check`):** 24.4 MB uncompressed, UID 65532, healthy with `--read-only --cap-drop=ALL --security-opt=no-new-privileges`.
- **Secret scan:** `TestNoSecretsLeak` covers logs, the access log, audit lines, CLI output, metrics, reload responses and the exported spans, including after key and admin-token rotation.
- **Headers:** a conformance test checks that only allow-listed client headers reach upstreams and that the client's `Authorization` never does.

**Release.** `make release-snapshot` builds 4 archives (linux and darwin, amd64 and arm64), checksums and CycloneDX SBOMs. The CI and release workflows are pinned by SHA. Both ran on GitHub on 2026-11-19: CI's first run exposed a Linux-only failure in a P3 conformance test (`TestReliabilitySlowReader` shrank the client's receive buffer so far that Linux couldn't deliver the stream in time); after the fix, CI and the release passed, publishing the v0.1.0 release and the images at `ghcr.io/itszarmik/switchyard`.

**Review fixes.** Independent security and correctness reviews found:
- **critical:** 1, a rejected reload changing the live health tracker;
- **high:** 3, including a reload window in which a request that authenticated on the old keyring could run with no budget on the new snapshot, and a soak that didn't exercise P7's machinery;
- **medium:** 13;
- **low:** 12.

Each is fixed, with a regression test where it was code.
- **Reload.**
  - Staging has no side effects.
  - The gateway refuses callers its snapshot doesn't know.
- **Admin.**
  - `admin_token` must be at least 32 characters with no whitespace.
  - Admin failures are rate limited.
  - The admin listener serves health routes.
- **Auth-failure guard:** atomic per address.
- **Tracing.**
  - Our own span processor counts queue-full drops.
  - Only `traceparent` goes upstream.
- **Logging and shutdown.**
  - Audit lines are never dropped.
  - The ledger is flushed before tracing, within one shutdown bound.
- **Supply chain.**
  - Actions are pinned by SHA, and images by digest.
  - The release runs in split jobs.
- **Self-hosting.**
  - The compose config moved to a directory mount (`deploy/config/`).
  - The managed Redis and Postgres URLs now reach the container.
  - The TEI setup validates.
  - The breaker alert clears.
  - The runbook commands work as written.
- **Tests.**
  - The soak and the SLO now run with a production-shaped config.
  - The soak's error gate is exact.

## P8: Quality feedback loop (the first post-MVP phase)

**Goal:** replace hand-set quality priors with measurements, and verify that the savings don't cost quality.

**Scope**

- **`switchyard eval`.**
  - Runs prompt sets against candidate models and has an LLM judge compare each answer pairwise with a reference model.
  - Produces a per-category quality estimate with confidence intervals and writes it to a catalog overrides file.
- **Shadow sampling.** An opt-in sampling rate and a budget cap; the calls run asynchronously and are judged offline.
- **Feedback.** `POST /switchyard/v1/feedback`.
- **Tuning and reporting.** Fitting the assessor's weights on labeled data, and a quality report.

**Acceptance**

- [x] Running eval on a provided prompt set produces a report and an overrides file, and the overrides change routing in a demonstrable way.
- [x] Shadow sampling never exceeds its budget, and its results join to ledger rows.
- [x] For categories with enough shadow data, observe-mode projected savings can be shown as verified.

**P8 outcome.**

All three criteria pass against fake upstreams. No real provider has been called yet.

**Eval demo** (`make demo-eval`):
- A scripted judge rejects the small model on coding prompts.
- `eval run` judged 210 pairs on the 105-prompt starter set, spending $1.67 under a $2 cap.
- `eval fit` measured the small model's coding Q at 0.00, against its prior of 0.85, and wrote 10 overrides.
- With those overrides included, the small model's share of 26 coding prompts falls from 100% to 12%, and the mid tier's rises from 0% to 88%.

**Shadow budget.**
- At sample rate 1.0 and a 0.05 USD daily budget, 60 concurrent requests stay within budget: $0.0455 spent, 36–40 judged, the rest dropped and counted.
- This holds both with the memory ledger and with Postgres plus Redis.
- Every `shadow_evals` row joins to a usage event.
- Client status and latency are unaffected.

**Verified savings.**
- In observe mode with shadow sampling, a category the judge accepts (15 of 15, Wilson lower bound 0.85) is reported as verified, with its savings in `verified_savings_usd`.
- A category the judge rejects stays unverified.
- Projected totals are never replaced.

**Statistics.**
- Q is the maximum-likelihood fit of P(acceptable) = 1 − d·(1 − Q), with a 90% bootstrap interval from 1000 seeded resamples.
- Verification uses the 90% Wilson lower bound against `verified_min_samples` and `verified_min_pass_rate`.

**Review fixes.** Independent security and correctness reviews found no content leak and no budget overrun. Every finding listed here is fixed with a regression test.
- **Eval cost cap.** A judge call that failed without usage counted as $0, and the estimate ignored images. Both are fixed: such calls are now charged at their estimate, and images are counted at 1,600 tokens each. Each answer is admitted together with its judge calls. The cap applies per invocation, and the CLI now says so.
- **Enforce-mode sampling** now samples only routed or substituted requests. Pinned requests are no longer judged against the policy baseline.
- **Judge validation** checks the exact judge deployment that will be pinned against every sampling policy.
- **Observe-mode comparison** drops the parameters the router dropped, and strips `store`, `metadata` and `user`.
- **Incremental shadow reservation.** Each upstream call is reserved just before it is made, and the judge has its own 256-token output cap. At a 0.05 USD budget this raised the judged share from 1 of 60 to about 38 of 60.
- **Robustness fixes:**
  - the shadow queue is bounded in bytes;
  - resume tolerates a torn last line;
  - the judge's delimiter escaping is case-insensitive, and the parser takes the last verdict;
  - the memory ledger looks feedback up through an index.

**Open.**
- A live sanity check of judge quality and a real `make eval-live` run both need provider keys.
- The bench's 5 ms p99 gate still fails on this machine, for both HEAD and P8. P7 addresses it.
- `switchyard catalog lint` will flag the shipped prices as stale from 2027-02-10.

---

## P9: Helm chart for Kubernetes

**Goal:** the high-availability tier of DESIGN §18.1, installable with one `helm install`: at least 3 replicas, autoscaling, and Redis and Postgres you already run.

**Decisions (2026-11-20)**

- **Bring your own state.** The chart deploys only the gateway. Redis (separate instances for cache and state, or one for both) and Postgres are given as URLs, from values or from an existing Secret. No database subcharts.
- **Tested on kind.** The local and CI install tests run on a throwaway kind cluster with in-cluster Redis and Postgres deployed by the test, not by the chart.

**Scope**

- **Chart** at `deploy/helm/switchyard`: a Deployment, Service, ConfigMap (config and catalog), ServiceAccount, PodDisruptionBudget, HorizontalPodAutoscaler, and optional NetworkPolicy, ServiceMonitor and PrometheusRule (the alerts from `deploy/prometheus/alerts.yml`). A `values.schema.json` and a `helm test` hook.
- **Secrets.** Provider keys, the admin token, API key hashes and the database URLs come from a Secret the chart creates or one you name. They never appear in the ConfigMap; the config refers to them as `${VAR}`.
- **Config changes.** The rendered config is the switchyard YAML from values. A changed config rolls the pods (a checksum annotation), so restart-only fields apply too.
- **Shutdown.** `terminationGracePeriodSeconds` is derived from the config as `shutdown_delay + shutdown_grace + 15s`. `shutdown_delay` defaults to a few seconds on Kubernetes so endpoints are removed before the listener closes.
- **Hardening.** Non-root, read-only root filesystem, no capabilities, no privilege escalation, `RuntimeDefault` seccomp, no service-account token: the pod passes Pod Security "restricted".
- **Probes and metrics.** Liveness and readiness on the admin listener's `/healthz` and `/readyz`; `/metrics` scraped there. The admin listener is not exposed by the Service unless asked.
- **Docs and automation.** `docs/kubernetes.md` (install, values, upgrades, sizing, troubleshooting), `make helm-lint` and `make helm-test`, a CI job, and the packaged chart attached to each GitHub release.

**Acceptance**

- [x] `helm lint --strict` passes, and the manifests rendered from the default values and from a full example pass `kubeconform` against the supported Kubernetes versions. *In CI on 2026-11-21: 9 resources (default values) and 13 (full example) valid against Kubernetes 1.30, 1.35, 1.36 and 1.37, none skipped. The first CI run validated nothing (kubeconform skips files without a .yaml name); `make helm-lint` now fails if no resources are validated.*
- [x] The schema rejects invalid values (for example no admin token or Secret, replicas below 1, a malformed duration), with a clear message.
- [x] On kind, `helm install` with 3 replicas against in-cluster Redis and Postgres becomes ready, `helm test` passes, and a chat request through the Service, to a fake provider, returns 200 and is recorded in the Postgres ledger.
- [x] Rate limits are shared across the replicas: a key's limit holds however requests spread over the pods.
- [x] `helm upgrade` with a changed config rolls the pods without a failed request under steady load, including a stream in flight.
- [x] The pods run in a namespace that enforces Pod Security "restricted", and no secret value appears in any rendered ConfigMap or in the pod spec.
- [x] CI runs the lint, schema and kind install tests on every push, and the v0.2.0 release workflow attaches the packaged chart. *The CI `helm` job (lint, kubeconform, render tests, kind install) passes on GitHub since 2026-11-21. The v0.2.0 release (2026-11-21) ran the same checks in its read-only job and attached `switchyard-0.2.0.tgz`.*

**Outcome (2026-11-20)**

**Built.** The chart (`deploy/helm/switchyard`, chart 0.2.0, Kubernetes ≥ 1.30) with a schema, a commented values file, a recursive config merge (maps merge, lists and scalars replace, `null` removes a default), the derived grace period, checksum rolls, a PDB, an optional HPA, NetworkPolicy (on by default), ServiceMonitor and PrometheusRule (the 13 alerts), and a `helm test` hook that uses the gateway image. Bundled copies of the catalog and the alerts are checked against their sources by a test. `docs/kubernetes.md` covers install, managed Redis and Postgres, the private image, upgrades, sizing, monitoring and troubleshooting. A standalone fake provider (`test/fakeupstream/cmd/fakeupstream`) serves the cluster tests.

**Kind e2e** (`make helm-test`, one fresh cluster, 123 s for the test):
- The chart namespace enforces Pod Security "restricted" and rejects a non-compliant pod; `helm install --wait` with 3 replicas is ready in about 7 s, and `helm test` passes straight after.
- A chat request to the fake returns 200 and its row is in the Postgres ledger.
- Through a NodePort, 30 requests are served by all 3 pods (11, 10, 9).
- One key at 1 request a minute with a burst of 9: 90 requests in 26 ms allow exactly 10 and refuse 80 with 429, spread 24–33 per pod (limits per replica would have allowed 30).
- A config-change upgrade under load: 450 requests at 100 ms intervals, 0 failed; 3 of 3 long streams crossed their pod's SIGTERM and completed; every pod replaced.
- A bad-config upgrade with `--rollback-on-failure` fails and rolls back in 41 s; the old pods stay ready on the old config and serve.
- The default NetworkPolicy: from another namespace port 8080 answers and 9090 times out; 9090 answers from the release's namespace.
- Turning autoscaling on keeps the 3 pods.

**Render tests** (`make helm-lint`): sentinel secrets appear only in Secrets, never in ConfigMaps, annotations or the pod spec; the rendered config loads with the gateway's own loader; hardening, the grace derivation, checksum rolls, the schema and template refusals, and the NetworkPolicy.

**Review fixes.** Independent security and correctness reviews found 0 critical, 3 high, 6 medium and 12 low issues, all fixed:
- **Secrets in errors.** A schema `pattern` made Helm print a rejected admin token; the format checks moved into the template, whose errors name the key only.
- **Literal secrets.** A key pasted into `config` landed in the ConfigMap; secret fields must now be references.
- **Bare `0` durations** passed the schema and crash-looped the pods; durations now need units, and the grace derivation follows the gateway's defaults (zero grace means 60 s).
- **Failed upgrades.** The docs claimed a bad config never takes the service down; they now say what happens and recommend `--rollback-on-failure`, which the e2e tests.
- **Admin port exposure.** Port 9090 was reachable cluster-wide by default; the NetworkPolicy is now on by default and NOTES warns when it's off.
- **Autoscaling** briefly dropped to 1 replica when turned on; the chart now renders the live count.
- **Release job.** It ran a third-party setup action holding the write token; the chart is now packaged in the read-only job, which also runs kubeconform and the kind test before any release.
- **`helm test`** could fail right after install; the test pod retries, and the e2e runs it with no wait.

**Not yet run:** the chart against a real HPA with metrics-server and against the Prometheus Operator's CRDs, and Helm 3.

## P10: Dated catalog prices

**Goal:** an announced price change takes effect on its date without anyone editing the catalog that day, so costs, budgets and routing stay exact. Google has announced two: Gemini 4 Carbon from 2026-12-01 and Gemini 3.8 Flash from 2027-01-01.

**Decisions (2026-11-23)**

- **Released on its own, before 2026-12-01**, ahead of P11, so the Carbon change applies on time.
- **The catalog resolves prices when it is built.** Every consumer (ranking, the router's cost caps, cost accounting, budgets, the judge) keeps reading one price set per deployment; none of them learns about dates.
- **The gateway rebuilds its snapshot at each boundary** from the configuration in force, the same staging a hot reload uses, without rereading the files. Requests in flight finish at the prices they started with.

**Scope**

- **Catalog format.** `pricing.changes`: a list of `{from, input, output, cached_input, cache_write}` in increasing `from` order. A change inherits any price it doesn't give from the one before it. `from` is a date (`YYYY-MM-DD`, meaning 00:00 UTC) or an RFC 3339 timestamp, for a provider that announces a time zone.
- **Validation.** `from` well formed and strictly increasing; prices valid as today. `switchyard catalog lint` reports changes already in force (fold them into the base prices) and shows the next change per deployment.
- **Runtime.** The gateway checks once a minute whether the next boundary has passed and rebuilds; a log line and a metric record each price switch. `switchyard route explain` and `switchyard eval` use the prices in force now.
- **Catalog data.** The two Gemini changes, in the shipped catalog and its bundled copies (compose, Helm chart).
- **Docs.** The catalog README, the configuration reference, DESIGN, the CHANGELOG.

**Acceptance**

- [x] A deployment with a change resolves to the base prices before `from` and to the changed prices from it, with inheritance, for both date and timestamp forms (unit tests with a fixed clock).
- [x] Invalid changes are rejected with the file, line and path: a malformed `from`, out of order or duplicate dates, an invalid price.
- [x] A running gateway switches prices at the boundary without a reload or restart: requests before it are costed at the old prices and after it at the new ones, in the ledger and in budget spend (a test with a controlled clock).
- [x] `catalog lint` lists the next change per deployment and flags changes already in force.
- [x] The shipped catalog carries both Gemini changes, and its bundled copies match it.

**Outcome (2026-11-23)**

All five criteria pass, each with automated tests (`TestNewAtResolvesPriceChanges`, `TestPriceChangeValidation`, `TestPriceSwitchAtBoundary`, `TestLint/price_changes`, `TestShippedCatalogPriceChanges` and others). `make check`, `make helm-lint` and the docs check pass; the new app tests pass with `-race -count=50`.

- **Exact switch time.** A timer is set for the next change; a check once a minute retries a failed rebuild and catches a missed timer (clock jumps, sleep). In the test, a request 1 ms after the boundary is costed at the new prices: in the ledger 3 USD before and 8 USD after, in budget spend 3 then 14.
- **Every charge follows.** The shadow judge and the semantic cache's embedder now charge at their deployment's prices in force (before, they kept their startup prices across reloads too).
- **Lint never fails on a date.** The next change and a change already in force are notices, so the shipped catalog keeps passing on and after both dates.
- **Alert.** `SwitchyardCatalogPriceSwitchFailed`, with a runbook entry, and two metrics.
- **Time zone.** Google names none, so changes take effect at 00:00 UTC. If Google switches at Pacific midnight, costs are overstated for about 8 hours, the safer error for budgets.

**Review.** An independent review found 1 high, 2 medium and 3 low defects, all fixed and verified; the fixes' verification found 2 medium and 2 low more, also fixed. The high one: a price change that made a policy-refused deployment the cheapest would have failed every later price switch and any restart.

**Behaviour change.** An unpinned judge or embedding model whose cheapest deployment a policy refuses now uses the cheapest permitted deployment instead of failing validation, and `switchyard eval` makes the same choice. With an unpinned model id, a price change can move that choice at the next restart (a moved embedder starts a new semantic index); pin `model@provider` to keep it fixed.

**Released** as v0.3.0 on 2026-11-23: CI passed on the P10 commit (d5c0ded) and the release commit, and the release workflow's read-only check job (lint, kubeconform, kind install) passed before publishing.

**Not yet run:** the Postgres ledger and Redis paths in the price-switch tests (the tests use the memory ledger), and a live switch on 2026-12-01.

## P11: Native Gemini adapter

**Goal:** a `gemini` provider type that talks to Google's native `generateContent` API, so Gemini requests get what Google's OpenAI-compatible endpoint lacks: reported cached tokens, thinking-token accounting, multi-turn tool calls that keep Gemini 3/4's thought signatures, and long Gemini 4 output.

**Decisions (2026-11-23)**

- **The native `generateContent` API (v1beta)**, which is stateless and fully supported. Google now recommends its Interactions API for new work, but that keeps state on Google's side.
- **Thought signatures ride inside the tool-call id** returned to the client, so multi-turn tool use works with every OpenAI client and no state is kept. A tool call with no signature (history from another provider or model) gets Google's documented skip value.
- **Native becomes the default** for the `google` provider in the example configs, the compose stack and the Helm chart. `type: openai` with the compatibility endpoint keeps working.
- **In scope:** chat, streaming, tools, JSON output, images, thinking control and long Gemini 4 output. **Deferred:** embeddings and safety settings.
- **Privacy.** Every request sends `store: false`, since new paid projects store requests by default.

**Scope**

- **Requests.** Messages to `contents` and `systemInstruction`; consecutive tool results merged into one turn with the calls' names and ids; tools to `parametersJsonSchema`, `tool_choice` to `functionCallingConfig`; `json_object` and `json_schema` to JSON output; images from base64 data URLs (https image URLs are not fetched, so such a request falls back to another deployment); `max_tokens`, `stop`; `reasoning_effort` to `thinkingLevel`. Parameters the models ignore or reject (`n` > 1, sampling on Gemini 3.6+ and 4, logprobs) are handled through capabilities like any other provider.
- **Responses and streams.** Parts to content and tool calls; finish reasons (including blocked prompts) to OpenAI's; usage with cached tokens and thinking tokens (billed as output) as `reasoning_tokens`; SSE without a `[DONE]` marker, errors mid-stream, cumulative usage.
- **Long output.** A non-streaming Gemini 4 request above 32,768 output tokens is served by streaming internally, up to the catalog's 65,536.
- **Errors.** Google's error body and statuses mapped to the gateway's error kinds, so retries, fallback and breakers behave as for other providers.
- **Catalog and config.** The Gemini entries' capabilities rechecked for the native API.

**Acceptance** (written 2026-11-24)

- [x] The P1 conformance suite passes against the `gemini` adapter, through the binary and a fake Gemini upstream that replays fixtures, streaming tool calls included. Each skip is named, with the reason.
- [x] Golden tests cover every row of the Gemini mapping table in DESIGN §6.2: requests, responses, stream events, errors and usage.
- [x] Multi-turn tool use keeps thought signatures with no state in the gateway:
  - a signature returned inside a tool-call id goes back on the matching `functionCall` part byte for byte, for sequential and parallel calls;
  - a tool-call id from another provider or another Gemini model gets Google's skip value on the first call of each step;
  - the ids use only `[A-Za-z0-9_-]`, and the Anthropic adapter accepts them in a conversation that moves to Claude.
- [x] Cached tokens and thinking tokens are reported and costed, in JSON responses and in streams: cached tokens at the cached-input price, and thinking tokens at the output price as `reasoning_tokens`.
- [x] Every request sends `store: false`, never sends sampling parameters, and maps `reasoning_effort` to `thinkingLevel`.
- [x] A non-streaming request for more than 32,768 output tokens is served by streaming internally and comes back as a normal JSON response.
- [x] Google's errors map to the gateway's error kinds:
  - 429, 503 and other 5xx are retried and fall back;
  - 400 and 403 are not, and an invalid API key counts as an auth failure;
  - an error in the middle of a stream ends it with an error event;
  - a blocked prompt comes back with `finish_reason: content_filter`.
- [x] A request the native API can't express is never sent: for example an https image URL, `n` > 1 or a trailing assistant message. It goes to another deployment or fails with a 400 that names the reason.
- [x] Native is the default for `google` in the example config, the compose stack and the Helm chart, and `type: openai` with the compatibility endpoint still validates and serves. The catalog's Gemini capabilities are rechecked against the native API, with sources.
- [x] A live smoke test (skipped without `GEMINI_API_KEY`) and an opt-in fixture recorder exist. They are not run on this machine, which has no provider keys.

**Outcome (2026-11-25)**

All ten criteria pass with automated tests. Key ones: `TestConformanceThroughGatewayGemini`, the golden tests in `internal/providers/gemini`, `TestSignaturesThroughFake`, `TestGeminiToClaude`, `TestGeminiToOpenAI`, `TestGeminiUsageCost`, `TestLongOutput`, `TestStatusErrors`, `TestGeminiUnsupportedFallsBack`, `TestShippedConfigsUseNativeGemini` and `TestSmokeGemini`, which skips without a key. `make check` passes (44 packages, 0 lint issues, no vulnerabilities), and so do `make helm-lint`, the docs check, `config validate` and `catalog lint`. The new tests pass with `-race -count=10`.

- **Tool-call ids.** Each id is `gm1_` plus unpadded base64url of: flags, a 6-byte model hash, Gemini's id, the signature, and a 4-byte check.
  - Size: a 1 KiB signature gives an id of about 1.4 KB, a 16 KiB one about 22 KB.
  - The first call of each step carries its own signature only when the id is the adapter's own, for the same model, with a signature. Any other first call gets Google's skip value.
- **Ids leaving Gemini.** OpenAI rejects tool-call ids over 40 characters.
  - The openai adapter replaces each such id with `call_` plus 32 hash characters, the same in the call and its tool message. A request with no long id is still sent byte for byte.
  - The anthropic adapter bounds ids at 64 bytes.
- **Defaults.** `reasoning_effort` none and minimal become `LOW`, and xhigh becomes `HIGH`. A non-streaming request whose output limit is above 32,768 (the client's `max_tokens`, else the catalog's) is served by streaming internally.
- **Malformed answers.** `MALFORMED_FUNCTION_CALL` and `MALFORMED_RESPONSE` fall back without a retry or a breaker count, but Google bills them.
  - Errors now carry the billed usage, so the attempt is charged exactly: as request overhead in the ledger and budgets, and under its own deployment in `switchyard_cost_usd_total`.
  - Per-provider ledger rows show that overhead under the deployment that served the request.
- **Configs.** The `google` provider is native in the example, compose and Helm configs, with `total: 10m`, the same as `routing.request_timeout`. Long Gemini 4 Carbon output needs both raised.

**Review.** An independent review found 1 high, 5 medium and 8 low defects. All were fixed except one low (`parallel_tool_calls: false` is ignored, as documented). The high one: a conversation that moved from Gemini to OpenAI failed on OpenAI's 40-character id limit. My own check of the fixes found the malformed-answer attempts uncharged. Verifying the fixes found 1 medium and 3 low more, also fixed; the medium one undercharged a stream that failed after it had started.

**Not yet run:** anything against the live Gemini API (no key on this machine): the smoke test, the fixture recorder, real SSE framing, real signature sizes, implicit-cache reporting, and whether Google accepts consecutive user contents and uppercase thinking levels. The fixtures are handcrafted from Google's docs. Follow-ups: a validation warning when a provider's `total` exceeds `routing.request_timeout`, and the router's wall-clock `TestDecideLatencyP99`, which can fail on a loaded machine.

**Released** as v0.4.0 on 2026-11-26: CI passed on the P11 commit (026e7c5) and the release commit (5127a71). The release workflow's check job first failed on `TestAcceptanceDropUnsupportedParams`, a Phase 2 test that read the gateway's logs once, before the access-log line had arrived; it passed on a rerun, and the test now waits for the line.

## P12: Prompt-cache-aware routing

**Goal:** stop paying full price for input the providers already hold. Cached input costs 5–10% of the input price (2.5% on Claude Fable 5.2), and long system prompts, tool definitions and multi-turn conversations repeat the same prefix on every request. Switchyard today accounts for cached tokens exactly but routes as if no cache existed, drops the `cache_control` markers clients send for Claude, and never sets any itself. Research: scratchpad p12/cache-research.md (official docs, 2026-11-29).

**Decisions (2026-11-29)**

- **Routing stays cost-driven; affinity is a cost, not a rule.** The router's estimate becomes cache-aware: a deployment that recently served the same prefix for the tenant is estimated with the tokens its provider reported as cached or written last time, at `cached_input`; a cold deployment where the gateway will place breakpoints pays the write premium (`cache_write` − `input`) on the prefix. Ranking, cost caps and the explanation read that estimate, so a warm deployment wins exactly when staying is cheaper, and quality tiers and `prefer` still come first.
- **Observed, not assumed.** The discount uses the cached plus written tokens the provider reported for that prefix, so a provider or model that doesn't cache (or a prompt under its minimum) gets no discount, with no per-model minimum table to maintain.
- **Prefix identity** is a chain of SHA-256 hashes over the canonical tools, system messages and each message in turn, scoped by tenant. A response records its whole prompt's hash; a request looks up its own chain's last positions (the previous turn's prompt, a few tool steps back) and the tools-plus-system hash, in one batch, and takes the longest match.
- **Store:** in memory per replica, or the Redis state instance when `storage.mode: redis`, under `sy:pa:v1:`, with a short lookup timeout. A failure is a miss, never an error.
- **Claude breakpoints:** client `cache_control` on content parts, tools and tool results is forwarded to Anthropic (it is dropped today) and removed for other providers. With a policy's `prompt_cache.breakpoints: auto`, a request that has no markers of its own gets block-level markers on the end of the tools-and-system prefix and on its last block (block-level rather than top-level, which some Anthropic-compatible hosts refuse).
- **1-hour cache TTL** is supported, with its own price (`cache_write_1h`, 2× input on Anthropic) and token class, so accounting stays exact.
- **Defaults:** affinity on (it only uses observed tokens, and it's what lowers the bill); automatic breakpoints off in code (a write costs 1.25× input before any read pays it back) and on in the shipped configs.
- **Privacy:** prefix hashes are tenant-scoped, so one tenant's routing never reveals that another sent the same prompt. Only hashes and token counts are stored, never content.

**Scope**

- Cache-aware estimates and ranking in the router; explanation fields and notes.
- The affinity store (memory and Redis), its lookup and record points in the gateway, skipped for the explain endpoint's dry runs.
- `cache_control` passthrough and automatic breakpoints in the anthropic adapter; removal in the openai and gemini adapters.
- `cache_write_1h` price, token class, usage event, Postgres migration and reports.
- Config: a per-policy `prompt_cache` block and a top-level `prompt_cache` block for the store; validation, defaults, generated reference, shipped configs.
- Fakes that simulate provider caches (Anthropic breakpoints, OpenAI automatic prefix caching), metrics, log fields, docs.
- **Deferred:** OpenAI's explicit `prompt_cache_breakpoint` (GPT-5.6+), Gemini explicit `cachedContents`, and cache-aware budget admission (admission stays pessimistic).

**Acceptance** (written 2026-11-29)

- [x] Through the binary and fakes, a multi-turn conversation on a model with two deployments of equal list price stays on the deployment that served the previous turn, and the ledger shows the cached tokens priced at `cached_input`.
- [x] With `model: "auto"`, a warm deployment of a pricier model is kept over a cold cheaper one exactly when the cache-aware estimate says it is cheaper, and the explanation shows both estimates and the cached tokens behind them; a test covers both outcomes with hand-computed numbers.
- [x] Client `cache_control` (with and without `ttl`) on text and image parts, system parts, tool definitions and tool results reaches Anthropic unchanged, and never reaches OpenAI or Gemini.
- [x] `breakpoints: auto` places at most 4 markers in total, never adds any when the client sent its own, puts the prefix marker after the last tool and system block and the conversation marker on the last block, and never violates the longer-TTL-first rule.
- [x] 1-hour writes are priced at `cache_write_1h`, reported as their own token class in the usage event, the Postgres ledger (migration) and reports, and a config whose policy uses `ttl: 1h` on a deployment without that price gets a validation warning.
- [x] Affinity works across replicas with Redis and per replica in memory; a Redis failure or timeout is a miss and is counted; tenant scoping is tested; nothing but hashes, deployment ids and token counts is stored.
- [x] Routing overhead stays within budget: computing the prefix chain for a 200 KB conversation and looking it up in memory adds at most 2 ms at p99.
- [x] Metrics (`switchyard_prompt_cache_affinity_total{result}`, `switchyard_prompt_cache_breakpoints_total{provider}`) and request-line fields (`cached_tokens`, `cache_write_tokens`, `prompt_cache`) are documented and tested.
- [x] Docs: DESIGN (estimate, affinity, breakpoints, decision D19), README, configuration reference, runbook, CHANGELOG.
- [x] `make check`, helm-lint, configdoc check, config validate and catalog lint pass.

**Outcome (2026-11-29)**

All ten criteria pass with automated tests. Key ones: through the binary, `TestPromptCacheAcceptanceConversationStays`, `TestPromptCacheAcceptanceWarmVersusCheap` (0.01395 vs 0.0125 USD: the cold cheaper model serves; 0.01119 vs 0.0125: the warm one does) and `TestPromptCacheAcceptanceReplicas` (two binaries sharing Redis, then Redis gone); in packages, `TestCacheAwareEstimate`, `TestAffinityRecords`, `TestAffinityRecordsBreakpoints`, `TestAffinityAcrossReplicas`, `TestAffinityStoreFailure`, `TestCacheControlPassthrough`, `TestAutomaticBreakpoints`, `TestCacheControlRemoved`, `TestCacheControlIgnored`, `TestCacheWrite1h`, `TestPromptCacheValidation` and `TestChainLatencyP99` (200 KB conversation, markers, chain and memory lookup: p99 about 0.6 ms). `make check`, helm-lint, the docs check, `config validate` and `catalog lint` pass (`make test-integration`, which needs Docker, passed before the second review's fixes and was not rerun); the new tests pass with `-race -count=10`.

- **Prefix chain** over the prefix as Anthropic renders it: `h_0` covers tools, `tool_choice`, `response_format` and every system and developer message wherever it is; then each other message. A hand-written scanner hashes a tagged canonical form (sorted keys, decoded escapes, no `cache_control` within three object levels, names matched as encoding/json does) straight into SHA-256.
- **Record** only where the provider can serve the prefix from cache: on a deployment that caches at breakpoints (Anthropic, or a `forward_cache_control` openai host: one predicate, `CachesAtBreakpoints`), the positions a breakpoint sent ends (position 0 only for a marker on the last system block, or the last tool when there is no system content; position i only for a marker on message i's last block), each estimated at 1,024 tokens or more; elsewhere `h_n` and `h_0`; each `min(T, its estimate)`. T = 0 records nothing and deletes the matched entry on the same deployment.
- **Estimate.** On a breakpoint cache the discount applies only when a breakpoint the request carries sits at the matched position, or after it with fewer than 20 blocks between (Anthropic's lookback). Client markers are priced as writes on every breakpoint cache, automatic ones only on Anthropic deployments with `prompt_caching`. `max_cost_per_request` reads the cache-aware estimate; the remaining-budget filter reads admission's pessimistic one, output estimate included, so the two never disagree.
- **Breakpoints** go on the last client system block, not the JSON-mode instruction; a tool result's part-level marker moves to the `tool_result`. One definition of a marker (`promptcache.ClientMarkers`) serves the gateway and the adapter.
- **Store.** Memory or the state Redis behind a circuit (10 consecutive failures, 2 s open, then a probe); records are counted in `switchyard_prompt_cache_records_total`. `forward_cache_control` lets an openai-type provider keep client markers.
- **Observe mode.** Affinity steers the measured (full) decision only; the served pinned decision ignores it but still pays the write premium.

**Review.** A first read-only review found 0 high and 4 medium defects; fixed: the capability gate, admission undershooting writes, marker counting. An independent second review found 2 high, 3 medium and 7 low: phantom prefix entries on Anthropic without a breakpoint (H1), a 429 where a cheaper deployment fit because the budget filter read the discounted estimate (H2), a discount without breakpoints (M1), a chain that missed what changes Claude's rendered prefix (M2), client-marker writes unpriced without `prompt_caching` (M3), and seven low ones (marker spelling, record visibility, lookback doc, route-reason wording, test consistency, async waits, no circuit breaker). All are fixed, each with a regression test (`TestPromptCacheRegression*` through the binary for H1, H2, M1 and M2). Its verification pass confirmed them and found five more: a position-0 record for a marker that does not end the prefix (N1, high: a tool marker with an unmarked system prompt gave a 3× pricier routing), `forward_cache_control` hosts treated as implicit caches (N2), a budget filter stricter than admission without `max_tokens` (N3), `prompt_cache.lookback` used as Anthropic's 20-block lookback (N4), and circuit tuning (N5). All are fixed, with `TestPromptCacheRegressionToolMarkerPrefix` through the binary for N1. Documented rather than changed: a provider's cache is shared by everything sent with one credential, so `cached_tokens` can show one tenant that another sent the same prefix (true of OpenAI and Gemini already); affinity is tenant-wide whatever the response cache's scope; thinking and effort parameters are not in the chain.

**Not yet run:** anything against a live provider: real cache reporting, Anthropic's error texts for marker limits, and whether OpenAI-compatible hosts want `cache_control`. The OTel GenAI cache-token attributes are not set: the codebase spells its GenAI keys by hand and pins no convention version that defines them.

**Released** as v0.5.0 on 2026-11-29: CI passed on the P12 commit (05fa33d) and the release commit (a79091e), the release workflow's check job passed first time, and `make test-integration` (Postgres and Redis) passed locally after the review fixes.

## P13: Responses API (stateless)

**Goal:** serve `POST /v1/responses`, OpenAI's primary API and the one its Agents SDK uses, on every provider, with the gateway's routing, policies, budgets, fallback, prompt-cache affinity and accounting. Today the path is a 404. Research: scratchpad p13/responses-research.md (official docs, 2026-11-29).

**Decisions (2026-11-29)**

- **Stateless only.** Switchyard stores no responses: `previous_response_id`, `conversation`, `item_reference` input items and `background` get a 400 naming the parameter, and `GET`/`DELETE /v1/responses/{id}`, `input_items`, `cancel` and `input_tokens` get a 404 that says the gateway is stateless. Clients replay their output items, which the Responses docs prescribe for `store: false`.
- **Two paths, chosen per attempt like the completions shim.**
  - **Native:** an OpenAI deployment with the new `responses` capability gets the client's body as is, with `model` rewritten and `store` forced to `false` (a fallback could never continue stored state). Its JSON and its named SSE events pass through, and usage is read from Responses' `input_tokens`/`output_tokens`. This keeps reasoning items (`encrypted_content`), and tool calls with reasoning on GPT-5.4 and later, which Chat Completions refuses.
  - **Shim:** every other deployment gets the request translated to a chat request, and the chat answer or stream is translated back into a Responses object or event stream. `X-Switchyard-Shim: chat` marks it.
- **Routing reads the translated chat request** for every attempt, so capabilities, policies, assessment, budgets and prompt-cache affinity work unchanged, and fallback may mix native and shim attempts.
- **Refused on the shim** (400 `unsupported_parameter`, unless a native deployment serves the request): built-in tools (web search, file search, computer use, code interpreter, MCP, image generation, shell and the rest), `custom` and `namespace` tools, `input_file`, `truncation: auto`, `tool_choice` `allowed_tools`, and `include` values other than `reasoning.encrypted_content` and `message.output_text.logprobs`. Reusable `prompt` is refused everywhere: OpenAI shuts it down on 2026-11-30.
- **Reasoning items** in the input are forwarded natively and dropped on the shim (no other provider can read OpenAI's encrypted reasoning). The shim returns none.
- **No response cache** for `/v1/responses` in this phase (as for legacy completions); prompt-cache affinity applies.

**Scope**

- The endpoint, its translation both ways (JSON and streams), the native path in the openai adapter (JSON, named-event streams, usage), the SSE writer's named events, stateless 400s and 404s.
- The `responses` capability; shipped catalog: the GPT-6 OpenAI deployments.
- A native `/v1/responses` in test/fakeupstream (JSON and stream); conformance tests through the binary with the official `openai-go` SDK's Responses client.
- Docs: README, DESIGN (API table, mapping tables, decision D20), configuration reference if anything changes, CHANGELOG.
- **Deferred:** the response cache for `/v1/responses`, `input_file` on the shim, reasoning summaries from other providers, and `/v1/responses/input_tokens`.

**Acceptance** (written 2026-11-29)

- [x] The official `openai-go` Responses client works through the binary against OpenAI-native, Anthropic and Gemini deployments (fakes): a text answer, structured output, and a two-turn function-calling loop (`function_call` then `function_call_output`), each with and without streaming (the SDK's accumulator).
- [x] Golden tests cover every row of the Responses mapping tables in DESIGN: input items, content parts, tools, `tool_choice`, `text.format`, reasoning, limits, the response object and usage.
- [x] The shim's stream follows the documented event order and fields (`sequence_number`, `output_index`, `content_index`, `item_id`), for text, refusals and parallel tool calls; it ends with `response.completed` or `response.incomplete` and no `[DONE]`; an error after the stream starts ends it with `response.failed`.
- [x] The native path forwards the body unchanged apart from `model` and `store: false` (a byte-level test), passes events through with their names, and charges the usage Responses reports.
- [x] Stateless and unsupported features get the documented 400 or 404 with the parameter named, and a request only a native deployment can serve is planned on native deployments only.
- [x] Accounting, logs and metrics carry `endpoint` `/v1/responses`, and a Responses request costs the same as the equivalent chat request.
- [x] Policies, budgets, retries, fallback (including a native-to-shim fallback) and prompt-cache affinity apply, with tests.
- [x] Docs as listed in Scope.
- [x] `make check`, helm-lint, configdoc check, config validate and catalog lint pass.

**Outcome (2026-11-29)**

All nine criteria pass with automated tests. Through the binary, `TestAcceptanceResponses` runs the official `openai-go` v3.98.0 Responses client against an OpenAI-native deployment (fakeupstream's new `/v1/responses`), Claude and Gemini: a text answer, `json_schema` structured output and a two-turn function-calling loop (`function_call`, then `function_call_output` with `tool_choice: none`), each as JSON and as a stream rebuilt by the SDK's `ResponseAccumulator`; plus named events on the wire, the stateless 400 and 404 (with and without a key), a shim-only tool refused, a native-to-shim fallback (503, then Claude) and the endpoint in the access log and metrics. In packages: `TestResponsesChatRequestGolden` (one row per mapping-table row), `TestResponsesShimError`, `TestResponsesStatelessError`, `TestResponsesChatRequestInvalid`, `TestResponsesEncode` (byte-level), `TestResponsesUsage`; `TestResponsesShimJSON`, `TestResponsesShimJSONToolCallsAndUsage`, `TestResponsesShimIncomplete`, `TestResponsesShimStream` (text, interleaved parallel tool calls, refusal, JSON = stream = accumulator, `response.failed`), `TestResponsesNative`, `TestResponsesRefusals`, `TestResponsesAccounting` (same cost and tokens as the chat request; the follow-up gets `prefix_affinity`), `TestResponsesRouting` and `TestResponsesCapabilityView`; the adapter's `TestResponsesJSON`, `TestResponsesStream`, `TestResponsesCacheControl`, `TestResponsesShortCallIDs`; `TestWriterEvent`, `TestResponsesEndpoint` and the fake's `TestResponsesAnswers`. Chat and legacy completions are unchanged (their existing tests pass as is). `make check`, helm-lint, the configdoc check, `config validate` and `catalog lint` pass; the new tests pass with `-race -count=10`.

- **Two paths per attempt.** Native on an OpenAI-wire deployment with `responses` (body byte for byte but `model` and `store: false`; named events relayed; usage from `input_tokens`/`output_tokens`), the chat shim elsewhere; one stateful converter per request writes the shim's stream (the converter interface gained `chunk`/`finish`/`fail`, which replace `[DONE]` and the error event).
- **Routing reads the chat translation**, including its size for the input estimate. Shim-only features plan only native deployments, as for legacy completions.
- **Beyond the brief:** stateless refusals are checked at decode time (so `prompt` without `input` is told why); `item_reference` is recognized without `type`, as the SDKs send it; a forwarded `response.failed` counts as a billed failure; native `call_id`s over 40 characters are shortened and `cache_control` stripped as for chat; a native `logprobs` drop also removes the include value; an OpenAI-wire deployment without `stream_usage` gets the shim request without `stream_options`.
- **Second review's fixes (2026-11-29).** Criterion 7 now has its tests: `TestResponsesPoliciesBudgetsRetries` (a policy deny moves the request to the shim, or 400 when only the denied native deployment could serve it; a `has_tools` governance rule; an exhausted budget answers 429 before any call; near the limit the deployment that fits serves and the ledger charges it; native and shim retries, JSON and stream, starting at `sequence_number` 0) and, through the binary, `native retry` and the retry-then-fallback case. `cache_control` parity with chat on both paths (`TestResponsesShimCacheControl`, golden rows, `TestResponsesCacheControl`, conformance `cache_control markers`); the estimate covers what native sends, and image parts require `vision` (`TestResponsesEstimate`, `TestResponsesInputSize`); explain takes Responses bodies and shows the capability-view note (`TestResponsesExplain`); streamed `response.incomplete`, text after a tool call as a new item, and deltas that rebuild the final output (`TestResponsesShimStreamMore`, and in conformance every stream); a native upstream `error` event relayed scrubbed, and native JSON without usage estimated (`TestResponsesNativeMore`); `prompt_cache_retention` carried to chat.
- **Capability view.** `responses` includes the Responses API's function tools: for `/v1/responses`, a native deployment has `tools`, `parallel_tools` and `forced_tools` whatever its catalog list says (`router.Input.Extra` through `catalog.RankWith`, noted on the candidate in the explanation), so GPT-6 serves function-calling Responses requests natively while chat completions with tools still get `no_eligible_model`; shim candidates need the capabilities as listed, and no other capability is widened. Tests: `TestExtraCapabilities` (router), `TestResponsesCapabilityView` (gateway), and through the binary the `gpt6` tool loops (JSON and stream) and `capability view` (chat 400, native failure not falling back to a shim deployment without tools).

**Released** as v0.6.0 on 2026-11-29: CI passed on the P13 commit (b2a9016) and the release commit (fe00b2f), the release workflow passed, and `make test-integration` passed locally after a fix to a timing race in an older outage test.

## P14: Dynamic control plane

**Goal:** issue, change and revoke tenants and API keys at runtime through the admin API, without a config edit or a reload, with a revocation reaching every replica within about a second. Today every tenant, key and budget lives in the config file, so onboarding a customer or killing a leaked key means editing YAML and reloading every replica.

**Decisions (2026-11-30)**

- **Postgres is the store, in the ledger's database.** `control_plane.enabled: true` requires `storage.ledger.driver: postgres`; its tables come from the same migration sequence (0005). No second datastore to run.
- **Two sources, one directory.** The config's tenants stay as they are, read only. The database adds tenants and keys. Each replica holds an immutable in-memory directory of both, swapped atomically, so authentication stays one atomic load, one SHA-256 and one map lookup. A request keeps the directory entry it authenticated with, so it sees one consistent tenant for its whole life: a revocation stops new requests, and in-flight ones finish.
- **IDs are unique across sources.** The admin API refuses a tenant or key ID (or key hash) the config already uses (409). If a later reload adds a colliding ID, the config wins, the database entry is skipped, and the skip is logged and counted.
- **Propagation: Postgres LISTEN/NOTIFY, with polling as the safety net.** Every write bumps a global version in the same transaction and sends a NOTIFY. Each replica listens on a dedicated connection, applies the changed rows since its version (an incremental sync; deletes are soft), and also polls every `control_plane.poll_interval` (default 5s), so a lost notification, or a pooler that drops LISTEN, delays a change by at most one interval.
- **Fail-safe staleness.** If syncing fails, a replica keeps serving its last directory and says so in metrics and logs. With `control_plane.max_staleness` set, database keys are refused once the directory is older than that, while config keys keep working (for operators who prefer refusing to serving a key that may have been revoked).
- **Keys.** Created server side (the plaintext `sy_` key is returned once, only its SHA-256 is stored) or from a caller-supplied hash. Optional `expires_at`; revoke is immediate and soft; rotate issues a new key with the same settings and gives the old one a grace period (default none). Listings show a last-four hint, never the hash.
- **Tenants.** A database tenant has the config tenant's fields: policy, rate limit and budgets, checked by the same validation. Deleting a tenant revokes its keys. Policies stay in the config: a database tenant or key may name only a policy in force, and if a reload removes that policy, its database keys are refused (fail closed), logged and counted.
- **Admin API conventions.** JSON over `/admin/v1/`, behind the admin token, every write in the audit log (never a secret). Cursor pagination, an ETag with the row version and optional `If-Match` on updates and deletes, and errors in the gateway's envelope.

**Scope**

- Migration 0005 (tenants, keys, a version sequence), a `controlplane` package (store, sync loop, directory, validation), the admin endpoints: tenants (`GET`/`POST /tenants`, `GET`/`PATCH`/`DELETE /tenants/{id}`), keys (`GET`/`POST /tenants/{id}/keys`, `GET`/`PATCH`/`DELETE /keys/{id}`, `POST /keys/{id}/rotate`). Listings include config entries marked `"source": "config"`.
- Auth, gateway, budgets, rate limits, explain and usage reading tenants from the directory instead of the config snapshot; a reload rebuilds the directory with the database part it already holds.
- Config: `control_plane` (`enabled`, `poll_interval`, `max_staleness`), with validation, defaults, the reference and the example config.
- Metrics: directory version, sync results and age, principals by source, skipped entries.
- Docs: README, DESIGN (a control-plane section and a decision), a new docs/admin-api.md, configuration reference, CHANGELOG.
- **Deferred:** policies in the database, tenant-scoped admin tokens (self-service), a CLI over the admin API, last-used timestamps on keys, and a UI.

**Acceptance** (written 2026-11-30)

- [x] A key created through the admin API authenticates on every replica, and a revoked or expired key is refused on every replica within 1 s by notification and within `poll_interval` with notifications lost (an integration test with two gateway instances on one Postgres).
- [x] The plaintext key appears only in the create and rotate responses: never in the database, logs, audit lines, listings or metrics (tests assert it).
- [x] Tenant budgets, rate limits and policy assignments created in the database are enforced exactly like the same settings in the config (shared test cases run against both sources).
- [x] Config tenants keep working unchanged with the control plane off and on; writes to them, and colliding IDs or hashes, get 409; a reload collision is skipped and counted.
- [x] The directory survives Postgres outages (keys keep working; metrics show staleness), and `max_staleness` refuses database keys once exceeded.
- [x] Authentication cost is unchanged (benchmark), and a sync of 100,000 keys stays within a documented bound.
- [x] Validation, pagination, ETags and `If-Match`, error envelopes and audit lines for every endpoint have tests.
- [x] Docs as listed in Scope.
- [x] `make check`, `make test-integration`, helm-lint, configdoc check, config validate and catalog lint pass.

**Outcome (2026-11-30)**

All nine criteria pass with automated tests. Through the binary, `TestControlPlaneTwoGateways` (test/integration, `make test-integration`) runs two gateways on one Postgres with `poll_interval: 1h`: a key created through A's admin API authenticates on B, and once revoked through A is refused on B, each within a second by LISTEN/NOTIFY (milliseconds in practice); the plaintext is in neither database row, either gateway's logs, a listing, a read or the metrics; the config key keeps working throughout. In `internal/controlplane` against Postgres: `TestPostgresTwoReplicas` (three replicas on one database: create, revoke and expire reach the listening replica in about 2 ms, and the replica with LISTEN off within its 300 ms poll interval), `TestPostgresConcurrentWriters` (200 keys from 8 concurrent writers through two stores, none missed), `TestPostgresSyncOutage` and `TestPostgresSyncOutageWithoutStaleness` (a TCP proxy cut: the directory keeps serving, failed syncs are counted, the last-sync gauge ages, with `max_staleness: 2s` database keys are refused after 2 s while config keys work, and everything, including a change made during the outage, comes back on recovery), `TestPostgresSync100k` and the shared `storeContract` (`TestPostgresStoreContract`, `TestMemoryStoreContract`); in `internal/usage`, `TestPostgresMigration0005` applies 0005 on a database at 0004. In packages: `TestDirectoryConfigParity` (the directory gives config keys exactly the Principal the old key store gave, with or without database data), `TestDirectoryDatabase`, `TestDirectorySkips` (collisions and dangling policies and profiles fail closed, logged and counted once), `TestDirectoryExpiry`, `TestDirectoryStaleness`, `TestSyncerPropagation`, `TestSyncerOutage`, `TestSyncerAppliesDeletes`; the admin API's `TestAdminTenantLifecycle`, `TestAdminTenantValidation`, `TestAdminKeyLifecycle`, `TestAdminReadOnlyConfig`, `TestAdminDisabled`, `TestAdminPagination`, `TestAdminStoreDown` and `TestAdminSecretsNeverLeak` (validation, pagination, ETags and `If-Match`, envelopes and an audit line for every endpoint, and no plaintext in logs, audit lines, listings, the store or metrics); through the app, `TestEnforcementSameFromBothSources` (six cases, each run from YAML and from the admin API with identical outcomes and ledger attribution: a tenant's policy, rate limit and budget; a rule matching `key_tags`; a key-scope budget; a soft-profile downgrade; a key's policy override; a key's rate-limit override next to the tenant's), `TestControlPlaneThroughApp` and `TestControlPlaneReloadCollision`; config's `TestControlPlaneValidation`, `TestCheckTenant` and `TestApplyTenantDefaults`. `make check`, `make test-integration`, helm-lint, the configdoc check, `config validate` and `catalog lint` pass; the new tests pass with `-race -count=10`.

- **The directory, outside the snapshot.** Tenants, keys and budget scopes moved out of the gateway snapshot into `controlplane.Directory`, an immutable merge of both sources swapped in a `Holder`, which the auth middleware authenticates against. A control-plane change rebuilds only the directory, so provider adapters and their connection pools are never recreated for a key. The Principal carries the key's view of its tenant (with this key alone, so the policy engine never scans thousands of keys) and its precomputed budget scopes; a request keeps them for its life. The old guarantee that a key a reload removed is never served by a request that authenticated just before it became "in-flight requests finish, new ones are refused", as for a revocation; the policy check stays (a request whose policy the reload removed gets 401), and `TestReloadBetweenAuthAndGateway` now covers both.
- **Versions in commit order.** Every write takes an advisory lock before `nextval('cp_version')`, so an incremental read of `version > v` can never skip a concurrent writer's row; reads run in one repeatable-read transaction.
- **Cost.** Config-key authentication through the directory is unchanged (about 64 ns and one 48-byte allocation, against 64 ns before); a database key with an expiry and `max_staleness` adds a clock read (about 91 ns). A directory of 100,000 database keys builds in about 47 ms; a full load plus build takes about 140 ms and one change on top about 110 ms (bounds tested: 5 s and 1 s).
- **Beyond the brief:** the replica that serves a write answers once it has applied it (read-your-writes, up to a second); the budget gauge covers config budgets only (database budgets are enforced the same; a backlog item covers reporting them); the no-tenants config warning is skipped with the control plane on; listings mark database entries a reload made collide or dangle with `"skipped"`; the old key store (`auth.Store`) stays for tools and tests; a runbook section covers sync failures.
- **Review fixes (2026-11-30).** An independent review found 1 high, 5 medium and 11 low issues, all fixed with regression tests (the review's probes ported). H1: a web page could mint keys through a loopback admin listener without a token with a cross-site "simple" POST; every `/admin/v1/*` request with `Origin` or a cross-site `Sec-Fetch-Site` now gets 403 `cross_site_request`, and one with a non-JSON body 415 (`server.TestAdminRefusesBrowsers`, `app.TestAdminRefusesCrossSiteThroughApp`). M1: a database whose history goes back (restore, failover) left ghost keys and missed writes; reads now return the database's head, a head below the replica's version triggers a replacing full reload, and every replica also reloads in full every 5 minutes (`TestVersionRegression`, `TestPeriodicFullResync`). M2: stale refusals locked client addresses out through the auth-failure limiter; they now answer 503 `control_plane_stale` and, like expired keys, are not counted (`auth.Checker`; `TestStaleAndExpiredRefusalsDoNotLockOutAddress`). M3: paging skipped ids with `_` or `-` under a linguistic collation; the id columns are `COLLATE "C"` (`pagingContract`, `TestPostgresPagingByteOrder`, `TestAdminPagingWithPunctuation`). M4: `max_staleness` close to `poll_interval` refused keys on healthy replicas; it must now be at least 1 s and 3 × `poll_interval`, and the age counts from the start of the last read (`TestStalenessHealthyAtMinimum`). M5: the parity test now has six cases. Low: the listing loads the config once (`TestListTenantsDuringReload`); far-future expiries mean never (`TestFarFutureExpiry`); a skipped tenant's keys are marked skipped (`TestSkippedTenantKeysMarked`); a colliding id addresses the config entry, the database's via `?source=database` (`TestControlPlaneReloadCollision`); rotation copies settings inside its write, does not inherit a grace expiry and refuses inactive keys with 409 `key_inactive` (`TestRotateCopiesFromTheWrite`); writes say `X-Switchyard-Applied` (`TestAppliedHeader`); the gauge covers config budgets only; the timing tests run in up to five rounds; and the docs were corrected (id reuse across sources, clock domains, staleness, ordering).
- **Second-round fixes (2026-11-30).** The reviewer's verification found 15 of 17 fixed and five new issues, all fixed with the probes ported: N1, a retried rotation dropped the key's own expiry, so the own expiry and the grace end are now separate columns (`expires_at`, `grace_until`; `TestRetriedRotationKeepsOwnExpiry`); N2, an `expires_at` before 1677 wrapped into the future, so the API accepts 1970 to 9999 and the directory clamps both ends (`TestExpiryRange`); N3, `X-Switchyard-Applied` could say true after a restore, so it now waits for a sync whose read started after the write (`TestAppliedHeaderAfterRegression`); N4, the browser checks now run before the token's, a loopback admin listener checks `Host` (DNS rebinding, `invalid_host`), a chunked empty body needs no type, and the audit names the route (`server.TestAdminGuardSecondRound`); N5, replicas refuse a database with another installation id (`cp_meta`; `TestWrongInstallationRefused`) and `GET /admin/v1/control-plane` shows it (`TestControlPlaneStatus`).
- **Third-round fixes (2026-11-30).** The second verification found N1–N5 fixed and two new low issues plus nits, all fixed: N6, an unauthenticated chunked request could park an admin handler on the body peek, so the media-type check now runs after the token check and the peek has a 5 s read deadline (`server.TestUnauthenticatedChunkedNotRead`, the ported probe); N7, admin writes reached a database the replica refuses, so writes answer 503 `control_plane_unavailable` while the Syncer refuses its database or has not loaded it (`TestWritesRefusedOnWrongInstallation`); `cp_meta` holds one row at most (`TestPostgresMigration0005`); PostgreSQL 13 is documented as the minimum; a stored `0001-01-01` expiry reads as expired (`TestStoredZeroTimeExpired`).
- **Through the binary without Postgres** is not possible (the control plane requires the Postgres ledger), so the binary-level test lives in test/integration; the app-level tests inject an in-memory store that passes the same store contract as Postgres.

**Released** as v0.7.0 on 2026-11-30: CI passed on the P14 commit (51da6ed) and the release commit (1d8ca7c), the release workflow passed, and `make test-integration` passed locally. Three review rounds: 1 high, 5 medium and 11 low, then N1–N5, then N6–N7, all fixed with regression tests.

## P15: Tail latency (hedged requests and streaming coalescing)

**Goal:** cut tail latency without blowing the bill. A slow upstream today holds a request until its `first_token` timeout, and identical concurrent streaming requests each pay for their own upstream call. Hedging ("The Tail at Scale", Dean and Barroso) starts a second attempt on another deployment when the first is slower than its usual p95 to first token, keeps whichever answers first and cancels the other, so a request's latency becomes roughly the better of two draws at a cost of a few percent more calls. Coalescing, which P6 built for JSON answers, now covers streams too.

**Decisions (2026-11-30)**

- **Hedging is a policy setting, off by default** (`hedging` in a policy, replaceable by governance rules like `cache`): `enabled`, `delay` (`auto` or a duration), `min_delay` (default 50ms), `max_extra_cost_ratio` (default 1.0: the hedge's estimated cost may not exceed the primary's times this) and `budget_ratio` (default 0.05: hedges per deployment are capped at this fraction of its requests, a token bucket like the retry budget, so an overloaded provider is never hit with twice the traffic).
- **`delay: auto` is the primary deployment's p95 time to first token**, from a new per-deployment latency sketch in the health tracker (the last N observations, cheap to update and read). Until enough samples exist, the catalog hint stands in, and with neither there is no hedge.
- **One hedge at most, to the next plan entry that can take it**: a different deployment, preferring a different provider; never one whose breaker is open or whose provider is saturated; it must have every capability the request needs (it is simply the next entry of the same plan).
- **The race ends at the commit point.** For a stream, the first event; for JSON, the complete response. Exactly one attempt commits (writes headers); the other is cancelled at once and its provider slot and breaker admission are released as neutral (not a failure). If one attempt fails before the commit, the other carries on alone; if both fail, the normal fallback continues with the remaining plan.
- **Hedges are paid for honestly.** The hedge's estimate is reserved against the budget before it starts (if it does not fit, there is no hedge), and a cancelled attempt that reached the upstream is charged its estimated input cost as overhead, marked estimated, because providers may bill input already processed.
- **Streaming coalescing.** Identical concurrent requests that the exact cache may serve (same key, same scope) share one upstream stream: followers replay the leader's events from the start, then follow live. The buffer is bounded by the cache's maximum entry size; a follower whose request has not started streaming when the buffer overflows makes its own call, and one that falls behind the window ends with a stream error. Followers are accounted like cache hits (`cache_status` `coalesced`).
- **Observability.** Metrics for hedges (launched, won by primary or hedge, skipped by reason), the hedge delay used, and coalesced streams. `X-Switchyard-Hedge: primary|hedge` on hedged responses, hedge fields in the access log, the usage event and the ledger (migration 0006), the attempt chain marking the hedge, and the explanation showing the hedge plan (delay, candidate).

**Scope**

- The health tracker's latency sketch and p95 estimate; a concurrent, two-lane attempt executor for the hedge race (the existing loop stays sequential otherwise); per-attempt health, admission and concurrency state; budget reservation for concurrent attempts.
- The policy block with validation, defaults, governance overrides, the configuration reference and the example config.
- Stream fan-out in the coalescer, with replay and a bounded buffer.
- Accounting (usage event, ledger migration 0006, overhead), metrics, headers, logs, traces (a span per lane) and the explanation.
- Docs: README, DESIGN (a tail-latency section and a decision), configuration reference, runbook (tuning and alerts), CHANGELOG.
- **Deferred:** coalescing across replicas, hedging the same deployment, more than one hedge, and hedging JSON on a first-byte signal.

**Acceptance** (written 2026-11-30)

- [x] With hedging on and a primary whose first token is slower than its p95, the hedge starts after the delay, wins, and the client sees the hedge's answer with the latency of the faster deployment; the loser is cancelled (the fake upstream sees the client go) and its slot and admission are released (tests for streams and JSON, OpenAI, Anthropic and Gemini fakes).
- [x] A primary that answers before the delay launches no hedge; with `budget_ratio` exhausted, a saturated provider, an open breaker, a cost over `max_extra_cost_ratio`, or a budget that cannot cover it, no hedge is launched and the skip is counted by reason.
- [x] Exactly one attempt ever writes to the client, under the race detector and with both attempts finishing within microseconds of each other (stress test, `-race -count=50`).
- [x] A failure on either lane before the commit leaves the other lane serving; both failing continues the normal fallback; deadlines, retries, keep-alives and the shims (completions, Responses) behave as before.
- [x] Accounting: the winner is charged as usual, the cancelled loser's estimated input as overhead, and the budget reservation covers both while they run; the ledger and the access log record the hedge.
- [x] `delay: auto` follows the deployment's measured p95 time to first token (a test with a known latency distribution).
- [x] Streaming coalescing: N identical concurrent streaming requests make one upstream call, each client receives a byte-identical stream, a late follower gets the replay, an overflowing stream sends un-started followers to their own calls, and followers are accounted as `coalesced`.
- [x] With hedging off and no identical streams, behaviour and the hot path are unchanged (existing tests pass as they are; the decide benchmark does not regress).
- [x] Docs as listed in Scope.
- [x] `make check`, `make test-integration`, helm-lint, configdoc check, config validate and catalog lint pass.

**Outcome (2026-11-30)**

All ten criteria pass with automated tests. Through the binary, `TestHedgeAcceptanceSlowPrimary` runs a gateway in front of the OpenAI, Anthropic and Gemini fakes three times, each wire once the slow primary (held) and once the hedge that wins, as JSON and as a stream: the answer is the hedge's (`X-Switchyard-Hedge: hedge`, attempts 2, after the 100 ms delay), the primary's fake sees its client go (`ClientGoneAt`), its provider slot is back to 0, `switchyard_hedges_total{outcome="won_hedge"}` counts both, and the access log has `hedge`, `hedge_delay_ms` and `attempt_chain` `hm@<hedge>:ok:hedge,hm@<primary>:canceled`; `TestHedgeAcceptanceNoHedge` (a primary faster than the delay, and hedging off: no hedge, no call elsewhere); `TestCacheAcceptanceStreamCoalescing` (20 identical streams, one upstream call, byte-identical bodies, 19 `coalesced`). In packages: gateway `TestHedgeSlowPrimary`, `TestHedgePrimaryBeforeDelay`, `TestHedgeSkipped` (cost, saturated, breaker, budget_ratio, no candidate, no estimate), `TestHedgeBudgetRatio`, `TestHedgeLaneFailures` (either lane failing, both failing then the plan's fallback, a 400 waiting for the other lane, both 400, the primary failing before the delay; streams and JSON), `TestHedgeRetryBeforeDelay`, `TestHedgeDeadline`, `TestHedgeKeepalive` (no race when a keep-alive is due first; a keep-alive mid-race decides it for the primary; the committed lane failing ends with an error event), `TestHedgeShims` (legacy completions natively and through the shim), `TestHedgeOneWriter` (the stress test: both lanes released by one channel, exactly one commit and every byte from the provider the headers name; `-race -count=50`), `TestHedgeAutoDelay` (1–100 ms gives a 95 ms delay, min_delay, no estimate without data), `TestHedgeAccounting` (the reservation holds both estimates while both lanes run; the winner's cost plus the loser's estimated input settled; the usage event's hedge fields; `skipped_spend`), `TestHedgeLoserNotSentIsFree`, `TestHedgeOffUnchanged`, `TestExplainHedging`, `TestHedgeConcurrentRequests`; `TestStreamCoalescing`, `TestStreamCoalescingLateFollower`, `TestStreamCoalescingOverflow`, `TestStreamCoalescingLag`, `TestStreamCoalescingLeaderFails`, `TestStreamCoalescingLeaderGone`; cache `TestStreamCoalescer*`; health `TestFirstTokenP95`, `TestSketchKeepsTheLast256`, `TestSketchAllocationFree`, `TestHedgeBudget`, `TestCancelIsNeutral`, `TestCancelSamples`; config `TestHedgingDefaults`, `TestHedgingValidation`; usage `TestPostgresMigration0006Hedging` (test/integration tags). Every existing test passes; the only edits to existing tests add the new default `hedging` block to three struct comparisons, the new `stream` argument to `Commit` and a `coalesced` row to `TestIsCacheHit`, give the scripted test adapter a cancellation counter and a mid-stream pause, and add the three new ledger columns to the seed of `TestPostgresReportsDoNotStarveWriter`. `BenchmarkExecute` (new) allocates exactly as before P15 (234 per JSON request, 253 per stream), and `BenchmarkRoute200` is unchanged (964); a cacheable stream nobody follows (`BenchmarkCacheableStreamMiss`, exact cache on) costs 2 allocations more than before (293 → 295, time within noise); through the real OpenAI adapter (`BenchmarkRealStreamMiss`) it costs about 20 more (692 → 705–713 across runs, about 2–3 %), for the standard-library context the leader's context builds once the HTTP transport watches it (a detached deadline context, its timer and children, and the watch on its parent), with no goroutine. `make check` (`make vuln` run by the coordinator: no vulnerabilities found), `make test-integration`, helm-lint, the configdoc check, `config validate` and `catalog lint` pass; the new tests pass with `-race -count=10`.

- **Two phases per attempt.** Attempts are prepared by a stage function (headers and the upstream call, touching neither the record nor the exchange), so the sequential executor and the race share one preparation. Each lane's call runs on its own goroutine up to the commit point and takes the race with a compare-and-swap; only the handler's goroutine writes to the client, after receiving the winner. The loser releases itself (stream closed, call canceled, slot given back, admission ended neutral) without waiting for the handler.
- **Delays.** Two sketches per deployment (streams; non-streaming answers, timed to the whole answer), 256 observations each, p95 refreshed every 16; a primary canceled because the hedge won adds the time it waited (a lower bound), so hedging does not hide the tail it reacts to.
- **Keep-alives** are a commit: no race when the first keep-alive is due before the delay ends (`skipped_keepalive`); one falling due mid-race decides it for the primary (`cut_keepalive`).
- **Beyond the brief:** extra outcomes `skipped_spend` (the spend budget, apart from `budget_ratio`'s `skipped_budget`), `skipped_keepalive`, `cut_keepalive`, `canceled`; the ledger's `hedge` is `failed` when both lanes failed; `hedge_overhead_cost_usd` in the ledger; a primary that fails before the delay is an ordinary first attempt and may be retried; the explanation's `hedging` and the admin report's p95s and hedges started; a streaming follower whose policy forbids the leader's deployment serves itself (`policy`); coalesced streams count as cache hits in reports.
- **First-round review fixes (2026-11-30).** An independent review found 1 high, 4 medium, 5 low and 7 nits, all fixed, with the reviewer's probes ported as regression tests. H1: a request with a hosted or server-side tool (anything but a `function` tool, or `web_search_options`) is never hedged (`skipped_tools`; `TestHedgeSkipsHostedTools`). M1: a stream whose route a budget downgraded is not shared, and a content-filtered stream is sealed (`TestCoalescedStreamNotSharedWhenDowngraded`). M2: a leader whose deadline passes or whose client leaves hands its stream over to its followers, paying for all of it (`TestCoalescedFollowerOutlivesLeaderDeadline`, `TestCoalescedLeaderDisconnectHandsOver`, `TestCoalescedLeaderDisconnectAlone`, `TestCoalescedHandOffNoLeak`). M3: a loser whose upstream reported usage is charged it exactly (`TestHedgeJSONLoserChargedExactUsage`). M4: the hedge budget is taken before the reservation, a refused reservation returns it, and an unserved request settles only the attempts that reached their upstream (`TestHedgeUnsentHedgeFreeWhenUnserved`, `TestHedgeKeepaliveCutNotChargedTwice`, `TestHedgeReservationReleasedOnBudgetRace`). Low: explicit zeros are refused or honored, never replaced (`TestHedgingExplicitZero`); non-streaming requests use the hint's time to first token plus the output at its speed; coalescing a stream nobody follows costs 2 allocations (`BenchmarkCacheableStreamMiss`); a keep-alive drains ended lanes first (`TestHedgeKeepaliveAfterPrimaryFailed`); censored samples reach the router's EWMA. Nits: explain's `keepalive` skip, the cost ratio inside candidate choice, a follower's deadline error event, real late failures recorded as failures (`TestLaneLateFailureIsNotNeutral`), a lagged follower that sent nothing makes its own call, dead fixed delays warned about, and the whole `stream_options` in the stream key.
- **Second-round review fixes (2026-11-30).** The review verified 16 of the 17 first-round findings fixed, M2 in part, and found R1–R5, all fixed, with its probes ported. R1 and R2 (a handed-over leader's response held open past its deadline; no cap on a handed-over flight): a request whose own deadline is shorter than `routing.request_timeout` no longer leads a shared stream (it may follow), so the leader's deadline is the flight's cap, at which every stream of the flight ends with the leader's timeout error event; hand-over happens only when the leader's client goes away, seals the flight, and arms the cap. This replaces the first round's deadline hand-over: a leader cannot end its own response while its handler is blocked in the upstream read it shares, and moving every cacheable stream's reads to a goroutine was ruled out (`TestCoalescedLeaderEndsAtItsDeadline`, `TestCoalescedHandOffCapped`, `TestCoalescedHandOffEndsAtCap`, `TestCoalescedHandOffRealAdapter`, `TestCoalescedFollowerOutlivesLeaderDeadline`). R3: an unserved request after a race settles the largest estimate among the non-hedge attempts that reached their upstream (`TestHedgeUnservedFallbackAfterRaceCharged`). R4: the last follower's stop and a hand-over seal the flight (`TestStreamCoalescerHandOffSeals`). R5: an exact keep-alive-cut settlement assertion, chat-path side-effect tests (`TestHedgeChatSideEffects`), a whitespace-tolerant content-filter check (`TestFiltered`) and DESIGN D22's wording.
- **Third-round review fixes (2026-12-01).** The review verified R1–R5 fixed and called P15 releasable, with two items left, both fixed. S1: the rule that only a full-timeout request leads turned coalescing off for clients that always set their own timeout. Now any request may lead, its deadline caps the flight, and a request follows only when that costs it at most a tenth of its own timeout (otherwise it makes its own call, counted `deadline`); five identical streams with the same 60 s timeout make one upstream call (`TestCoalescedLeaderChoice`, `TestCoalescedFollowerCutAtLeaderDeadline`, `TestCoalescedFlightCappedAtLeaderDeadline`, `TestStreamCoalescerDeadlines`). S2: the hand-over runs once; followers cut at the cap are logged `timeout` (flight end `Expired`); the misnamed cap test is renamed and exercises followers within and past the tolerance. Measuring the real-adapter cost found that the custom leader context made every cancel context derived below a value context (as the HTTP adapter's are) start a goroutine; the leader's context now builds a standard-library context once watched, so derived contexts register without one (`TestLeadCtxNoGoroutine`), at about 20 allocations per real-adapter stream (692 → 705–713 across runs) instead of the 7 plus a goroutine before.
- **Final review (2026-12-01).** The fourth round verified S1 and S2 and the lazy leader context (context contract, hand-over, cap, `context.Cause` and `AfterFunc`, concurrent watchers; it relies on the context package's cancel-registration lookup only for being goroutine-free, which `TestLeadCtxNoGoroutine` guards) and called P15 releasable. Its nit T1 is fixed: a leader context used after its request ended now reads as ended (`TestLeadCtxSemantics`).
- **Released as v0.8.0 on 2026-12-01.** CI passed on the P15 commit (6f88612) and the release commit (ff493ab), and the release workflow published v0.8.0 with its binaries and image.
- **Not done:** no new Prometheus alert rule for hedging (promtool tests need Docker); the runbook says which existing alerts and queries to watch. The L4 residual window (a lane's failure not yet sent when a keep-alive falls due) is left: closing it would need a failed marker in the race's decision word, which the one-writer invariant does not need.

## P16: Bring your own key (tenant credentials and tenant-scoped admin tokens)

**Goal:** let each tenant pay its providers directly. Today every request uses the operator's provider key, so a SaaS operator carries every tenant's spend, and enterprise tenants that must keep their own provider contracts (data-processing terms, committed spend, their own rate limits) cannot use the gateway. With bring-your-own-key (BYOK), a tenant stores its own provider API keys, encrypted at rest under a key held in a KMS (envelope encryption), and the gateway uses them for that tenant's requests. Tenant-scoped admin tokens let a tenant manage its own keys and credentials without the operator's admin token.

**Decisions (2026-12-01)**

- **A tenant credential is one provider API key for one configured provider** (`provider` is a config provider id). When a tenant has a credential for a provider, that tenant's attempts on that provider's deployments carry the tenant's key instead of the operator's. Everything else about the deployment (base URL, timeouts, pricing, capabilities) is the operator's.
- **A tenant's `byok` mode** (in config tenants and the database tenants): `off` (operator keys only, the default), `preferred` (the tenant's key where it has one, the operator's elsewhere) or `required` (only deployments whose provider has a tenant credential are routed to; operator keys are never used for this tenant). A credential that exists but cannot be decrypted makes its provider's deployments ineligible for that request in both modes: the gateway never silently falls back to the operator's key, so an operator is never billed for a tenant who expected to pay.
- **Envelope encryption.** Each credential gets a fresh 256-bit data key (DEK); the API key is sealed with AES-256-GCM under it, with additional authenticated data binding the ciphertext to its tenant, credential id and provider (a ciphertext copied to another row does not open). The DEK is wrapped by the key-encryption key (KEK) in a KMS. Postgres stores only the ciphertext, the nonce, the wrapped DEK, the KMS backend and key id, and a 4-character hint.
- **KMS backends, all over `net/http` with no cloud SDKs** (DESIGN §17.1, few dependencies): `local` (KEKs from config secrets, for development and small installs, with several key ids for rotation), `vault` (HashiCorp Vault Transit), `aws` (AWS KMS with Signature Version 4, credentials from the environment or EKS web identity) and `gcp` (Cloud KMS, tokens from the metadata server or a service-account key file). One backend and one active key per installation; old key ids remain readable, and a rewrap operation moves every credential to the active key.
- **Plaintext lives only in a per-replica cache** with a TTL (default 10 minutes), filled on first use, never in the synced directory data, logs, metrics, errors or the ledger. When the KMS is unavailable, cached credentials keep working; an uncached one makes its deployments ineligible (`credential_unavailable`) and is counted.
- **Health is isolated per credential.** A tenant key that the provider rejects (401/403) or rate-limits (429) must not open the shared breaker or start the shared cooldown for every tenant: auth and rate-limit outcomes of BYOK attempts go to a per-credential state (rejected flag, cooldown), while latency and server errors still feed the deployment's shared health. BYOK attempts count toward the provider's `max_concurrency` (it also protects the gateway); per-credential concurrency limits are deferred.
- **Accounting.** Costs are computed as for any request, and budgets count them (documented: a budget measures spend, whoever pays). The usage event and the ledger (migration 0007) record which credential paid (`operator` or the tenant credential id), reports can group by it, and explain shows the credential source per candidate (never the key).
- **Tenant-scoped admin tokens** (`sya_…`), created by the operator's admin token per tenant, stored hashed in Postgres with a hint, an expiry and revocation, and synced like keys. A tenant token can read its tenant, manage its tenant's API keys and credentials, read its own usage and purge its own cache scope; it cannot change policies, budgets or rate limits, and every operator route is refused (403 `forbidden_scope`). Another tenant's objects answer 404. Audit lines name the actor (`operator` or the tenant token id). The admin guard and the failure limiter apply as before.
- **Data handling for `required` tenants.** Shadow sampling and the LLM judge use the operator's keys, so they skip `required` tenants' traffic. The semantic cache's embedder is the operator's (documented; a policy can turn the semantic cache off).
- **Static setups.** Config tenants may declare credentials in config (`credentials: {<provider id>: ${ENV}}`) as secrets, with no KMS; database credentials need the control plane and a KMS backend.

**Scope**

- The `internal/secrets` (or similarly named) package: envelope sealing and opening, the KMS interface and the four backends, a fake KMS server for each in tests, and metrics.
- Control-plane storage and sync: migration 0007 (credentials, admin tokens, the tenants' `byok` column, the ledger's credential column), the store interface, Postgres and memory stores, the syncer, the directory.
- The request path: per-request credential on the provider request types and in the three adapters (header and leak scrubbing), eligibility in planning, per-credential health, hedging and retries inheriting the credential, explain.
- The admin API: credentials (create, replace, delete, list, get, optional verification against the provider, rewrap), tenant admin tokens (create, list, revoke), tenant-scoped authorization across every admin route, the actor in audit lines.
- Config: the KMS block under `control_plane`, tenant `byok` and config credentials, validation, the configuration reference and the example config.
- Docs: README, DESIGN (secrets, threats, control plane, a decision), admin API, runbook (KMS unavailable, tenant key rejected, KEK rotation and rewrap, a leaked tenant token), CHANGELOG.
- **Deferred:** tenants' own endpoints (custom base URLs) with an SSRF-guarded egress policy (next phase), per-credential concurrency limits, credentials scoped below the tenant (per key), KMS caching of unwrapped DEKs across replicas, and a UI.

**Acceptance** (written 2026-12-01)

- [x] Envelope encryption: a credential round-trips; each has its own DEK and nonce; tampering with any stored field, or moving a ciphertext to another tenant, credential or provider, fails to open; no plaintext or DEK appears in the database row (unit and Postgres tests).
- [x] Each KMS backend (local, Vault Transit, AWS KMS, Cloud KMS) wraps and unwraps against a fake server that checks authentication the way the real service does; AWS Signature Version 4 matches the published AWS example; KMS errors never echo a secret, token or key material; timeouts apply; rewrap moves every credential to the active key and old ciphertexts stay readable until then.
- [x] Through the binary, with the fakes: tenant A's requests to a provider for which A has a credential reach the fake with A's key, tenant B's with the operator's; `required` routes A only to providers with a credential; a credential that cannot be decrypted makes its deployments ineligible, never falling back to the operator's key.
- [x] Health isolation: tenant A's rejected or rate-limited key leaves the deployment's breaker and cooldown untouched for tenant B (B's requests still succeed), while A's later requests skip that credential's deployments until its cooldown ends.
- [x] Sync: a credential or admin token written through one gateway is used by a second gateway within the sync interval (Postgres integration test with two gateways); the synced data never holds plaintext; a KMS outage keeps cached credentials working and counts the failures.
- [x] Admin API: credentials are created, replaced, listed and deleted with ETags, strict decoding and audit lines, and the API never returns or logs a key (only the hint); verification calls the provider through the fake and reports the result.
- [x] Tenant-scoped admin tokens: a tenant token manages only its own tenant's keys and credentials, gets 404 for other tenants' objects and 403 `forbidden_scope` for operator routes, reads only its own usage, and stops working at once when revoked or expired (on every replica within the sync interval); audit lines name the actor.
- [x] Accounting: the usage event and the ledger record which credential paid; usage reports group by it; explain shows the credential source per candidate.
- [x] No secret leaks: the conformance leak scan covers tenant keys, admin tokens, KMS tokens and local KEKs across logs, errors, metrics and admin responses.
- [x] Requests of tenants without credentials are unchanged (existing tests pass as they are; `BenchmarkExecute` allocations are unchanged), and a request using a cached tenant credential adds at most a few allocations.
- [x] Docs as listed in Scope.
- [x] `make check`, `make test-integration`, helm-lint, configdoc check, config validate and catalog lint pass.

**Outcome (2026-12-01, builder)**

All twelve criteria pass with automated tests (unit, the gateway binary with the three wire fakes, and two binaries on Postgres); the mapping is in the builder report. In short:

- **Envelope and KMS.** `internal/secrets`: `Seal`/`Open`/`Rewrap` (AES-256-GCM per credential under a fresh DEK, AAD = a format label and length-prefixed tenant, credential and provider), the `KMS` interface (with the binding passed to `Wrap`/`Unwrap`, which AWS uses as encryption context and Cloud KMS as AAD; Vault relies on the envelope's AAD), the four backends over `net/http` with the standard library only (SigV4 in-house, matching AWS's published ListUsers, get-vanilla and signing-key examples; STS web identity; GCP metadata server and RS256 JWT grant), and the `CredentialResolver` (id+version cache, TTL, singleflight, 10s negative cache, stale serving during an outage for one more TTL, zero allocations on a hit). `test/fakekms` fakes Vault Transit, AWS KMS + STS (recomputing SigV4 independently) and Cloud KMS + metadata + token endpoint (verifying the JWT), each really encrypting.
- **Storage and sync.** Migration 0007 (`cp_tenants.byok`, `cp_credentials` with a partial unique index per tenant and provider, `cp_admin_tokens`, `usage_events.credential`); Store, MemoryStore and PostgresStore methods with a shared contract; deleting a credential shreds its key material; the Syncer and the directory carry credentials (sealed) and admin tokens (by hash).
- **Request path.** `providers.Request.APIKey` (and the completion, Responses and embedding requests); each adapter sends it through a shallow view that shares its client and scrubs both keys; eligibility through the router's `Keep` filter (`byok_required`, `credential_unavailable`, `credential_rejected`, `credential_rate_limited`), with 503/400/429 answers when only credential reasons remain; per-credential health (`recheck_interval`, probe window, cooldown) with the shared tracker told "canceled"; `tenant_credential_rejected` for a refused tenant key; explain's per-candidate `credential`; shadow skipped for `required`.
- **Admin.** Credentials CRUD with `?verify=true` (`providers.Verifier`: a models-list GET per wire), rewrap, tenant admin tokens, `server.AdminActor` with `HandleAdminTenant` (default-deny), `actor`/`actor_tenant` in audit lines; usage and cache purge forced to the token's tenant.
- **Benchmarks.** `BenchmarkExecute` unchanged in allocations (234 JSON, 253 stream, before and after); `BenchmarkExecuteBYOK`: operator 188, configuration credential 192, cached database credential 192 allocations per request (190 before the review made credential ids tenant-qualified).
- **Beyond the brief:** a probe window (30s) so a rejected credential's one retry is not lost when another deployment serves the request; `credential_rate_limited` and 429 `tenant_credential_rate_limited`; the credential's `status` shows this replica's `rejected`/`rate_limited`; the cache purge answers another tenant as an unknown one (400 `unknown_tenant`, its existing answer) rather than 404; the Helm chart's literal-secret check covers the new secret fields; fakes gained `ExtraKeys`, `SetKeyStatus` and model-list endpoints.
- **Review (2026-12-01 to 2026-12-02).** Two independent reviewers, one on cryptography, KMS, storage and configuration and one on authorization, the request path and health, ran four rounds each; every finding came with a failing probe that is now a named regression test. No High findings. Round 1 (2 + 2 Medium) led to: a resolver cache that checks the stored payload, not the version, so a restored or rewrapped row can never hand out another row's key and a rewrap needs no KMS call; a KMS token or STS session refused by the KMS is dropped and fetched again once; per-credential health in both directions (an operator-key 401/403 or 429 no longer blocks tenants' own keys, and vice versa); payer-correct ledger attribution with overhead-only events; per-tenant credential ids. Round 2 (2 Medium) led to: the operator key's state became a real circuit on the shared breaker machinery (`scope` label on the circuit metrics), stream successes reset it, AWS alias re-pointing keeps old credentials working, shadow and judge cost is operator-paid. Rounds 3 and 4 (Low only) led to: forget tombstones, aliases refused in `previous_key_ids`, STS re-assume at most once a minute on AccessDenied, a `credential` label on `upstream_requests_total` with the provider-error alert scoped to the operator's key, and a tenant key's 404 treated like its 403. Accepted and documented: API key ids stay global, so a create can reveal that an id exists; migration 0007 was edited in place before any release.
- **Released as v0.9.0 on 2026-12-02.** CI passed on the P16 commit (3cb4a3b) and the release commit (4e0d91e), and the release workflow published binaries, SBOMs, checksums and the chart (switchyard-0.9.0.tgz); the release notes carry upgrade notes for migration 0007, the new `scope` and `credential` metric labels and the breaker change.
- **Not done (deferred as planned):** tenants' own endpoints, per-credential concurrency limits, per-key credentials, cross-replica DEK caching, a UI. The leak scan through a binary covers tenant keys, the local KEK, tenant admin tokens and the Vault token (integration); AWS and GCP KMS tokens are covered at the unit level (KMS errors), not through a binary.

## P17: Tenant endpoints (tenants' own provider endpoints behind an SSRF-safe egress policy)

**Goal:** let a tenant route to endpoints it runs or rents itself: its own Azure OpenAI resource, a self-hosted vLLM or TGI server, a fine-tune host, a regional provider. Enterprise tenants keep models inside their own contracts and networks while still getting the gateway's routing, failover, budgets, caching and ledger. Because the gateway then makes outbound requests to URLs a tenant chose, every such request goes through an egress policy that makes server-side request forgery (reaching the operator's internal network, cloud metadata services or the gateway itself) impossible by construction, not by validation alone. Per-credential concurrency limits (deferred from P16) land here too.

**Decisions (2026-12-03)**

- **A tenant endpoint** (database tenants only, through the admin API; config tenants get 409 `read_only_source`, since the operator can declare providers in config) has an id, a wire (`openai`, `anthropic` or `gemini`, the existing adapters), a base URL, an auth mode (`bearer`, `api-key` header for Azure's v1 API, `x-api-key`/`x-goog-api-key` per wire, or `none` for a private server), timeouts (bounded by operator maxima), an optional `max_concurrency` and a list of models. Its key is a P16 credential whose provider is `endpoint:<endpoint id>` (sealed under the KMS, AAD-bound as before); deleting the endpoint shreds it in the same write.
- **Endpoint models** either serve a catalog model (`serves: gpt-6`: the endpoint becomes an extra deployment of that model for this tenant only, inheriting the model's capabilities, context and quality, which the tenant may only narrow) or are tenant-only models with a tenant-chosen name that may not shadow a catalog model or alias (409). Pricing is the tenant's to state (exact decimals like the catalog); unknown pricing ranks last and is admitted at the minimum charge, as today. Routing treats tenant deployments like any other candidate (cost-aware, health, failover, hedging), so a self-hosted endpoint priced at 0 is preferred and the provider fallback still works.
- **Namespacing.** A tenant endpoint's provider id is `~<tenant>.<endpoint>` and its deployment id `<model>@~<tenant>.<endpoint>`: one `@`, never equal to or glob-matched by an operator provider id (config provider ids cannot contain `~`), so operator policy globs, health, cooldowns, breakers, affinity, cache validation and explain never confuse a tenant endpoint with an operator provider. Operator policies gain `tenant_endpoints: allow|deny` (default `allow`); a policy's explicit allow/deny lists apply to tenant deployments by their ids as usual.
- **Never for other tenants or the operator.** Tenant deployments exist only in that tenant's per-request candidate set. Shadow sampling, the judge, the semantic-cache embedder, observe-mode baselines and savings baselines never use them. The exact and semantic caches are tenant-scoped already; hits are validated against the tenant's overlay.
- **Egress policy** (`control_plane.endpoints.egress`), applied to every connection to a tenant endpoint (requests, streams, verification), in a new `internal/egress` package:
  - The check runs at dial time on the IP actually connected to (a `net.Dialer.Control` hook), after the dialer's own resolution, so DNS rebinding and multi-record answers cannot slip past a create-time check. Every connection is checked, including reconnects of a pooled client.
  - Denied by default: loopback, unspecified, private (RFC 1918), shared address space (100.64/10), link-local (including 169.254.169.254 and the other cloud metadata addresses), unique-local and site-local IPv6, IPv4-mapped/compatible, NAT64 (64:ff9b::/96 and 64:ff9b:1::/48), 6to4 and Teredo forms that embed a denied IPv4 address, multicast, broadcast, reserved (240/4), benchmarking (198.18/15), documentation ranges, and the 0/8 network. The operator can add `deny_cidrs`, punch holes with `allow_cidrs` (e.g. a VPC range for peered tenant networks), restrict hostnames with `allow_hosts` globs, and set `allowed_ports` (default 443).
  - HTTPS only (`allow_http: false` by default), certificate verification always on, no proxy from the environment (`Proxy: nil`, which a dial-time check requires), redirects refused, response header size capped, and the existing body caps.
  - The same checks run at create/update time on the URL's shape (scheme, port, literal IPs, `localhost` and `.internal`/`.local` style names) so obvious mistakes are refused early with 400 `egress_denied`; a resolution-time denial is reported to the tenant the same way as an unreachable host, so the API is not a scanner of the operator's network.
  - Operator providers and the KMS clients keep their own transports and are unaffected.
- **Health and metrics.** Tenant endpoints get their own breaker, cooldown, TTFT statistics and concurrency handle (per replica), created when the tenant's overlay is built and removed when the endpoint is deleted (the health tracker learns to forget). Metrics never carry tenant-chosen strings: tenant deployments are labeled `deployment="tenant_endpoint"`, `provider="tenant_endpoint"` and the served catalog model or `model="tenant_model"`.
- **Per-credential concurrency** (per replica, like `max_concurrency` on providers): a tenant credential (P16) and a tenant endpoint may set `max_concurrency`; an operator default and cap (`control_plane.credentials.max_concurrency`, `control_plane.endpoints.max_concurrency`) bound what tenants set. A saturated credential makes its deployments ineligible for the request (`credential_saturated`), so routing moves on rather than queueing.
- **Hot path.** Requests of tenants without endpoints pay nothing (the overlay is nil, as BYOK's is); `BenchmarkExecute` allocations stay unchanged. A tenant's overlay (deployments, adapters with the guarded transport, health handles) is built once per change of its endpoints and cached, not per request. Config reloads do not rebuild tenant adapters.
- **Limits.** Endpoints per tenant (default 10) and models per endpoint (default 20) are capped by config; endpoint verification shares P16's per-tenant verification limit.
- **Accounting.** Usage events record the tenant deployment and the payer (the endpoint's credential, or `<tenant>/endpoint:<id>` for `auth: none`); costs use the tenant's prices; budgets count them; reports can group by deployment as today (tenant ids appear in the tenant's own reports only).

**Scope**

- `internal/egress`: the dial-time guard, the CIDR tables and embedded-IPv4 decoding, URL shape checks, metrics (`switchyard_egress_denied_total{reason}`), and exhaustive table tests (including DNS answers that change between resolutions, through a test resolver).
- Control plane: migration 0008 (`cp_endpoints`), store interface, memory and Postgres stores with the shared contract test, syncer and directory (`Directory.Endpoints(tenant)`), credential provider `endpoint:<id>`.
- Gateway: the per-tenant overlay (resolution of tenant model names and `serves`, router candidates, plan handles, adapters), explain (`source: tenant_endpoint`), the cache validation, shadow/judge exclusions, per-credential and per-endpoint concurrency, metrics bucketing, health removal.
- Adapters: an auth-mode option (bearer, `api-key`, the wire's own header, none) and the guarded transport for tenant endpoints.
- Admin API: `/admin/v1/tenants/{id}/endpoints[/{endpoint}]` (create, replace, delete, list, get, ETags, strict decoding, `?verify=true`, audit lines), available to tenant tokens for their own tenant with the P16 scope rules; `max_concurrency` on credentials.
- Config: `control_plane.endpoints` (enabled, limits, maxima, egress), policy `tenant_endpoints`, validation, the configuration reference, the example config, the Helm chart values.
- Docs: README, DESIGN (threat model and egress, a decision), admin API, runbook (an endpoint is down, egress denials, opening a VPC range safely), CHANGELOG.
- **Deferred:** endpoint health probes in the background, mTLS client certificates and custom CA bundles for tenant endpoints, private connectivity (PrivateLink-style) beyond `allow_cidrs`, tenant-defined quality priors for `model: auto` on tenant-only models (they are reachable by name; `serves` deployments take part in auto through their catalog model), cluster-wide concurrency limits.

**Acceptance** (written 2026-12-03)

- [x] Egress: table tests show every denied range (IPv4, IPv6, mapped, NAT64, 6to4, Teredo) is refused and ordinary public addresses pass; a host whose DNS answer changes from a public to a private address between creation and request is refused at dial time; redirects, proxies from the environment, plain HTTP (unless allowed) and disallowed ports are refused; `allow_cidrs`, `deny_cidrs`, `allow_hosts` and `allowed_ports` work; the operator's providers and KMS clients are unaffected.
- [x] Through the binary with the wire fakes: tenant A's endpoint serving a catalog model becomes an extra candidate for A only (B's routing and explain are unchanged); a tenant-only model is reachable by A by name and unknown to B; a tenant endpoint priced at 0 is preferred over the catalog deployment and failover to the operator's deployment works when it is down.
- [x] Namespacing: an endpoint named like an operator provider never shares health, cooldowns, breakers, policy globs, affinity or adapters with it; operator policy `tenant_endpoints: deny` removes tenant deployments.
- [x] Endpoint auth modes reach the fake with the tenant's key in the right header (or none); the key is a sealed P16 credential bound to the endpoint and shredded with it.
- [x] Tenant deployments are never used by shadow sampling, the judge, the semantic-cache embedder or baselines.
- [x] Health isolation: a failing tenant endpoint opens only its own breaker; deleting an endpoint removes its health state; metrics carry no tenant-chosen strings.
- [x] Per-credential and per-endpoint `max_concurrency` (with operator caps) make a saturated credential's deployments ineligible (`credential_saturated`), and routing moves on.
- [x] Sync: an endpoint written through one gateway is used by a second gateway within the sync interval (Postgres integration test); an update or delete takes effect the same way.
- [x] Admin API: endpoints CRUD with ETags, strict decoding, limits, `?verify=true` through the guard (with the shared rate limit), audit lines, and P16 scope rules for tenant tokens (other tenants' endpoints 404); create-time egress refusals answer 400 `egress_denied`, resolution-time ones look like an unreachable host.
- [x] Requests of tenants without endpoints are unchanged: existing tests pass and `BenchmarkExecute` allocations are unchanged; a request with a cached overlay adds at most a few allocations, and the overlay is not rebuilt per request.
- [x] Docs as listed in Scope.
- [x] `make check`, `make test-integration`, helm-lint, configdoc check, config validate and catalog lint pass.

**Outcome (2026-12-04, builder)**

All twelve criteria pass with automated tests (unit, the egress package's tables with a fake resolver, the admin API, and three gateway binaries on Postgres with the wire fakes); the mapping is in the builder report. In short:

- **Egress** (`internal/egress`, no internal imports): the deny-by-default range table with IPv4-mapped, IPv4-compatible, NAT64, 6to4 and Teredo decoding; `allow_cidrs` holes never over `deny_cidrs`; `allow_hosts` globs; `allowed_ports`; a URL shape check (every numeric host spelling, zones, userinfo, internal suffixes); a dialer that resolves once, skips denied answers, dials IP literals and re-checks the socket's address in a `Control` hook; a transport with no proxy, TLS verification, a 64 KiB header cap and refused redirects; `switchyard_egress_denied_total{reason}` and the `SwitchyardEgressDenied` alert.
- **Storage and sync:** migration 0008 (`cp_endpoints`, `cp_credentials.max_concurrency`); endpoint CRUD in the Store, memory and Postgres stores with a shared contract (the per-tenant limit enforced inside the write, `ErrLimit`); deleting an endpoint shreds its credential in the same write; `Directory.Endpoints(tenant)`, zero allocations.
- **Gateway:** an endpoint layer (adapters and detached health handles per endpoint version, pruned after each directory change) and a per-tenant, per-snapshot overlay (resolution, `router.Overlay`, plan handles); endpoint keys through the BYOK slot machinery (auth `none` pays as `<tenant>/endpoint:<id>`); `credential_saturated` with `planEntry.acquire`/`release` on every attempt path; exclusions from shadow, judge, baselines and observe mode; metrics bucketed as `tenant_endpoint`/`tenant_model`.
- **Admin:** `/admin/v1/tenants/{id}/endpoints` CRUD with ETags, strict decoding, limits, `?verify=true` (reachability, generic 502 `endpoint_unreachable`), `egress_denied`, `model_name_conflict`, operator-only `tags`, tenant-token scope; credentials with provider `endpoint:<id>` (verified against the endpoint) and `max_concurrency` (also replaceable alone).
- **Benchmarks:** `BenchmarkExecute` 234 JSON / 253 stream and `BenchmarkExecuteBYOK` 188/192/192 allocations, unchanged; `BenchmarkExecuteEndpoint` 175 (on the endpoint) and 187 (a tenant with endpoints on a pinned catalog deployment).
- **Beyond the brief:** 429 `tenant_credential_saturated` when every candidate's credential or endpoint is saturated; the endpoint's `max_concurrency` enforced through its provider handle and reported as `credential_saturated`; observe mode serves catalog deployments only; a stored endpoint whose URL a tightened policy refuses stays visible but ineligible; ORCHID and `192.88.99.0/24` added to the deny table; single-label host names refused; the `SwitchyardEgressDenied` alert; embeddings on tenant endpoints deferred (they serve chat, legacy completions and Responses).
- **Review round 1 (2026-12-04).** Two reviewers (A: egress, SSRF, adapters, storage; B: isolation, concurrency, admin) found 4 + 3 Medium and 4 + 4 Low issues, each with a failing probe that is now a named regression test; all fixed. Medium: a tenant token could move an endpoint (and its stored key) to a host of its choosing (a replace to another origin, wire or auth mode now shreds the key in the same write); the guarded transport inflated gzip (compression off, a per-response cap `max_response_bytes`); metadata addresses could be re-opened by `allow_cidrs` (a hard deny set, and no entry broader than /8 or /32); a replace reset an endpoint's concurrency count (one handle across versions, credential limits per tenant and provider); a tenant token's replace could restore tags the operator had just removed (kept inside the write); a `/` in a tenant model name dodged deny globs (refused, and tenant globs match across it). Low: rooted DNS names, RFC 6052 NAT64 positions, global-unicast-only IPv6, credential writes checked against the endpoint inside the store, savings not recorded for tenant-served requests, racing overlay builds, stale overlays after reloads, reserved metric bucket ids. Concerns addressed too: loop protection (`X-Switchyard-Hop`, 508 `loop_detected`) and a default endpoint concurrency of 32, one connect deadline per dial, INFO denial logs with tenant and endpoint, redirects out of the alert, no trace context to tenant endpoints, ISATAP decoding, connection caps, the planned endpoint version's adapter, tenant-only names kept over later catalog names (listed as conflicts), a shared router base (a tenant overlay's router state is about 500 bytes instead of a copy of the catalog: 23 KB for 200 deployments), pruning on reloads, 429 whenever a candidate was only saturated, keyless-endpoint wording, tenant models in `/v1/models`, a refusing fallback handle, and traces documented as carrying tenant ids. Benchmarks after the round: `BenchmarkExecute` 234/253 and `BenchmarkExecuteBYOK` 188/192/192 allocations (unchanged), `BenchmarkExecuteEndpoint` 139 (endpoint) and 187 (catalog).
- **Review round 2 (2026-12-04).** One High: endpoint verification shared the layer's handle map without its lock (a concurrent map write could crash a replica) and changed a live endpoint's limit from an unstored body; it now builds a throwaway adapter and touches no live state. Medium: a path change on the same origin kept the key (any base URL change now shreds it, reported by the write itself); an operator alias to `auto` could take over a tenant-only name (the tenant's names resolve first, and conflicts list virtual aliases). Low: more metadata services hard-denied (Azure WireServer, GCP IPv6, `fd00:ec2::/64`), every RFC 6052 layout read inside the local-use NAT64 prefix, one `path.Match` glob semantics for every deployment id (the round-1 widening reverted), retired credential handles freed after their last attempt, overlays of replaced snapshots never cached, one directory load per request, rate-limited refusal logs, CIDR list caps, `control_plane.endpoints.loop_id`, and `/v1/models` honouring `tenant_endpoints: deny`. Allocations unchanged.
- **Review round 3 (2026-12-04).** Low only: a retired credential handle could be dropped while a re-created credential used it (the drop is now one-shot and canceled on reuse); a tenant-only model captured its name under `tenant_endpoints: deny` (routing now skips the overlay then); a gemini-wire `upstream_model` could carry `..` or `/` into the URL path (refused); a stray Release is clamped and counted. Allocations unchanged.
- **Released as v0.10.0 on 2026-12-04** (P17 fa04c33, release prep f0bf9f1): CI and the release workflow pass; https://github.com/itszarmik/Switchyard/releases/tag/v0.10.0.


## P18: Policies at runtime (policies in Postgres, inheritance, tenant-tightened policies, rule expressions)

**Goal:** make routing policy a runtime object. Today policies live only in the configuration, so every change (a new cost cap, a model deny-list, a rule for one tenant's batch traffic) is a config edit and a reload of every replica, and tenants cannot shape their own routing at all. P18 stores policies in Postgres alongside tenants and keys (synced within about a second), adds inheritance (`extends`) so a fleet of policies shares one base, lets a tenant author its own policies that can only tighten what the operator gave it, and adds a small, safe rule-expression language (`when:`) for conditions the fixed match fields cannot express.

**Decisions (2026-12-04)**

- **Policy objects.** A policy has the same body as a config policy (profile, allowed profiles, allow/deny/prefer/require_tags, substitution, routing mode, baseline model, cost cap, on_unmet, rules, cache, prompt cache, hedging, shadow, tenant_endpoints) plus `extends`. Operator policies are global and managed with the operator token; tenant policies belong to one tenant and are managed by the operator or that tenant's admin tokens. Config policies keep working unchanged and win on an id clash (a database policy with a config policy's id is refused on create and skipped with a reason if the config later adds that id, as P14 does for tenants).
- **Inheritance.** `extends: <policy id>` names one parent (config or operator policy; a tenant policy may also extend its own tenant's policies). Chains are at most 4 deep and acyclic. Inheritance is flattened at compile time: the child's set fields override the parent's, block fields (cache, prompt cache, hedging) merge field by field, and rules are the child's followed by the parent's. Config policies can use `extends` too.
- **Tenant policies only tighten.** A tenant policy must extend the policy the operator assigned to that tenant (directly or through its own policies), and for every request its effective policy is the parent's effective policy tightened by the child, the same rule as P2's tightening headers: allow lists intersect, deny lists and required tags accumulate, cost caps and quality bars take the stricter value, profiles stay within the parent's allowed set, hedging and caching can be turned down or off but not up, and `routing_mode`, `baseline_model`, shadow sampling and `tenant_endpoints: allow` stay the operator's. Tightening is computed per request from the two resolutions, so no combination of rules can loosen. Tenant tokens may assign their own tenant policies to their own keys; assigning a tenant's base policy stays operator-only.
- **Rule expressions.** A rule may have `when:`, an expression ANDed with its `match:` block. The language is built in (no dependencies): literals (strings, numbers, booleans, lists), attributes (`model`, `profile`, `task`, `difficulty`, `key.id`, `key.tags`, `tags.<key>`, `header("name")`, `stream`, `has_tools`, `has_images`, `est_input_tokens`, `time.hour` and `time.weekday` in UTC), operators (`== != < <= > >= && || ! in`), `glob(s, pattern)` with path.Match semantics, and `has(...)`. It is parsed and type-checked at load or create time (bounded: 1,024 characters, depth 32, 128 nodes), compiled to closures, evaluated without allocating, with no regular expressions, loops or user functions, and a type error is a validation error with its position. An expression that reads content-derived attributes (`task`, `difficulty`, `est_input_tokens`) makes the rule a quality rule, with the same restrictions as today (it can raise the quality bar, never steer governance).
- **Runtime.** Database policies are compiled together with the config's into an immutable engine overlay, built once per change of policy rows or config snapshot (not per request), the way P17 builds tenant endpoint overlays. A request of a tenant whose policy is from config pays nothing extra. A policy that fails validation after a config reload (a removed profile, model or embedding model) is skipped with a reason and a metric; tenants and keys that reference a missing policy fail closed as today (P14's dangling-reference rule).
- **Features wired at startup.** A database policy can only use the semantic cache, the exact cache, shadow sampling or prompt-cache affinity when that feature is running on the gateway; otherwise the write is refused with 400 `feature_not_enabled` (so it never silently does nothing). Turning a feature on still needs the config change and restart that P8/P12 require.
- **Cache keys.** Cached auto-routed entries are keyed by the policy id and a hash of its flattened content, so editing a policy or one of its ancestors never serves an entry routed under the old rules.
- **Explain.** Route explain shows the inheritance chain, the policy's content hash, and a rule trace: for every rule in order, whether it matched or the first condition or sub-expression that failed. The trace is built only for explain, never on the hot path.
- **Admin API.** `GET/POST /admin/v1/policies`, `GET/PUT/DELETE /admin/v1/policies/{id}` (operator) and `GET/POST /admin/v1/tenants/{id}/policies`, `GET/PUT/DELETE …/policies/{policy}` (operator or that tenant's tokens), with ETags, strict decoding, a size limit, audit lines, `?dry_run=true` (validate and return the flattened policy without storing it) and limits (policies per tenant, default 20; rules per policy, default 64). Deleting a policy that a tenant, key or child policy references is refused with 409 `policy_in_use` listing the referrers.
- **Validation is shared.** One `config.CheckPolicy` validates a single policy against the loaded config (profiles, models, aliases, the judge, the embedding model, prices for 1h cache writes, routing timeouts), used by config load, the admin API and the directory build.

**Scope**

- `internal/policy/expr`: lexer, parser, type checker, compiler to closures; exhaustive tests including fuzzing of the parser and evaluator; an allocation test on evaluation.
- Config: `extends` and `when` for config policies and rules; flattening; `CheckPolicy`; JSON DTOs for policy bodies (with exact decimal prices and durations) shared by storage and the admin API; configdoc.
- Policy engine: compile with inheritance and expressions, an overlay of database policies, tenant tightening, the content hash, the explain trace, `BenchmarkResolve` with allocations reported.
- Control plane: migration 0009 (`cp_policies`), stores and contract tests, syncer, directory (dangling and skip reasons), admin routes with tenant scope, key policy assignment by tenant tokens.
- Gateway: the engine overlay behind every `g.policy` use (routing, embeddings, models, known-caller checks), the cache key, explain.
- Docs: README "Policies and rules", DESIGN §13 (expressions, inheritance, tightening; drop the stale fields) and §17.2, configuration reference, admin API, runbook (rolling out a policy change, a policy skipped after a reload), CHANGELOG.
- **Deferred:** a policy UI, policy versions history and rollback, scheduled policy changes, A/B splits between policies, per-tenant profiles.

**Acceptance** (written 2026-12-04)

- [x] Expressions: the grammar, types and limits are enforced at load/create with positioned errors; evaluation matches a reference table of cases; parser and evaluator are fuzzed without panics; evaluation allocates nothing; content attributes make a rule a quality rule.
- [x] Inheritance: chains up to 4 flatten as specified for config and database policies; cycles, missing parents and deeper chains are refused; rules order child before parent.
- [x] Tenant policies: for a table of parent/child pairs and requests, the child's effective policy is never looser than the parent's on any field (property test over random policies and requests), and operator-only fields cannot be set.
- [x] Through the binary: a policy created with the operator token routes a tenant's requests within the sync interval on a second gateway (Postgres integration test), an update changes routing on the next request after sync, and a delete of an in-use policy is refused.
- [x] A tenant token can create, change and delete its own tenant's policies and assign them to its own keys; other tenants' policies answer 404; operator policies and base-policy assignment answer 403.
- [x] Editing a policy or an ancestor changes the cache key, so no entry routed under the old policy is served.
- [x] A database policy that needs a feature not running is refused with `feature_not_enabled`; one invalidated by a config reload is skipped with a reason and a metric, and its tenants fail closed.
- [x] Explain shows the chain, the content hash and the rule trace; the trace costs nothing outside explain.
- [x] Requests of tenants on config policies are unchanged: existing tests pass, `BenchmarkExecute` allocations are unchanged, and `BenchmarkResolve` for a database policy is within a few allocations of a config one; the overlay is not rebuilt per request.
- [x] Docs as listed in Scope.
- [x] `make check`, `make test-integration`, helm-lint, configdoc check, config validate and catalog lint pass.

**Outcome (2026-12-04, builder)**

All eleven criteria pass with automated tests (unit, fuzz, the admin API over the memory store, the store contract on Postgres, and two gateway binaries on Postgres with two fake upstreams); the mapping is in the builder report. In short:

- **Expressions** (`internal/policy/expr`, stdlib only): lexer, depth-bounded recursive-descent parser that type-checks as it goes, compiler to typed closures, explain evaluator; 118 reference cases, 117 exact positioned-error cases, 0 allocations per `Eval`, `FuzzCompile` and `FuzzEval` clean for 30 s each. Numbers are float64 (difficulty is fractional), not int64 as first sketched.
- **Config:** `extends` and `when`; flattening (`PolicyResolver`: set fields override, block fields merge field by field, explicit zeros kept, rules child then parent, depth 4 hops, cycles and missing parents refused naming the chain); `config.CheckPolicy` (the per-policy validators factored out of config loading, used by the admin API and the directory build); the JSON body DTO (`PolicyBody`, exact decimal prices, duration strings, strict decoding, presence-tracked so defaults and inheritance match the YAML); `PolicyHash`; `control_plane.policies` (restart-only `enabled`, limits).
- **Engine:** `when` rules (pooled environment: no per-request allocation), `WithPolicies` overlays (reusing unchanged compiled policies), tenant policies resolved twice and tightened (`TenantAllow` as a second glob set; property test over 15,000 resolutions), `Trace` for explain, content hashes. `BenchmarkResolve`: config 3, database 3, `when` 3, tenant 8 allocations (config was 3 before P18).
- **Control plane:** migration 0009 `cp_policies` (in the head query and the syncer); memory and Postgres stores with a shared contract (limits, chain scope/cycle checks and referrers inside the write; tenant and key policy references checked inside their writes; tenant delete cascades); the directory's `PolicySet` (validated, skipped with `invalid_policy`/`bad_extends`/`id_collision`/`dangling_tenant`/`unreadable`, `switchyard_policy_skipped{policy,reason}` with the `tenant_policy` bucket, reused when nothing changed); dangling references fail closed; admin routes with ETags, dry runs, audit lines, `policy_in_use`, `operator_only_field`, `feature_not_enabled`, and tenant-token key assignment of own policies only.
- **Gateway:** every policy consumer goes through `snapshot.engine()` (one atomic load; the overlay built once per snapshot and policy set, never cached for a replaced snapshot, dropped on commit); auto cache keys carry the policy's content hash (and a tenant policy's base's); explain adds `policy_chain`, `policy_hash`, `base_policy` and `rule_trace`.
- **Benchmarks:** `BenchmarkExecute` 234/253, `BenchmarkExecuteBYOK` 188/192/192, `BenchmarkExecuteEndpoint` 139/187, `BenchmarkRoute200` 964, router `BenchmarkDecide` 614 allocations, all unchanged; new `BenchmarkExecutePolicy` 204 (config policy) / 204 (the same policy from the database) / 206 (a tenant policy over it).
- **Design calls beyond the brief:** the id `default` is reserved for the configuration (a database `default` would silently re-route every policy-less tenant, config ones included); a tenant token may change a key's policy only when the key's current policy is none or its own (otherwise it could drop an operator-assigned key policy); a tenant policy must root in the tenant's base, and at request time always tightens against the tenant's current base; incomparable cache scopes (`key` against `user`) turn both caches off; the Go field `Rule.When` is `WhenExpr` (configdoc rewrites the word "When" in every comment otherwise).
- **Review round 1 (2026-12-05).** Two reviewers (A: policy semantics and engine; B: control plane, admin, gateway) found 2 High, 5 Medium and 4 Low issues, each with a failing probe that is now a named regression test; all fixed. High: a database policy extending a configuration policy that itself extends another lost that policy's own fields and kept its hash after an ancestor edit (loaded configuration policies are final: `Meta.Flat`; differential test over the example config and generated chains); tenant-written globs gave unbounded CPU per request, 12.5 s for one chain (a linear-time, path.Match-exact matcher in `internal/policy/glob`, fuzzed against path.Match; tenant patterns at most 256 bytes, 16 stars and 16 classes; a tenant's glob reads at most 4 KiB; at most 32 globs and 2,048 evaluation units per tenant chain, checked on write; the worst valid chain resolves in about 0.4-0.5 ms). Medium: a tenant policy could raise the quality bar past its base's ceiling and a budget downgrade (clamped); explain showed operator rule literals to any API key (redacted outside the caller's own tenant rules; the operator's CLI sees all); stores accepted references to deleted operator policies, so a racing delete left dangling references (resolved inside the write against tombstones and the configuration's ids; re-creating a deleted id needs it unreferenced); `control_plane.policies.enabled: false` left database policies in force (now out of force, deletes allowed). Low: tenant tokens could enumerate operator policies through `extends` errors (one fixed answer, checked before any lookup; dry runs audited); tenant tokens read the whole shared base (inherited rules by name and source only); a stale policy set's overlay could be cached and old snapshots rebuilt per call (overlay on the snapshot, cached only while current); `DELETE ?dry_run=true` deleted (400). Concerns addressed too: one clock and one directory load per request; tenant prefer before the base's; `tenant_rule` in the log and explain; the hash covers selectable profiles; `policy_breaks_children` (409 unless `?force=true`); per-replica feature degradation (`switchyard_policy_degraded`); the skipped gauge never reads empty; docs for header() and Host, rollouts, per-key policies. Allocations: see the builder report.
- **Review round 2 (2026-12-09).** Reviewer A (engine, limits) and reviewer B (control plane, admin, gateway) found 3 Medium and 4 Low issues, each with a probe now ported as a named regression test; all fixed. Medium: an ordinary edit of a tenant or key whose policy was a database policy failed on the reference (the row's own policy is valid unless the patch sets one); class-heavy tenant patterns within the round-1 caps cost 16 ms per request, and 8,000 small headers cost a header scan per condition (classes are one table lookup per ASCII byte, a tenant pattern's classes have at most 32 ranges, counted into the budget; header conditions look up by canonical name; policy headers parsed once in one pass); tenant lists were unbounded and merged quadratically, 26 ms for a 64 KiB deny list (at most 64 entries per tenant list, counted into the budget; set-based merge; the router caches each glob's matching deployments, so a maximal star-heavy tenant deny list costs a decision over 200 deployments 0.17 ms instead of 4.8 ms). Low/Low-Medium: the tenant caps applied to lists inherited from the operator's base (flattening records each field's source; only what the tenant wrote counts); the matcher's byte index overflowed with 256 distinct bytes in a chunk (uint16); a tenant profile warning passed through when the tenant's profile did not apply; creating a policy silently adopted tenants and keys still naming its id (409 `policy_id_referenced` unless `?adopt=true`). Concerns addressed: stores without the configuration's ids fail closed; a row a configuration id shadows can be deleted; a reload compiles the new directory's policies for the staged snapshot before committing; `/v1/models` and explain load the directory once; `POST /admin/v1/explain` (operator full trace on the live gateway; tenant tokens their own keys with the API key's view); docs for the 4 KiB glob limit (tighten unless a header matches) and `policy_breaks_children` (best effort). The worst valid tenant chains (literal, star, class, mixed; a maximal deny list; 1 or 8,000 headers) resolve in 0.12-0.49 ms.
- **Review round 3 (2026-12-10).** Both reviewers found the round-2 router glob cache thrashing past 1,024 globs (A20 = B21, Medium: one tenant's 20 policies, or 17 tenants' maximal deny lists, made decisions slower than with no cache and evicted everyone's entries); it is replaced by a `router.GlobIndex` built with the policies (the configuration's per snapshot, the database's per overlay, reusing the previous index; equal sets stored once; length and literal-byte prefilters; parallel matching), read by decisions with no lock or allocation: 0.04 ms per decision rotating 20 policies from 8 goroutines (1.8 ms without), 0.07 ms for 20 tenants' maximal lists in turn; 480,000 globs index in about 15 MB and 0.15-0.25 s. B20 (Low-Medium): a replaced snapshot served the overlay primed at its own reload forever (now dropped once its directory is in force: `Staged.Settle`, and on first use of its set). A21 (Low): non-ASCII subjects walked every class range per byte, 5.7 ms for a valid chain (now a binary search over merged ranges per chunk: 1.0 ms; the worst-case test covers non-ASCII, mixed-script and invalid UTF-8 values, 0.04-0.93 ms). Concerns: the runbook says to delete a shadowed row only after every replica runs the configuration defining the id; a reload builds the directory and primes it outside the directory lock (0.84 s + 0.07 s for 2,500 policies, which syncs no longer wait on); explain never decrypts a stored credential.
- **Released as v0.11.0 on 2026-12-10** (P18 f7fc71d, CI timing fix 655613f, release prep d407d9a): CI and the release workflow pass; https://github.com/itszarmik/Switchyard/releases/tag/v0.11.0.


## Post-MVP backlog

- **SaaS:**
  - Policies in Postgres are P18; still open: policy version history and rollback, scheduled policy changes, A/B splits between policies.
  - Tenant endpoints are P17; still open: background endpoint health probes, mTLS and custom CA bundles for tenant endpoints, cluster-wide concurrency limits.
  - A control-plane UI, billing export, and a ClickHouse usage sink.
  - Budget utilization for database tenants via the admin API (the gauge covers config budgets only; P14).
- **Platform:**
  - Gemini embeddings and safety settings through the native adapter (deferred from P11).
  - Normalizing reasoning parameters across providers.
  - Prompt caching beyond P12: OpenAI's explicit `prompt_cache_breakpoint` (GPT-5.6+), Gemini explicit `cachedContents`, cache-aware budget admission, and mid-conversation Anthropic markers for steps that add 20 or more blocks (beyond the lookback).
  - Request coalescing across replicas (in-process coalescing and hedging are done: P6, P15).
  - Opt-in, sampled, redacted payload logging, and per-tenant cache encryption.
  - Price sync from provider pricing pages.
- **Routing:**
  - Rule expressions and policy inheritance are P18 (a built-in expression language rather than CEL).
  - A learned estimator sidecar, cascades, and an LLM-based assessor used only when the economics justify it.
  - Exploration traffic to keep latency statistics fresh.
