# Switchyard: Cost-Aware Inference Gateway

**Architecture & Design Document**

| | |
|---|---|
| Status | Draft for review. No implementation code has been written. |
| Version | 0.1, 2026-11-09 |
| Companion | [PLAN.md](PLAN.md): phases, milestones and acceptance criteria |
| Working name | *Switchyard*, after the rail yard where cars are sorted onto the right track. The name appears in the binary, the `X-Switchyard-*` headers, `SWITCHYARD_*` env vars and the `sy_` key prefix, so rename it before Phase 0 if you'd prefer another. |

> **Where to focus your review.** The decisions that matter most are the language (§8.1), the routing semantics and the default for model substitution (§9, §9.6), the quality model (§10), the semantic-cache defaults (§11.3) and how savings are defined (§12.4). Open questions are collected in §23.

**Contents:** 1 Summary · 2 Goals, non-goals, assumptions · 3 Terminology · 4 High-level architecture · 5 API surface · 6 Core components · 7 Request data flow · 8 Tech stack · 9 Routing decision logic · 10 Quality scoring · 11 Caching strategy · 12 Cost tracking, budgets & savings · 13 Policies & rule engine · 14 Reliability · 15 Observability · 16 Configuration · 17 Security · 18 Deployment: self-hosted & SaaS · 19 Project structure · 20 Testing strategy · 21 Decision log · 22 Risks · 23 Open questions

---

## 1. Summary

Switchyard is an OpenAI-compatible HTTP gateway that sits between applications and LLM providers. For each request it:

1. works out what the request needs: capabilities, context size, and how hard it looks;
2. picks the **cheapest deployment** (a model on a particular provider) that meets the caller's quality, latency, compliance and budget constraints;
3. serves the response from **cache** when that is safe;
4. **retries and fails over** when a provider misbehaves;
5. records what the request **cost** and what it **would have cost** without the gateway.

Customers switch by changing `base_url` and the API key. Nothing else in their code changes.

**Key decisions** (rationale and alternatives are in §21):

- **Go.** One static binary running as stateless replicas. Python/FastAPI is the runner-up (§8.1).
- **The OpenAI Chat Completions schema is the canonical internal format.** Each provider gets an adapter that translates to and from it.
- **Routing is a transparent constrained optimization, not a black box.** Hard filters are applied first, then quality, cost and latency are estimated, the cheapest eligible deployment is chosen, and a fallback chain is attached. Every decision can be explained, including through `POST /switchyard/v1/route/explain`.
- **Quality v1 combines per-model quality priors with a heuristic estimate of request difficulty.** It sits behind an interface that a learned router can replace later.
- **Model substitution is opt-in.** A concrete model name is honored, and Switchyard picks the cheapest *provider* for that model. Routing across models happens for `model: "auto…"` or when a policy enables `equivalent` substitution. An **observe mode** reports projected savings without changing any response.
- **Redis holds caches and hot counters** in two roles: an evictable *cache* and a non-evictable *state*. **Postgres is the usage ledger.** In-memory implementations serve tests and a zero-dependency quickstart.
- **Exact caching is opt-in per policy. Semantic caching is off by default.** When enabled, it is partitioned by an exact fingerprint of the conversation context, uses a high similarity threshold, and fails open.
- **Retries and fallbacks happen only before the first byte reaches the client.**

## 2. Goals, non-goals, assumptions

**Goals (MVP)**

| # | Goal |
|---|---|
| G1 | Drop-in OpenAI compatibility. Official SDKs work unchanged for chat, streaming, tool calls and JSON mode; only `base_url` and the key differ. |
| G2 | Route across OpenAI, Anthropic, Google, OpenAI-compatible hosts (Together, Fireworks, Groq and others) and self-hosted servers (vLLM, Ollama, TGI). |
| G3 | Exact and semantic caching with strict tenant isolation. |
| G4 | Per-request cost, budgets, and savings reporting. |
| G5 | Policy rules: allow/deny lists, preferences, quality thresholds, budgets and per-request caps. |
| G6 | Logs, metrics and traces good enough to operate the gateway *and* to trust its decisions. |
| G7 | Retries, fallback and circuit breaking. |
| G8 | Configuration-driven: no model, price or provider is hard-coded. |
| G9 | Easy to self-host, and structured so it can become multi-tenant SaaS without a rewrite. |

**Non-goals for the MVP:** the Responses, Assistants, Batch, Realtime, audio, image-generation and fine-tuning endpoints · a web UI (Grafana and JSON APIs instead) · ML routing in the hot path (the interface is ready, §10.7) · billing and invoicing · multi-region active-active · the SaaS control plane (only its seams, §18) · content moderation and guardrails.

**Assumptions**

- A trusted operator writes the config. Tenants don't supply provider URLs in the MVP.
- Provider-reported token usage is the source of truth for cost.
- MVP scale: one region, up to about 2k requests/s per replica, tens of tenants, and up to about 200 deployments in the catalog.
- Request heuristics are tuned for English first.

**Gateway SLOs.** These are measured against a zero-latency fake upstream, so they cover only what Switchyard itself adds.

| SLI | Target |
|---|---|
| Added latency on the non-cached path, without semantic lookup, for requests ≤ 32 KB | p50 ≤ 2 ms · p99 ≤ 10 ms |
| Semantic-cache lookup (embedding plus vector search) | ≤ 50 ms with a local embedder, ≤ 150 ms remote; a timeout counts as a miss |
| Exact-cache hit, end to end | p99 ≤ 5 ms with Redis on the same network |
| Errors caused by the gateway itself | < 0.01 % of requests |
| Availability | If at least one eligible deployment is healthy, the request succeeds. |
| Cost accuracy | Ledger cost = provider-reported usage × the price snapshotted at request time, exact to 1e-9 USD. |

## 3. Terminology

| Term | Meaning |
|---|---|
| **Provider** | An upstream endpoint plus its credentials, for example `openai`, `anthropic`, `together` or `gpu-cluster`. |
| **Model** | A logical model in the catalog, with capabilities and quality priors, for example `llama-3.3-70b`. |
| **Deployment** | A model served by one provider, with its own price, limits and health. Its ID is `model@provider`, as in `llama-3.3-70b@together`. Routing chooses between deployments. |
| **Catalog** | The set of models and deployments. It is config data. |
| **Profile** | A routing objective plus constraints, selected with `model: "auto:<profile>"`. Examples: `cheap`, `balanced`, `quality`, `fast`. |
| **Policy** | Governance attached to a tenant or key: allowed models, budgets, caching, substitution mode and rules. |
| **Principal** | An authenticated caller: its tenant, key, policy and tags. |
| **Plan** | The ordered deployments to try for one request: a primary plus fallbacks. |
| **Commit point** | The moment the first response byte goes to the client. After it, a retry is no longer possible. |
| **Baseline** | The model the request would have used without Switchyard. Savings are measured against it. |

## 4. High-level architecture

```
          Applications (OpenAI SDKs, LangChain, curl, …)
                        │  OpenAI wire format · Authorization: Bearer sy_…
                        ▼
          Load balancer / ingress (TLS)
                        │
┌───────────────────────▼──────────────────────┐         ┌──────────────────────────┐
│  Switchyard replicas · stateless · N ≥ 1     │──OTLP──►│ OpenTelemetry collector  │
│  :8080 public API   ·   :9090 admin/metrics  │◄─scrape─│ Prometheus · Grafana     │
└─────┬────────────┬────────────┬───────────┬──┘         └──────────────────────────┘
      │            │            │           │
      ▼            ▼            ▼           ▼
 Redis cache  Redis state  Postgres    Upstream providers (HTTPS, pooled)
 exact cache  budgets      usage       OpenAI · Anthropic · Google Gemini
 + vectors    rate limits  ledger      Together · Fireworks · Groq · …
 allkeys-lru  noeviction   reports     vLLM · Ollama · TGI (self-hosted)
```

Inside a replica, each request runs through the pipeline in §7, built from the components in §6.

**Design principles**

1. **Stateless data plane.** All shared state lives in Redis or Postgres, so replicas scale horizontally and deploys can roll.
2. **The hot path waits only on what it must:** in-memory auth, the Redis cache, Redis budget admission and the upstream call. Ledger writes, cache writes and statistics updates happen asynchronously.
3. **Every external boundary is an interface:** providers, stores, key and config sources, and the quality estimator. Tests use in-memory fakes, and a SaaS build can swap implementations later.
4. **Decisions are pure functions** of the request and snapshots of the policy, catalog and health state. That makes them testable, explainable and reproducible.
5. **Optimizations fail open; money and security fail closed.** Cache, semantic lookup and latency statistics fail open. Auth, hard budget caps and per-request cost caps fail closed.
6. **Config snapshots are immutable** and are swapped atomically. A request runs start to finish on the snapshot it began with.

## 5. API surface

**Public listener** (default `:8080`, API-key auth)

| Endpoint | Phase | Notes |
|---|---|---|
| `POST /v1/chat/completions` | P1 | Streaming and non-streaming, tools, `response_format`, vision inputs. |
| `GET /v1/models` | P1 | The catalog models and virtual models (`auto:*` and aliases) this key may use. |
| `POST /v1/completions` | P2 | Legacy. Served natively where the deployment supports it, otherwise through a chat shim, which is flagged in the `X-Switchyard-Shim` header. |
| `POST /v1/embeddings` | P2 | Picks the cheapest *provider* for the requested model and never switches models, because vectors from different models aren't interchangeable. |
| `POST /v1/responses` | P13 | OpenAI's Responses API, stateless (§5.1). Served natively on deployments with the `responses` capability, otherwise through the chat shim (`X-Switchyard-Shim: chat`). `GET`/`DELETE /v1/responses/{id}`, `input_items`, `cancel` and `input_tokens` answer 404 `unsupported_endpoint`. |
| `GET /switchyard/v1/usage` | P4 | Cost and savings report for the caller's own tenant. |
| `POST /switchyard/v1/route/explain` | P5 | Dry run. Returns the routing decision and its reasons without calling any upstream. |
| `GET /healthz`, `GET /readyz` | P0 | Liveness, and readiness with dependency checks and the config version. |

Gateway-specific endpoints sit under `/switchyard/v1/…` so they can't collide with future OpenAI paths.

**Admin listener** (default `127.0.0.1:9090`, admin token): `/metrics`, `/admin/v1/usage`, `/admin/v1/providers` (health, breakers, latency stats), `/admin/v1/config` (effective config with secrets redacted), `/admin/v1/reload`, `/admin/v1/cache/purge`, and the control plane's `/admin/v1/tenants` and `/admin/v1/keys` (P14, §17.2; every endpoint in [admin-api.md](admin-api.md)).

**How the `model` field is resolved**

| `model` value | Meaning |
|---|---|
| A catalog ID, e.g. `gpt-5-mini` | That model, on its cheapest healthy deployment. A different model is used only if the policy enables `equivalent` substitution (§9.6). |
| `model@provider`, e.g. `llama-3.3-70b@together` | Pins both the model and the provider. Useful for debugging and benchmarks. |
| `auto` or `auto:<profile>` | Routes across every model the policy allows, under the profile's constraints. Plain `auto` uses the policy's default profile. |
| An alias, e.g. `code-review` | An operator-defined name for any of the above. |
| Anything else | `404 model_not_found`, in OpenAI's error format. |

**Request headers** (all optional). A header can choose among options the policy allows and can tighten its limits. It can never exceed them.

| Header | Effect |
|---|---|
| `X-Switchyard-Profile` | Selects a profile, if the policy allows it. |
| `X-Switchyard-Max-Cost-Usd` | Lowers the per-request cost cap. |
| `X-Switchyard-Min-Quality` | Raises the quality floor. |
| `X-Switchyard-Max-TTFT-Ms`, `X-Switchyard-Timeout-Ms` | Tighten the time-to-first-token target or the deadline. |
| `X-Switchyard-Task`, `X-Switchyard-Difficulty` | Hints for the quality assessor (§10.6). |
| `X-Switchyard-Cache` | Per-request cache control: `off`, `no-store` or `exact-only`. |
| `X-Switchyard-Tags` | Cost-attribution tags such as `team=search,feature=autocomplete`, stored in the ledger. Count and length are bounded. |

**Response headers:** `X-Request-Id` · `X-Switchyard-Model` (the catalog model that served the request) · `X-Switchyard-Provider` · `X-Switchyard-Profile` · `X-Switchyard-Route-Reason` (for example `cheapest_eligible`, `pinned`, `fallback:upstream_503` or `quality_relaxed`) · `X-Switchyard-Cache` (`miss`, `exact` or `semantic`) · `X-Switchyard-Attempts` · `X-Switchyard-Cost-Usd` · `X-Switchyard-Upstream-Request-Id`. The cost header is sent only for non-streaming responses, because a stream's cost isn't known until after its headers have gone out; streaming costs are available from the usage API. The body's `model` field carries the upstream's own model string, so it names what actually answered.

**Errors** use OpenAI's envelope, `{"error": {"message", "type", "param", "code"}}`, with `type` following OpenAI's conventions.

| Situation | Status | `code` |
|---|---|---|
| Missing or invalid gateway key | 401 | `invalid_api_key` |
| Gateway rate limit hit | 429 | `rate_limit_exceeded` |
| Budget exhausted (`on_exhausted: block`) | 429 | `budget_exceeded`, with type `insufficient_quota` as in OpenAI's quota errors and `Retry-After` set to when the window resets |
| No deployment satisfies the hard constraints | 400 | `no_eligible_model`; the message names the constraints that ruled everything out |
| Unknown model | 404 | `model_not_found` |
| Non-retryable upstream 4xx, such as a context too long for every candidate | the upstream's status | the upstream's code where it maps, e.g. `context_length_exceeded` |
| Every attempt failed | 502, 503 if every circuit is open, 504 at the deadline | `upstream_error`, `no_healthy_upstream`, `timeout` |

### 5.1 Responses API (P13)

`POST /v1/responses` serves OpenAI's Responses API, which its Agents SDK uses, without storing anything (D20). A Responses request is decoded (`model`, `input` a string or an array, `stream` a boolean), checked for the features that need stored state, then translated into a chat request. That chat request is what routing reads, for every attempt: capabilities (with the capability view below), the policy, the assessor, the input estimate (the larger of the translation's and the body's as native sends it, without replayed reasoning items' `encrypted_content`; `input_file` data counts at its byte size, pessimistic on purpose so admission and cost caps never undershoot; every image part, `file_id` images included, counts as an image and requires `vision`), budgets, the soft-profile downgrade and prompt-cache affinity (§11.4) work as for chat completions. There is no response cache for this endpoint yet. Each attempt then takes its deployment's path, so a fallback may mix them:

- **Native**: an OpenAI-wire deployment with the `responses` capability gets the client's body byte for byte, except `model` (the `upstream_model`) and `store`, forced to `false` (appended when absent), and `cache_control` markers, removed unless the provider sets `forward_cache_control` (on items, `instructions` items, content parts, `function_call_output` parts and tools), and `call_id`s longer than 40 characters, shortened deterministically, both as for chat. Dropping a parameter works as for chat on the names Responses shares (`temperature`, `top_p`, `top_logprobs`, `parallel_tool_calls`); dropping `logprobs` also removes the `message.output_text.logprobs` include value. The JSON comes back as is, and the stream's named events are relayed one by one with their names; it ends at `response.completed`, `.incomplete` or `.failed`, and a body (or a `[DONE]`) that ends before one is an upstream failure. A forwarded `response.failed` ends the stream for the client, and the attempt counts as a billed server error for health and logs. Usage is read from `input_tokens` (with `input_tokens_details.cached_tokens` and `cache_write_tokens`) and `output_tokens` (with `output_tokens_details.reasoning_tokens`), as prompt and completion tokens. Native attempts are not offered for shadow comparison, as for native legacy completions.
- **Chat shim** (`X-Switchyard-Shim: chat`): every other deployment gets the chat translation, and the chat answer, or each stream chunk, is translated back by a per-request converter. The translated request asks for `stream_options.include_usage` (the Anthropic and Gemini adapters report a stream's usage only then), except on an OpenAI-wire deployment without `stream_usage`, which gets it without `stream_options`.

**Capability view.** Catalog capabilities describe Chat Completions, but the `responses` capability means the deployment serves the Responses API natively *with its function tools*. So for a `/v1/responses` request, a native deployment (OpenAI-wire with `responses`) has `tools`, `parallel_tools` and `forced_tools` whatever its list says: the router's capability filter takes them from a per-candidate hook (`router.Input.Extra`, through `catalog.RankWith`), so they are neither missing nor dropped there, and the candidate's explanation notes "capabilities from the native Responses API: …" (visible through the explain endpoint, which takes Responses bodies). This is what lets GPT-6, which calls tools only through the Responses API (its chat list has no `tools`), take function-calling Responses requests. Only these three are widened: they are what a function-tools request derives from its chat translation, and the Responses API itself provides them; `json_schema`, `vision` and the rest are the model's own and hold on either API. Shim candidates still need the capabilities as listed, and chat completions, legacy completions and embeddings never set the hook.

A Responses request and its chat equivalent cost the same: accounting reads the chat usage on the shim, and the normalized Responses usage natively. The usage event, the access-log line and the metrics carry the endpoint `/v1/responses`.

**Refused everywhere** (400 `unsupported_parameter`, `param` named, before routing): `previous_response_id` and `conversation` (stored state), `item_reference` input items (stored items; also in the SDKs' form without `type`, an object with only an `id`), `background: true` (stores the response until it is retrieved), and `prompt` (reusable prompts; OpenAI shuts them down on 2026-11-30). The message says to send the whole conversation as `input`, replaying output items, which is the Responses docs' own recipe for `store: false`.

**Refused on the shim** (the completions-shim rule: only native deployments are planned, and 400 `unsupported_parameter` naming the parameter when none is eligible): tools other than `function` (web search, file search, computer use, code interpreter, MCP, image generation, local shell, shell, apply patch, tool search, programmatic tool calling, `custom`, `namespace`, and any other type), `tool_choice` other than a mode or a function (`allowed_tools`, built-in tool choices), `input_file` parts, images given by `file_id`, function-call outputs with images or files, built-in tool call items and other unknown item types in the input, unknown content part types, a `text.format` other than `text`, `json_object` or `json_schema`, `truncation: auto`, and `include` values other than `reasoning.encrypted_content` and `message.output_text.logprobs`. None has a Chat Completions equivalent. Malformed input (an item without a type or a role, a `function_call` without `call_id` or `name`, and so on) is a 400 on every path, with `param` `input`, `tools` or the field concerned; error messages never echo client text (type names only when they look like identifiers).

**Request mapping** (Responses → chat):

| Responses | Chat request | Notes |
|---|---|---|
| `instructions` (string) | a leading `system` message | An `instructions` item array is translated like `input`. |
| `input` (string) | one `user` message | |
| `message` item, or an item with `role` and no `type` | a message with that role (`user`, `assistant`, `system`, `developer`) | `id`, `status` and `phase` are dropped. |
| content `input_text`, `output_text` | `{type: text, text}` | `cache_control` on a part is kept (P12, for Claude); annotations and logprobs are dropped. |
| content `input_image` (`image_url`, `detail`) | `{type: image_url, image_url: {url, detail}}` | `file_id` images are refused on the shim. |
| content `refusal` (assistant) | an assistant `{type: refusal, refusal}` part | |
| `function_call` items | `tool_calls` of an assistant message, `id` = `call_id` | Consecutive calls join one assistant message, and so does a call right after an assistant message. |
| `function_call_output` | a `tool` message, `tool_call_id` = `call_id` | An `output` of parts is flattened to its text. |
| `reasoning` items | dropped | OpenAI's encrypted reasoning means nothing to other providers. |
| `tools[]` `{type: function, name, description, parameters, strict}` | `{type: function, function: {name, description, parameters, strict}}` | An omitted `strict` stays omitted: Responses' "try strict first" default is not reproduced. `defer_loading` and the like are dropped. |
| `tool_choice` `auto`/`none`/`required` | as is | |
| `tool_choice` `{type: function, name}` | `{type: function, function: {name}}` | |
| `parallel_tool_calls` | as is | |
| `text.format` `text` | omitted | |
| `text.format` `json_object` | `response_format {type: json_object}` | |
| `text.format` `json_schema` `{name, schema, strict, description}` | `response_format {type: json_schema, json_schema: {name, schema, strict, description}}` | |
| `text.verbosity` | `verbosity` | |
| `reasoning.effort` | `reasoning_effort` | `reasoning.summary` is dropped; adapters map or validate the effort as for chat. |
| `max_output_tokens` | `max_completion_tokens` | |
| `temperature`, `top_p` | as is | Dropped for a deployment without `sampling`, as for chat. |
| `top_logprobs` | `logprobs: true` and `top_logprobs` | |
| `include: [message.output_text.logprobs]` | `logprobs: true` | `reasoning.encrypted_content` is accepted and has no effect. |
| `metadata`, `user`, `safety_identifier`, `prompt_cache_key`, `service_tier` | as is | |
| `stream` | `stream`, with `stream_options.include_usage: true` | |
| `prompt_cache_retention` | as is | Chat Completions takes it too. |
| item-level `cache_control` on a `message` or `function_call_output` item | the chat message's `cache_control` | P12: the Anthropic adapter honors message-level markers. |
| `cache_control` on `function_call_output` parts | the tool message keeps its text parts, with their markers | Without markers the parts are flattened to one string. |
| `store`, `truncation: disabled`, `prompt_cache_options`, `context_management`, `max_tool_calls`, `stream_options`, unknown fields | dropped | The shim sends only what it maps. `prompt_cache_options` is Responses-only (the research documents it for Responses only), so it is dropped. |

**Response mapping** (chat → Responses object):

| Responses field | From |
|---|---|
| `id`, `object`, `created_at` | a new `resp_` id, `response`, the chat `created` (now when absent) |
| `status`, `incomplete_details` | `completed`; finish reason `length` → `incomplete` with reason `max_output_tokens`, `content_filter` → `incomplete` with reason `content_filter` |
| `completed_at` | now, when completed; null otherwise |
| `model` | the chat answer's `model`, which is what the chat endpoint reports |
| `output` | a `message` item (`msg_` id, role `assistant`) with an `output_text` part (`annotations: []`, `logprobs` from the chat logprobs) and/or a `refusal` part, when the answer has text or a refusal; then one `function_call` item per tool call (`fc_` id, `call_id` the chat tool call id, which keeps the Gemini adapter's `gm1_` ids, `name`, `arguments`). Items are `completed`, or `incomplete` when the response is. |
| `usage` | `input_tokens` = prompt tokens, `input_tokens_details.cached_tokens` and `cache_write_tokens` (always present, as the SDKs require), `output_tokens` = completion tokens, `output_tokens_details.reasoning_tokens`, `total_tokens` |
| `error` | null; `{code: server_error, message}` on `response.failed` |
| echoes | `instructions`, `max_output_tokens`, `parallel_tool_calls` (default true), `reasoning`, `temperature` and `top_p` (default 1), `text` (default `{format: {type: text}}`), `tool_choice` (default `auto`), `tools` as sent, `top_logprobs`, `user`, `safety_identifier`, `prompt_cache_key`, `service_tier`, `metadata` (default `{}`); `store: false`, `previous_response_id: null`, `truncation: disabled`, `background: false` |

The shim returns no reasoning items.

**Stream events** (chat stream → Responses stream). Every event is a named SSE event, `event: <type>` then `data: <json>`, whose payload carries `type` and `sequence_number`, from 0 and strictly increasing; there is no `[DONE]`.

| When | Events |
|---|---|
| First chunk (or the end, for an empty stream) | `response.created`, `response.in_progress` (the response with status `in_progress`, empty output, null usage) |
| First text | `response.output_item.added` (the message, empty content), `response.content_part.added` (`output_text`, empty text) |
| Each text delta | `response.output_text.delta` (`item_id`, `output_index`, `content_index`, `delta`, `logprobs`) |
| First refusal, each refusal delta | `response.output_item.added` if needed, `response.content_part.added` (`refusal`), then `response.refusal.delta` |
| A tool call's first delta | `response.output_item.added` (`function_call` with `call_id`, `name`, empty `arguments`, status `in_progress`) |
| Each arguments delta | `response.function_call_arguments.delta` (`item_id`, `output_index`, `delta`) |
| The end, each item in output order | a message: `response.output_text.done` (full text) or `response.refusal.done`, `response.content_part.done`, `response.output_item.done`; a call: `response.function_call_arguments.done` (full arguments), `response.output_item.done` |
| Last | `response.completed` or `response.incomplete`, with the whole response and its usage |
| Failure after the commit | `response.failed` (status `failed`, `error {code: server_error, message}`, the items so far) |

Output indexes follow first appearance, so parallel tool calls streamed interleaved by index get their own items in the order they began. The stream's final response equals the JSON answer for the same chat answer, and the official SDK's accumulator rebuilds it; tests check both. One exception: text that resumes after a tool call starts a new message item after that call, so a stream keeps the model's order (`[message, function_call, message]`), while the JSON answer, whose chat message has a single content, gives `[message, function_call]`. A native stream that fails after the commit ends with an `error` event, the API's own form: the upstream's own (its code and message, scrubbed as upstream error bodies are: canonical re-encoding, nothing holding the provider key) when it sent one, else the gateway's (`code` `upstream_error`). A native JSON answer without `usage` is estimated as a chat answer without usage is, from its output text and arguments.

**Shim errors name chat fields.** An adapter's 400 for a translated request (for example an image URL the Messages API cannot take) names the chat translation, `messages[i]…` with `param` `messages`: message `i` is the `i`-th translated message, after the leading `system` message when `instructions` is set, and function calls joined into one assistant message count once. The gateway's own refusals name the Responses field (`input`, `tools`, …).

**Explain.** `POST /switchyard/v1/route/explain` takes a Responses body (one with `input` and no `messages`) and explains it as `/v1/responses` routes it, through the same `responsesRoute`: the capability view's note ("capabilities from the native Responses API: …") appears in the native candidate's `notes`.

## 6. Core components

Dependencies point downward:

```
transport        server · api/openaiapi · api/syapi · api/adminapi
application      gateway          per-endpoint pipeline; the only code that knows the order of steps
domain           policy · quality · router · executor · cache · promptcache · budget · ratelimit · usage · catalog · health
infrastructure   providers/{openai,anthropic,gemini} · store/{redis,postgres,memory} · sse · telemetry
shared kernel    schema           canonical OpenAI-shaped types, used by every layer
composition      app              builds every component from a config snapshot; no globals
```

Domain packages own their interfaces, adapters and stores implement them, and only `app` imports the concrete implementations.

| Component | Responsibility |
|---|---|
| `server` | Listeners and middleware: request ID, trace extraction, panic recovery, body and header limits, access log, graceful shutdown. |
| `schema` | Lossless Chat Completions request, response and chunk types. Unknown fields are kept for pass-through. Also validation, and extracting the capabilities a request needs. |
| `api/*` | HTTP handlers, the OpenAI error envelope, and request-header parsing. |
| `gateway` | Orchestrates the pipeline for each endpoint. |
| `auth` | Turns an API key into a `Principal`. Also handles the admin token, with constant-time comparison. |
| `config` | Loads config, expands secret references, validates, builds the immutable `Snapshot`, and hot-reloads. |
| `catalog` | Models, deployments, prices, capabilities, quality priors, aliases, and lookup indices over them. |
| `policy` | Builds the `EffectivePolicy`: the base policy, then the first matching rule, then header tightening. |
| `quality` | The `Assessor` (category, difficulty, signals) and the `Estimator` (a quality estimate per candidate). |
| `router` | Builds the candidate set, applies hard filters, computes estimates, ranks, and produces a `Plan` with an explanation. |
| `executor` | Runs the attempt loop over a plan: timeouts, retries with backoff, the retry budget, breakers, concurrency limits, and the stream commit point. |
| `providers` | One adapter per wire protocol. `openai` covers every OpenAI-compatible upstream; `anthropic` speaks the Messages API; `gemini` speaks Google's native generateContent API. Adapters normalize errors and usage. |
| `sse` | A robust SSE reader and writer, an aggregator that turns chunks into a full response, and replay that turns a full response back into chunks. |
| `cache` | The exact and semantic caches, key derivation, `Embedder` and `VectorIndex`. |
| `promptcache` | Prompt-cache affinity (§11.4): a request's prefix chain of hashes, the client's `cache_control` markers, and the affinity store (memory or Redis) that remembers which deployment's provider cache holds a prefix. |
| `budget` | Atomic admission of estimated cost, then settlement with the actual cost. |
| `ratelimit` | Per-key requests-per-minute and concurrent-stream caps, using GCRA in Redis. |
| `usage` | Cost calculation, usage events, the asynchronous batched sink, reporting queries and savings. |
| `health` | Per-deployment latency statistics (TTFT and throughput), the breaker registry, and in-flight counts. |
| `telemetry` | `slog` setup, the Prometheus registry and metrics, and the OpenTelemetry tracer. |

### 6.1 Contract sketch

Illustrative signatures, not final code:

```go
// providers: one implementation per wire protocol.
type Adapter interface {
    Chat(ctx context.Context, d catalog.Deployment, req *schema.ChatRequest) (*schema.ChatResponse, error)
    ChatStream(ctx context.Context, d catalog.Deployment, req *schema.ChatRequest) (Stream, error)
    Embed(ctx context.Context, d catalog.Deployment, req *schema.EmbeddingRequest) (*schema.EmbeddingResponse, error)
}
type Stream interface {
    Next() (*schema.ChatChunk, error) // io.EOF at the end
    Usage() usage.Tokens              // complete once the stream has ended
    Close() error
}
// Every adapter error is a *providers.Error{Kind, Status, RetryAfter, Provider, Message}.

// quality: heuristic now, learned later.
type Assessor interface {
    Assess(req *schema.ChatRequest, h Hints) Assessment // category, difficulty, signals
}
type Estimator interface {
    Estimate(ctx context.Context, a Assessment, candidates []catalog.Deployment) []float64
}

// router
type Router interface {
    Plan(ctx context.Context, in Input) (Plan, error) // ordered attempts plus an explanation
}

// cache
type Embedder interface {
    Embed(ctx context.Context, text string) ([]float32, error)
}
type VectorIndex interface {
    Search(ctx context.Context, partition string, v []float32) (hit Hit, found bool, err error)
    Put(ctx context.Context, partition string, v []float32, entryKey string, ttl time.Duration) error
}

// Seams that let a SaaS build swap implementations without touching the pipeline.
type ConfigSource interface {
    Load(ctx context.Context) (*config.Snapshot, error)
    Watch(ctx context.Context) <-chan struct{}
}
type KeyStore interface {
    Lookup(ctx context.Context, keyHash [32]byte) (auth.Principal, error)
}
type CredentialResolver interface {
    Resolve(ctx context.Context, tenant, provider string) (Credential, error)
}
type UsageSink interface {
    Record(ev usage.Event) // never blocks; batches internally
}
```

### 6.2 Provider adapters

**`openai` adapter.** It serves OpenAI and every OpenAI-compatible upstream: Together, Fireworks, Groq, vLLM, Ollama, TGI, and, if configured so, Gemini through Google's OpenAI-compatible endpoint. The body is forwarded losslessly, with two exceptions: a tool-call id longer than OpenAI's 40 characters (such as the gemini adapter's, below) is replaced by `call_` + the first 32 characters of the unpadded base64url SHA-256 of the id, the same in the assistant call and the tool message, so a conversation can move from Gemini to an OpenAI-wire deployment; and the Anthropic-style `cache_control` markers clients put on messages, content parts, tools and tool functions are removed (P12, §11.4), since OpenAI caches prefixes on its own, unless the provider sets `forward_cache_control: true`. A request with neither is still forwarded byte for byte. These upstreams differ in what they support, such as usage reporting in streams, parallel tool calls, `json_schema`, `seed` and `logprobs`. Each deployment declares those differences as capabilities in the catalog, so they live in data rather than in code branches.

**`anthropic` adapter (Messages API).** Anthropic positions its OpenAI-compatible endpoint for testing and comparison, not production, and that endpoint doesn't expose every feature, so the MVP speaks the native Messages API.

| OpenAI (canonical) | Anthropic Messages API |
|---|---|
| `system` and `developer` messages | The top-level `system` field, concatenated in order |
| Consecutive messages with the same role | Merged into one message's content blocks |
| `max_tokens` / `max_completion_tokens` | `max_tokens`, which Anthropic requires; defaults to the policy cap or the model maximum |
| `stop` | `stop_sequences` |
| `temperature` (0–2), `top_p` | `temperature` (0–1; a value above 1 makes the deployment ineligible), `top_p` |
| `tools[].function{name, description, parameters}` | `tools[]{name, description, input_schema}` |
| `tool_choice`: `auto`, `required`, `none`, `{function}` | `{type: auto}`, `{type: any}`, `{type: none}`, `{type: tool, name}` |
| Assistant `tool_calls[]`, with arguments as a JSON string | `tool_use` blocks, with input as a JSON object |
| `tool` role messages | A user message with `tool_result` blocks, linked by `tool_use_id` |
| `image_url` parts, as a data URL or https URL | `image` blocks with a base64 or URL source |
| `response_format: json_schema` | Native structured output where the catalog says the model supports it; otherwise a single forced tool whose input is returned as the content |
| `user` | `metadata.user_id` |
| `n > 1`, `logprobs`, `seed`, frequency and presence penalties | Unsupported. The deployment becomes ineligible, or the parameter is dropped if `drop_unsupported_params` is set. |
| `finish_reason`: `stop`, `length`, `tool_calls`, `content_filter` | `stop_reason`: `end_turn` or `stop_sequence`, `max_tokens`, `tool_use`, `refusal` |
| `cache_control` on a content part (text, `image_url`), a system or developer content part, a tool or its function, and on a whole message (its last block; a tool message's `tool_result`, which also takes a marker from one of its content parts) | `cache_control` on the block or tool it translates to, the client's object forwarded as is (`ttl` included). Anthropic validates it: more than 4, or a 1-hour marker after a 5-minute one, is its 400, answered as a client error (P12, §11.4) |
| (no client `cache_control`, policy `prompt_cache.breakpoints: auto`) | `{"type":"ephemeral"}` (or with `"ttl":"1h"`) on the last client system block, else the last tool, and on the last block of the last message |
| `usage.prompt_tokens`, `prompt_tokens_details.cached_tokens`, `cache_write_tokens`, `cache_write_1h_tokens`, `completion_tokens` | The sum of `input_tokens`, `cache_read_input_tokens` and `cache_creation_input_tokens`; `cache_read_input_tokens`; `cache_creation_input_tokens`; `cache_creation.ephemeral_1h_input_tokens` (message_start in streams, merged from message_delta); `output_tokens` |
| `chat.completion.chunk` deltas for content and `tool_calls[i].function.arguments`, a finish chunk and a usage chunk | `message_start`, `content_block_start/delta/stop` (`text_delta`, `input_json_delta`), `message_delta`, `message_stop`. `ping` is dropped or becomes a keep-alive comment; `error` becomes an error event. |
| Retryable errors | 429 rate limited, 529 overloaded, 5xx |

**`gemini` adapter (native `generateContent` API, P11).** Google's OpenAI-compatible endpoint is beta and drops what matters for cost and tool use: cached-token and thinking-token reporting, forced tool choice, JSON mode, long Gemini 4 output, and the thought signatures that Gemini 3 and 4 require back on multi-turn function calls (standard OpenAI clients drop the field the compat endpoint uses). So the `google` provider speaks the native, stateless v1beta API: `POST {base_url}/models/{model}:generateContent`, or `:streamGenerateContent?alt=sse`, with `base_url` such as `https://generativelanguage.googleapis.com/v1beta`. The key goes only in the `x-goog-api-key` header, never in the URL. `type: openai` with the compatibility endpoint still works.

| OpenAI (canonical) | Gemini generateContent |
|---|---|
| `system` and `developer` messages | `systemInstruction` text parts, in order |
| `user` / `assistant` messages | `user` / `model` contents. Consecutive user messages are merged; an assistant message merges into the one before only if that one has no function calls, so each model content with calls is one step |
| `tool` messages | One `user` content of `functionResponse{id, name, response}` parts per run of tool messages, in order, never interleaved with the calls. The name comes from the matching assistant tool call (none matching: 400). A JSON-object result is the `response`; other text becomes `{"result": text}` |
| Assistant `tool_calls[]` | `functionCall{id, name, args}` parts, with the thought signature as the `thoughtSignature` sibling of each step's first call (see below) |
| `tools[].function{name, description, parameters}` | `tools[].functionDeclarations[]{name, description, parametersJsonSchema}`, the JSON Schema as is; none without parameters |
| `tool_choice`: `auto`, `none`, `required`, `{function}` | `functionCallingConfig.mode` `AUTO`, `NONE`, `ANY`, `ANY` with `allowedFunctionNames`. Without `tool_choice`, no `toolConfig` |
| `parallel_tool_calls` | Not sent: Gemini calls in parallel and has no switch, so `false` is not honored |
| `image_url` as a base64 data URL (png, jpeg, webp, heic, heif) | `inlineData{mimeType, data}`. The gateway does not fetch https URLs. Routing cannot see the difference (both need `vision`), so the adapter refuses such a request at call time: it falls back to the next deployment of the plan, and a plan of only Gemini deployments answers 400 |
| `response_format`: `json_object`, `json_schema` | `generationConfig.responseMimeType: application/json`, plus `responseJsonSchema` for `json_schema` |
| `max_tokens` / `max_completion_tokens` | `maxOutputTokens` (thinking included); not sent when absent |
| `stop` | `stopSequences` (at most 5) |
| `reasoning_effort` `none`, `minimal`, `low`, `medium`, `high`, `xhigh` | `thinkingConfig.thinkingLevel` `LOW`, `LOW`, `LOW`, `MEDIUM`, `HIGH`, `HIGH`: clamped to the levels every current model accepts. Gemini 3.8 Flash and 4 cannot turn thinking off and reject `MINIMAL`; `XHIGH` exists only on Gemini 4 Neon and Hydrogen, and elsewhere is a 400 that does not fall back, which under `auto` the client could not avoid. Never `thinkingBudget` or `includeThoughts` |
| (always) | `store: false` |
| `n > 1`, `logprobs`, `seed`, `temperature`/`top_p`, penalties | Never sent. The catalog lists none of these capabilities, so the gateway excludes the deployment or drops them; the adapter refuses any that still reach it (unsupported). `user` is not sent |
| A trailing assistant message (prefill) | Unsupported |
| `choices[0].message`: `content`, `tool_calls` with arguments as a JSON string | Candidate 0's text parts concatenated (`thought` parts skipped), `functionCall` parts; a missing `functionCall.id` is made up |
| `finish_reason` `stop`, `tool_calls`, `length`, `content_filter` | `STOP` (`tool_calls` when there are calls), `MAX_TOKENS` and `CONTINUATION`, `SAFETY`, `RECITATION`, `BLOCKLIST`, `PROHIBITED_CONTENT`, `SPII`, `ESCALATION`, `IMAGE_*`. `OTHER`, `LANGUAGE`, `NO_IMAGE`, `UNEXPECTED_TOOL_CALL`, `TOO_MANY_TOOL_CALLS` and unknown values are `stop` (or `tool_calls`). `MALFORMED_FUNCTION_CALL` and `MALFORMED_RESPONSE` are unsupported: they depend on the request, so they fall back to another deployment but are not retried, and count neither toward the breaker nor the provider error-rate alert (a 502 if nothing else serves it). `MISSING_THOUGHT_SIGNATURE` is a 400 client error. Google billed all three answers: the error says so (`Billed`) and carries the answer's usage, which the gateway charges (§12.2), and so do the shadow runner, the judge, `switchyard eval` and the embedder's spend caps |
| A blocked prompt | `promptFeedback.blockReason`, no candidates, HTTP 200: empty content, `finish_reason: content_filter` |
| `id`, `model` | `chatcmpl-` + `responseId`; `modelVersion` (else the upstream model). `responseId` is also the upstream request id |
| `usage.prompt_tokens`, `cached_tokens`, `completion_tokens`, `reasoning_tokens` | `promptTokenCount` (cached included) + `toolUsePromptTokenCount`; `cachedContentTokenCount`; `candidatesTokenCount` + `thoughtsTokenCount`; `thoughtsTokenCount`. The ledger charges cached at `cached_input` and thinking once, at `output` |
| `chat.completion.chunk` deltas, a finish chunk and a usage chunk | SSE `data: <GenerateContentResponse>` events, no `[DONE]` (the body's end ends the stream); usage is cumulative, the last counts; text deltas as they arrive, function calls when the finish reason arrives (a call split over events, same id, is merged); a `data:` object with a top-level `error` ends the stream with an error of its code's kind |
| Errors | 400 `INVALID_ARGUMENT` client error, except ErrorInfo `API_KEY_INVALID` (auth) and an input-token-limit message (context length); 400 `FAILED_PRECONDITION`, 401, 402, 403 auth; 404 not found; 408, 504 timeout; 413 context length; 429 rate limited, with `RetryInfo.retryDelay` (else `Retry-After`); 500, 503 and other 5xx server error. Bodies are kept, as OpenAI envelopes, only for the client-visible kinds and never when they contain the key |

**Thought signatures in tool-call ids.** Gemini returns a `thoughtSignature` on the first `functionCall` part of each step and rejects the next request (400) if the current turn's steps lack them. The adapter keeps no state: the tool-call id it returns is `gm1_` + unpadded base64url of a flags byte, the first 6 bytes of SHA-256 of the upstream model, the uvarint length of Gemini's id, the id, the signature (its decoded bytes when standard base64 gives the same text back, else the text) and a 4-byte SHA-256 check. The id uses only `[A-Za-z0-9_-]`. On the way back each assistant `tool_calls[].id` and `tool_call_id` is decoded:

- An id the adapter made for the same upstream model: Gemini's id goes in `functionCall.id` and `functionResponse.id`, and the step's first call gets its signature back byte for byte.
- An id the adapter made for another Gemini model: its decoded Gemini id is sent, but never the signature, which only the model that made it accepts.
- Any other id (another provider's, hand-written, cut short or edited, which the check catches): sent as the client wrote it.

The first call of every step that does not get its own signature (the last two cases, and a call Gemini returned unsigned) gets Google's documented skip value `skip_thought_signature_validator`, since a current-turn step without a signature is a 400 that does not fall back; no other call ever gets one. Signatures on text parts are dropped: Google recommends returning them but does not check them, so a long text-only conversation may lose a little quality.

A signature of n bytes makes an id of about 4n/3 + 30 bytes (374 bytes for 256, 1,398 for 1 KiB, 5,494 for 4 KiB). Other providers cap tool-call ids: OpenAI rejects one over 40 characters with a 400 (`string_above_max_length`), which would fail every later turn of a conversation that moved there through `auto`, substitution or fallback. So the `openai` adapter shortens ids over 40 characters, and the `anthropic` adapter ids over 64 (Anthropic documents no limit; the bound is defensive), each to the same 37-character hash in the call and its result. Nothing maps them back: the client keeps the original ids, which still decode if the conversation returns to Gemini. A client that itself cuts long ids gets the skip value, not an error. Long ids also count toward the gateway's input estimate (body bytes / 4).

**Long output.** Google refuses `maxOutputTokens` above 32,768 on non-streaming calls to Gemini 4 Carbon, and without one caps them at 32,768, thinking included. A non-streaming request whose output limit is above 32,768 is therefore sent to `streamGenerateContent` and the stream aggregated into the normal JSON response (for every model; it is harmless elsewhere). The limit is the client's `max_tokens` or `max_completion_tokens`, else the catalog's `max_output_tokens`; without a client limit no `maxOutputTokens` is sent, so the stream gets the model's default. Only the provider's total timeout bounds the call, as for any non-streaming call, and its TTFT is the time to the first event. Google advises timeouts of at least 15 minutes for long Gemini 4 Carbon output; the shipped configs keep the google provider's `total` at 10m, the default `routing.request_timeout`, which caps every call, and say to raise both to serve it.

Deferred: embeddings, safety settings, explicit caches, continuation tokens, service tiers.

## 7. Request data flow

```
 #  stage            what happens                                              exits with
 1  ingress          request id, trace context, header and body limits         413
 2  authenticate     Bearer key → SHA-256 → Principal (in-memory directory)    401
 3  rate limit       per-key GCRA + concurrent-stream cap (Redis state)        429
 4  decode           JSON → ChatRequest; validate; required capabilities       400
 5  assess           category, difficulty, signals (local, microseconds)
 6  resolve policy   base ⊕ first matching rule ⊕ header tightening
 7  resolve target   model field → pinned | equivalent | auto:<profile>        404
 8  cache lookup     exact (GET), then semantic (embed + KNN, ≤ 150 ms)        hit → 12
 9  route            candidates → hard filters → estimates → ranked plan       400
10  admit            reserve estimated cost against budgets (atomic)           429
11  execute          attempt loop: adapter call; retry or fall back by error   502 · 503 · 504
12  respond          OpenAI-shaped JSON or SSE stream + X-Switchyard-* headers
13  post-process     async: settle budget · ledger event · cache write ·
                     metrics · latency stats · end span
```

**Rate limits (step 3, as built in P7)**

- **Request rate.** GCRA per key: the key's `rate_limit`, else its tenant's. The counters are shared through the state Redis in a Lua script that reads the server's `TIME`, or kept in memory with `storage.mode: memory`. Cache hits are charged like any other request. An over-limit request gets `429 rate_limit_exceeded` with `Retry-After` in whole seconds, rounded up. After a reload that raises a limit, a key's stored arrival time is clamped, so the new rate applies within one interval.
- **Concurrent streams.** The cap is taken once the request is known to stream, after decoding, and it covers cached replays too. A slot is a lease in a Redis sorted set, heartbeated while the stream lives and released on every exit path, so a crashed replica can't leak slots.
- **Failures.** A circuit around the Redis limiter skips the store after a failure. `rate_limits.fail_mode` decides: `open` (the default) serves the request, `closed` answers `503 rate_limit_unavailable`. A client that disconnects during the limiter call is not counted as a store error.
- **Failed authentication.** Limited per client address (the TCP peer, IPv6 grouped by /64), in memory and per replica, at `rate_limits.auth_failures_per_minute`. The key is checked first, then one atomic step decides and charges, so valid keys never count. An address over the limit gets 429 whatever it sends. The admin API shares the same guard.

**Streaming specifics**

- Steps 1–10 are the same. In step 11, the executor **waits for the first upstream event before committing**, that is, before sending `200` and the SSE headers. Until then, failures are retried or failed over exactly as for non-streaming requests.
- **After the commit point there are no retries.** An upstream failure is sent as `data: {"error": {…}}`, which the OpenAI SDKs raise as an API error, and the stream closes.
- Each upstream event is translated into a `chat.completion.chunk` and flushed immediately. A tee also feeds the aggregator, which drives usage, cost and the cache write.
- Switchyard **always asks the upstream for usage**; for OpenAI-wire upstreams that means `stream_options.include_usage`. The usage chunk is forwarded only if the client asked for it.
- **A client disconnect cancels the upstream request**, so the customer doesn't pay for tokens nobody will read. Usage is then estimated from the aggregated text and flagged `estimated`, and nothing is cached.
- Optionally, Switchyard sends SSE comment keep-alives (`: ping`) while it waits for a slow first token, for intermediaries with short idle timeouts. This is off by default.
- A **cache hit on a streaming request** is replayed as a minimal valid stream: a role chunk, a content or tool-call chunk, a finish chunk, an optional usage chunk, then `[DONE]`.

**What each upstream outcome does**

| Upstream outcome | Behavior |
|---|---|
| Connection error, 5xx, 529 overloaded, or TTFT timeout | Retry once with jittered backoff, then move to the next candidate. |
| 429 with a `Retry-After` that fits within the deadline | Wait and retry the same deployment; otherwise go to the next candidate. The deployment also cools down briefly. |
| 400 or 422 invalid request | Returned to the client unchanged, with no retry and no fallback; another provider would reject it too. |
| 401 or 403 on *our* provider credential | Move to the next candidate and alert, since this is a config problem. The refusal is the key's, not the deployment's (P16): after `breaker.consecutive_failures` in a row the deployment's operator-key circuit opens: the operator's key is kept off it for `breaker.open_for`, then `breaker.half_open_probes` attempts with the operator's key probe it (a success, or a stream's first event, closes it; a refusal opens it again; an attempt admitted before it opened cannot close it), with the breaker's metrics under `scope="operator_key"`. The deployment's breaker stays closed, so tenants calling it with their own keys keep it. Successes with the operator's key, streamed or not, end the run of refusals. |
| 404 model, or context length exceeded | Move to the next candidate, which may have a larger context window. |
| Content filter or refusal | Returned unchanged. Switchyard **never shops a refused request around** to a more permissive provider. |

## 8. Tech stack

### 8.1 Language: Go (recommended) vs Python/FastAPI

| Criterion | Go | Python (FastAPI) |
|---|---|---|
| Hot-path overhead and tail latency | Low and predictable. There's no GIL, so JSON and SSE translation run on all cores. | Good with asyncio and uvloop, but CPU work on the event loop (JSON, SSE translation, hashing) inflates p99. Using several cores means running several processes. |
| Thousands of long-lived streams | A goroutine costs a few KB, and `context` cancellation propagates naturally to upstream calls. | Works with asyncio, but cancellation and cleanup are easier to get wrong. |
| Self-hosting and operations | One static binary in an image of roughly 30 MB, with no runtime to install. | An interpreter plus dependencies, larger images, and worker tuning. |
| Provider SDKs | Not needed. Speaking HTTP directly gives full control of retries, timeouts and streaming. | Official SDKs exist, but a gateway would bypass their retry logic anyway. |
| ML ecosystem (embeddings, classifiers) | Thin, so models are called over HTTP. | Rich, and models can run in-process. |
| MVP velocity | Somewhat slower | Faster |
| Precedent | Performance-focused gateways are mostly Go or Rust, such as Bifrost (Go) and TensorZero (Rust). | LiteLLM, the most widely used open-source gateway, is Python. |

**Decision: Go.** Switchyard sits in the hot path of every LLM call, so customers will judge it on added latency, streaming robustness, memory per connection and how easy it is to run, and those are Go's strengths. Python's real advantage is ML, and the design keeps that door open. Embeddings and learned quality scoring sit behind HTTP-shaped interfaces (`Embedder`, `Estimator`), so a Python sidecar can be added if routing ever needs heavyweight models. The offline evaluation tooling in Phase 8 runs outside the hot path and could even be written in Python.

Python would be the better choice if the team were Python-only, load were modest, and in-process ML routing were the main differentiator. Rust has the best raw performance, but iteration is slower and fewer people can contribute; Go is fast enough when the upstream call takes 100 to 10,000 times longer than the gateway's own work. TypeScript (Node or Bun) suits edge runtimes, but it shares Python's single-event-loop CPU caveat, and deploying it is harder than deploying a static binary.

### 8.2 Libraries and tools

| Concern | Choice | Notes |
|---|---|---|
| Language | Go. go.mod sets the oldest supported release as the minimum (`go 1.26.0`); development and CI use the current stable release (1.27). | Built with `CGO_ENABLED=0` for a static binary. `go vet` rejects standard-library APIs newer than the go.mod minimum. |
| HTTP server | stdlib `net/http` with method and path patterns | No framework needed; middleware are small functions. |
| Upstream HTTP | stdlib client, with one tuned `Transport` per provider | Keep-alive pools, HTTP/2 and per-provider timeouts. |
| JSON | `encoding/json`, plus `json.RawMessage` for pass-through fields | Profile before switching to a faster codec. |
| SSE | A small in-house reader and writer | Fuzz-tested. Handles `event:` lines (used by Anthropic), comments, CRLF and multi-line data. |
| Config | YAML via `go.yaml.in/yaml/v3` with `KnownFields(true)`, our own `${…}` expansion, and hand-written validation | Errors name the exact path, e.g. `models[3].deployments[0].pricing.input: must be ≥ 0`. |
| Cache and state store | Redis 8 via `redis/go-redis/v9` | Redis 8 bundles the query engine used for vector search. Valkey works for the exact cache and counters; for vectors it needs a search module or another `VectorIndex` backend. |
| Ledger | Postgres ≥ 15 via `jackc/pgx/v5`, with `pressly/goose` migrations embedded in the binary | |
| Logging | stdlib `log/slog` with the JSON handler | |
| Metrics | `prometheus/client_golang` | |
| Tracing | OpenTelemetry Go SDK with the OTLP exporter | Vendor-neutral: works with Jaeger, Tempo, Honeycomb, Datadog, Langfuse and others. |
| Circuit breaker | `sony/gobreaker/v2` | Small and proven. |
| Request IDs | UUIDv7 via `google/uuid` | Time-ordered, which keeps ledger indexes compact. |
| Embeddings for the semantic cache | Any embedding deployment in the catalog | OpenAI's embeddings API, or a self-hosted TEI or Ollama for operators who don't want prompts to leave their network. |
| Tests | stdlib `testing`, `go-cmp`, `rapid` for property tests, `miniredis` (which runs Lua), `testcontainers-go`, and the official `openai-go` SDK for conformance | |
| Build and release | Make, `golangci-lint`, `govulncheck`, GoReleaser, a distroless static non-root image, and an SBOM | |

## 9. Routing decision logic

### 9.1 Inputs

- **Request features.** Estimated input tokens: bytes ÷ 4 plus per-message overhead, adjusted by a per-model `token_ratio` from the catalog. Expected output tokens: `min(max_tokens, routing.expected_output_tokens)`, which defaults to 500. The capabilities the request requires: tools, vision, `json_schema`, `n > 1`, logprobs, seed, temperature range, reasoning parameters. The assessment (category and difficulty) and any client hints.
- **Effective policy.** Allow and deny lists, preferences, required tags, profile, substitution mode, cost cap and budget state.
- **Catalog.** Deployments with their prices, context windows, capabilities, quality priors, tags and latency hints.
- **Live state (per replica).** Breaker state, latency EWMAs, and in-flight requests against `max_concurrency`. Remaining budget comes from Redis.

### 9.2 Algorithm

```
1 candidates    pinned       → deployments of the requested model (or the single pinned deployment)
                equivalent   → every allowed model; quality bar = q̂(requested model) − max_quality_drop
                auto:<prof>  → every allowed model; quality bar = profile.min_quality
2 hard filters  never relaxed; every exclusion is recorded with its reason
                · allow/deny, required tags (region, zdr, self_hosted)
                · capabilities and parameter support
                · context_window ≥ (est_input + expected_output) × 1.1
                · breaker not open; in-flight < max_concurrency
                · est_cost ≤ min(max_cost_per_request, remaining budget)
3 estimates     q̂ (§10.4), est_cost, est_ttft, est_duration
4 soft checks   q̂ ≥ quality bar; latency ≤ profile/header targets
                if nothing passes: relax latency first, then quality (take the best available),
                unless the policy says on_unmet: reject; record the relaxation
5 rank          preference tier → objective (cost or latency) → the other metric → config order
6 plan          primary + up to N−1 fallbacks (N = 3 by default); each fallback slot prefers
                a provider that is not already in the plan
```

- **Cost estimate** (cache-aware since P12, §11.4): `est_cost = cached × cached_input_price + (est_input − cached) × p + expected_output × output_price`. `cached` is, on the deployment whose provider reported caching a prefix of the request (the affinity match), the lesser of `est_input` and the tokens recorded for it, when the request can read it: always on providers that cache implicitly, and on a deployment that caches at breakpoints (Anthropic, or a `type: openai` provider with `forward_cache_control`; `catalog.Deployment.CachesAtBreakpoints`, the one test for this) only when a breakpoint the request carries sits at the matched position, or after it with fewer than 20 blocks between (Anthropic's lookback); 0 everywhere else. `p` is the input price, or on such a deployment the request carries breakpoints to (the client's, forwarded to all of them, or `prompt_cache.breakpoints: auto`, placed only on Anthropic deployments with `prompt_caching`) and with `est_input` of at least 1,024 tokens, the cache-write price (`cache_write_1h` for 1-hour markers), since the uncached rest is then written. An unset cache price falls back as settlement's does. Ranking, `max_cost_per_request` (which bounds the expected spend) and the explanation read this estimate, so a warm deployment wins exactly when staying is cheaper; preference tiers still rank first. The remaining-budget filter reads a *pessimistic* estimate, the one budget admission computes (no cached discount; all input at the cache-write price where breakpoints go; output at admission's own estimate, `max_tokens` or 500), so the two never disagree: a candidate it keeps is never refused for budget once chosen, and none admission would take is excluded. The 1,024 threshold errs toward not charging a write that won't happen (Claude's 5-generation minimum is 512, older models' up to 4,096). OpenAI's GPT-5.6+ implicit write premium is not estimated. The catalog's own `Rank` (used for capability and context filtering, and by `switchyard eval`) and the embeddings cost cap stay input/output-only: they have no affinity, and embeddings no prompt cache.
- **Latency estimates:** `est_ttft` is the EWMA of observed TTFT, and `est_duration = est_ttft + expected_output ÷ EWMA(tokens per second)`. Both come from the catalog's `latency_hint` until a deployment has at least 20 samples. Statistics are kept per replica, which converges quickly and avoids chatter between replicas.
- **Hard vs soft constraints.** Money, compliance and capability limits are never relaxed. Quality and latency targets fall back to best effort by default, so a request isn't failed just because a heuristic thinks it's hard. Any relaxation is visible in headers, logs and metrics.
- **Determinism.** The same inputs and snapshots always produce the same plan. That's what makes the explain endpoint and the tests trustworthy.

### 9.3 Profiles

A profile is a set of constraints plus an objective. Clients pick one with `model: "auto:<profile>"` or the profile header.

| Profile | `min_quality` | Objective | Typical use |
|---|---|---|---|
| `cheap` | 0.65 | cost | Bulk classification, extraction, drafts |
| `balanced` (default) | 0.80 | cost | General application traffic |
| `quality` | 0.92 | cost | User-facing answers where mistakes are expensive |
| `fast` | 0.80 | latency (TTFT) | Interactive UX |

### 9.4 Preferences and spillover

- A policy's `prefer` list, e.g. `["claude-*", "llama-*"]`, puts matching deployments in earlier tiers, and cost decides within each tier.
- A self-hosted deployment priced at its amortized cost and given a `max_concurrency` yields a **spillover** pattern with no extra code: use our own GPUs until they're saturated, then the cheapest paid provider.

### 9.5 Budget-aware routing

The router knows the remaining budget. Candidates that would exceed it are removed by a hard filter. Once spending passes a budget's `soft_at` threshold, the policy switches to that budget's `soft_profile` (for example `cheap`), and the explanation says so.

### 9.6 Model substitution for concrete model names

| Mode | Behavior | Default |
|---|---|---|
| `pinned` | Only deployments of the requested model are considered. Savings come from provider arbitrage, caching and fallback. | ✓ |
| `equivalent` | Any allowed model qualifies if its estimated quality *for this request* is at least the requested model's estimate minus `max_quality_drop` (default 0.05). This is how a customer who keeps sending `gpt-…` names still gets savings. | opt-in |

There is also **`routing_mode: observe`**, which works with either mode or with `auto`. Switchyard serves exactly what was asked for (the baseline model for `auto`), computes the decision it *would* have made, and records the projected savings. It is the zero-risk way to onboard.

### 9.7 Explainability

Every decision produces an `Explanation`. A summary goes into the response headers and the access log, the full explanation is attached to the trace, and `POST /switchyard/v1/route/explain` returns it without calling an upstream (it takes the same request body as chat completions). Here is the output for the second request in §10.5, with the `code-needs-quality` rule from §16.3 matching:

```json
{
  "policy": "default",
  "matched_rule": "code-needs-quality",
  "profile": "balanced",
  "assessment": { "category": "coding", "difficulty": 0.55, "signals": ["code_block", "stack_trace"] },
  "estimates": { "input_tokens": 1500, "output_tokens": 500 },
  "quality_bar": 0.85,
  "candidates": [
    { "deployment": "small@together",  "q": 0.78, "est_cost_usd": 0.00035, "eligible": false, "excluded_by": "quality 0.78 < 0.85" },
    { "deployment": "medium@openai",   "q": 0.86, "est_cost_usd": 0.00175, "eligible": true,  "rank": 1 },
    { "deployment": "large@anthropic", "q": 0.97, "est_cost_usd": 0.01200, "eligible": true,  "rank": 2 }
  ],
  "plan": ["medium@openai", "large@anthropic"],
  "relaxed": []
}
```

## 10. Quality scoring

### 10.1 What is being estimated

For each request, the question is whether a cheaper model is *good enough*. Version 1 has to be simple, explainable, tunable without code changes, and replaceable.

### 10.2 Model quality priors

Each model has a prior `Q(m, c)` between 0 and 1 for each category `c`.

- **Definition.** `Q(m, c)` is the approximate probability that model `m` gives an acceptable answer to a *hard* request in category `c`. Defining it this way means it can be measured (§10.7).
- **Categories in v1:** `general`, `coding`, `reasoning` (math and logic), `extraction` (structured output and classification), `creative`, `tool_use`. A category with no prior falls back to `general`.
- **Seeding.** The priors are set by hand from public benchmarks and leaderboards, normalized, and labeled as starting estimates in the catalog. Operators can override them, and Phase 8 replaces them with measurements taken on the operator's own prompts.
- A per-deployment `quality_offset` covers hosted variants of a model, such as a quantized version.

### 10.3 Request assessment (heuristic `Assessor`)

| Signal | What it looks for | Effect |
|---|---|---|
| Length | Estimated input tokens, log-scaled | Raises difficulty |
| Code | Fenced code, stack traces, dense code-like tokens | Category `coding`; raises difficulty |
| Math and logic | LaTeX, equations, "prove", "derive" | Category `reasoning`; raises difficulty |
| Reasoning cues | "step by step", "trade-offs", "design", "analyze why" | Raises difficulty |
| Constraints | Number of explicit instructions or bulleted requirements | Raises difficulty |
| Conversation depth | Number of turns | Raises difficulty slightly |
| Tools | Tool definitions, or `tool_choice` set to required | Category `tool_use` |
| Strict schema | `response_format: json_schema` | Category `extraction` |
| Simple-task cues | Translate, classify, extract, "one word", short input | Lowers difficulty |

Difficulty is `d = clamp(Σ wᵢ·fᵢ, 0, 1)`, where each feature `fᵢ` is between 0 and 1 and the weights `wᵢ` live in config. The category is the strongest category signal, or `general` if none fires. The assessment also returns the signals that fired, for use in explanations. It makes no network calls and takes microseconds.

### 10.4 The estimate

```
q̂(m, r) = 1 − d(r) · (1 − Q(m, c(r)))      (plus the deployment's quality_offset, clamped to [0, 1])
```

- For a trivial request (`d` near 0), every model scores close to 1, so the cheapest one wins.
- For the hardest requests (`d` near 1), `q̂` approaches `Q`, so only strong models clear the bar.
- In between, the estimate interpolates linearly. This is crude, but it moves in the right direction, is easy to explain, and can be calibrated.

A deployment is eligible on quality when `q̂ ≥ bar`, where the bar comes from the profile, a rule, a header, or the relative bar used by `equivalent` substitution (§9.6).

### 10.5 Worked example

Coding category, `balanced` profile (bar 0.80), with each request assumed to have 1,500 input and 500 output tokens to keep the arithmetic simple. Prices are illustrative.

| Model | `Q(coding)` | $ per 1M tokens, input · output | Estimated cost |
|---|---|---|---|
| S | 0.60 | 0.10 · 0.40 | $0.00035 |
| M | 0.75 | 0.50 · 2.00 | $0.00175 |
| L | 0.95 | 3.00 · 15.00 | $0.01200 |

| Request | d | q̂ S | q̂ M | q̂ L | Routed to |
|---|---|---|---|---|---|
| "Rename `tmp` to `total` in this 10-line function" | 0.20 | 0.92 ✓ | 0.95 ✓ | 0.99 ✓ | S |
| "Fix the failing test", plus a stack trace and 300 lines of code | 0.55 | 0.78 ✗ | 0.86 ✓ | 0.97 ✓ | M |
| "Design a lock-free MPMC queue and argue that it's correct" | 0.90 | 0.64 ✗ | 0.78 ✗ | 0.96 ✓ | L |

Together, the three requests cost about 61 % less than sending all of them to L ($0.0141 instead of $0.036).

### 10.6 Client hints

`X-Switchyard-Task: coding` and `X-Switchyard-Difficulty` (`low`, `medium`, `high`, or a number from 0 to 1) override the heuristic, since the caller often knows best. Rules can also raise or lower quality bars for specific traffic, for example everything tagged `feature=autocomplete`.

### 10.7 How it improves over time

Each step below plugs into the same interfaces.

1. **Calibrate (Phase 8).** `switchyard eval` runs prompt sets against the candidate models. An LLM judge scores each answer pairwise against a reference model. The output is a per-category `Q` with confidence intervals, written as catalog overrides. The same data fits the heuristic's weights to labeled prompts.
2. **Shadow sampling** (opt-in, sampled, budget-capped). A small percentage of live traffic is also sent to the baseline model in the background and judged offline. This measures routed quality against baseline quality, per profile.
3. **Feedback endpoint.** `POST /switchyard/v1/feedback` with a request ID and a score stores the score in the ledger, where it can be joined with routing decisions.
4. **Learned estimator.** For example, a RouteLLM-style classifier served as an HTTP sidecar that implements `Estimator`.
5. **Cascades** in the style of FrugalGPT: try the cheap model, check the answer, and escalate if needed. Only for non-streaming traffic that can tolerate the extra latency.
6. **LLM-based assessor**, used only when it pays for itself, that is, when the price gap between candidates multiplied by the token count is much larger than the assessor's own cost.

### 10.8 Known limitations

Heuristics can be fooled by phrasing, they're English-centric for now, and the priors are estimates rather than guarantees. That's why the defaults are conservative: substitution is `pinned`, observe mode exists, relaxations show up in metrics, and the explain endpoint is always available, with the Phase 8 feedback loop as the long-term fix. Prompt content affects only the quality estimate, never authorization, allow lists, budgets or caps. Inflating difficulty to reach expensive models is capped by the policy's cost limit.

## 11. Caching strategy

### 11.1 Overview

Lookups go to the exact cache, then the semantic cache, then the upstream. Both caches are scoped to the tenant and configured per policy. Cache hits are served even when the budget is exhausted, because they cost nothing, and a cache failure never fails a request.

| | Exact | Semantic |
|---|---|---|
| Matches when | The canonical request hash is identical | The context is identical and the last user message is similar |
| Default | Opt-in per policy (recommended on) | Off |
| Main risk | Stale answers within the TTL; one fixed sample for temperature > 0 | False positives |
| Cost per lookup | One Redis GET, about 0.3 ms | One embedding plus a KNN search, within a 150 ms budget |

### 11.2 Exact cache

- **Key:** `sy:x:v1:{scope}:{nsver}:{sha256(canonical)}`. `canonical` is the sorted-key JSON of every field that affects the output: the resolved target (the model ID, or for `auto` the profile, policy ID and any constraint a header tightened: quality floor, TTFT target and cost cap), messages, tools, `tool_choice`, `response_format`, temperature, `top_p`, `max_tokens`, `stop`, `seed`, `n`, `logprobs`, penalties, reasoning parameters, and any unknown fields passed through. It excludes `stream`, `stream_options`, `user`, `metadata` and Switchyard's own headers.
- **Scope:** the tenant by default, or the key, or the end user (the `user` field), chosen per policy.
- **`nsver`:** a per-tenant namespace version stored in Redis state. Bumping it invalidates everything for that tenant in O(1).
- **Value:** the full `ChatResponse` plus metadata (the serving deployment, the parameters it dropped, and the creation time). Entries are capped at 1 MiB (`cache.max_entry_bytes`). A hit replays the dropped-parameters header the original response carried.
- **Policy check on every hit.** Entries are shared within a scope, but policies differ by key and rule, so a hit (exact, semantic or coalesced) is served only if the entry's deployment passes the request's own effective policy: allow, deny and `require_tags`, and for a pinned concrete model, the same model. Otherwise it counts as a miss (`result="policy"`) and the request is served upstream.
- **Written only for complete, successful responses**, with `finish_reason` of `stop`, `tool_calls` or `length`. Errors, content-filtered responses, partial streams and answers served under a budget-downgraded profile are never cached.
- **Temperature.** Identical requests with temperature above 0 all get the same cached sample. That's right for most applications but wrong for "generate N variations" loops, so `exact.deterministic_only: true` restricts caching to requests with temperature 0 or a seed.
- **Coalescing.** Identical non-streaming misses that arrive at the same time share one upstream call (an in-process singleflight). Coalescing across replicas is post-MVP.
- **Streaming coalescing (P15).** Identical streaming misses (the same exact key, and the same `stream_options` object as sent, so their bytes are the same; the canonical key leaves `stream_options` out, so the stream key adds it back whole) share one upstream stream on each replica: the first leads, as any miss, through an exchange that keeps every event it sends (keep-alives included) in an in-process buffer, by reference (each event's bytes are its own), with room for eight inline; the others replay it from the first event, then follow it live, so every client receives the same bytes. The flights live in a sharded map, so a stream nobody follows costs one allocation and two uncontended locks. The leader never waits for a follower. The buffer holds at most `cache.max_entry_bytes`, past which its oldest events are dropped: a request that has not sent anything by then makes its own call (and none joins any more), and one that has fallen behind the window ends with an error event. **What is shared is what the cache could have served:** a leader whose route a budget downgraded declines to share before its first byte (its followers make their own calls, counted `policy`), as the cache never writes a downgraded answer; a stream is sealed (nobody joins) once a chunk says `finish_reason: content_filter`. The bytes before that are already live, so followers attached by then get the filtered answer: they sent the same canonical request within the same scope, so the filter would have applied to their own call too. A leader that fails before its first event sends its followers to their own calls. **The cap.** Any request may lead, and its deadline is the flight's hard cap: at the cap the leader's stream ends with its timeout error event, which every follower gets as its last event (logged `timeout`, as a stream at its own deadline is), and no stream of the flight outlives its leader's request. A request follows only when being bound to the leader's deadline costs it at most a tenth of its own timeout: when the leader's deadline is no earlier than its own minus a tenth of its timeout (always when its own deadline is the earlier). Otherwise it makes its own call (counted `deadline`). Identical requests from one client have equal timeouts, so one arriving within a tenth of that timeout after the leader joins; a 2 s leader and a 120 s request don't share. No client waits past its own deadline for others: a follower ends at its own deadline or the leader's, whichever comes first, and nothing is bound to a leader past the leader's own. **Hand-over.** The leader's request executes under a context of its own, whose values, deadline and errors are the leader's, but which the leader's client going away does not end while the stream is handed over. When the leader's client goes away (its context is canceled, or a write fails) while its stream has started and followers are attached, the leader hands the stream over, once: the flight is sealed (nobody new joins; a new identical request makes its own call), nothing more is written to the gone client, and the leader's request goes on reading the upstream into the buffer until the stream ends, the last follower leaves (which ends the upstream call) or the cap passes. The leader's own handler, the one goroutine the stream needs, does the reading, so no goroutine is added, and the request settles and records its usage once, when the stream ends, with the whole usage: its request pays for the whole stream. It also holds its connection's goroutine, its concurrency slot and its key's stream slot until then. For shutdown it is an in-flight request: drained within `shutdown_grace`; when the server then closes the remaining connections, its followers leave and the upstream stops. The leader's context costs nothing until something watches it (an upstream call does): it then builds a standard-library context, detached from the parent's cancelation and ending at the parent's deadline, and watches its parent with `context.AfterFunc`. Contexts derived from it find that standard context's cancel registration, so they register with it as with any context, without a goroutine (a custom context type alone would make each derived cancel context below a value context start one). Followers are accounted like hits (`cache_status` `coalesced`, cost 0, no budget, no attempt), after the same policy check; a follower's own deadline ends its stream with the error event any stream gets at its deadline. A stream never shares with a non-streaming request: they are keyed apart, which keeps a stream's bytes identical and spares the non-streaming path any change.
- **Streaming.** Hits are replayed as described in §7. Streamed misses are aggregated and stored once the stream completes.

### 11.3 Semantic cache

- **Eligibility:** semantic caching is enabled in the policy; the last message is a user message no longer than `max_chars` (default 2,000); there are no images or audio; `n` is 1; and the request hasn't opted out.
- **Partition, which must match exactly:** a SHA-256 hash of the scope, resolved target, system prompts, every message before the last user message, tools, `response_format` and generation parameters. Only the last user message is compared semantically, so earlier context can never match "approximately".
- **Vector:** the embedding of the last user message. The index name includes the embedding deployment and its dimension, so changing the model starts a new index rather than mixing vector spaces. An unpinned embedding model resolves to its cheapest deployment that the policies permit; a price change can move that choice, which a running gateway keeps until it restarts, so a restart after the change starts a new, empty index. Pinning `model@provider` keeps it fixed.
- **Lookup:** a k = 1 nearest-neighbor search within the partition, using Redis's query engine (HNSW index, cosine distance, a TAG filter on the partition). It's a hit only if similarity ≥ `min_similarity`, which defaults to 0.95.
- **Time budget:** the embedding and search must finish within `lookup_timeout` (default 150 ms). A timeout counts as a miss, and so does any error.
- **Write:** done asynchronously after a successful response, reusing the embedding from the lookup. The TTL defaults to 72 hours.
- **Tuning from data:** Switchyard exports similarity histograms for hits and near misses, so operators can set thresholds from evidence.
- **Overhead:** the embedding's cost is recorded as overhead and subtracted from savings, and it is charged to the request's budgets. The semantic layer is skipped when a blocking budget is already exhausted, and when the request's effective policy excludes the embedding deployment; configuration validation also checks the embedding deployment against every policy that enables the semantic cache, since the last user message is sent to it.
- **Known failure mode:** near-duplicate questions with different answers, such as "What's the capital of France?" and "What's the capital of Germany?". The high threshold, narrow partitions, the short-message limit and the opt-in all guard against it, and a committed near-miss test set must not produce hits at default settings (Phase 6 acceptance).

### 11.4 Provider-side prompt caching

This is complementary to the response caches: it discounts input tokens rather than reusing responses. Cached input costs 5–10% of the input price (2.5% on Claude Fable 5.2). Settlement prices every class exactly (§12.1); since P12 the gateway also routes for it and helps Claude cache.

- **Passthrough.** A client's `cache_control` markers (with or without `ttl`) on content parts, system parts, tools and tool results reach Anthropic on the blocks they translate to (§6.2), and are removed for OpenAI-wire upstreams unless the provider sets `forward_cache_control: true` (for an OpenAI-compatible host that proxies Claude and takes them); the gemini adapter never decodes them. Anthropic validates them: more than four, or a 1-hour marker after a 5-minute one, is its 400, which the gateway answers as a client error rather than guessing what the client meant. What counts as a marker is defined once (`promptcache.ClientMarkers`), as encoding/json reads it (member names case-insensitive, escapes decoded), and the gateway and the adapter both use it.
- **Automatic breakpoints.** With a policy's `prompt_cache.breakpoints: auto` (off in code; on in the shipped configs), a request to an Anthropic deployment with the `prompt_caching` capability that carries no markers of its own gets two block-level markers: one on the last client system block (else the last tool), which caches tools and system, since Anthropic's prefix order is tools, system, messages; and one on the last cacheable block of the last message, so the next turn reads everything before it. Block-level, not Anthropic's top-level automatic caching, which Bedrock's `bedrock-runtime` refuses. Both share the policy's `ttl` (5m, or 1h at `cache_write_1h`), so the longer-first rule always holds, and there are never more than two. The prefix marker never sits on the JSON-mode instruction the adapter appends. A prompt below the model's minimum is simply not cached.
- **Prefix chain.** It follows the prefix providers cache, as Anthropic renders it: `h_0 = H("sy-pa-v1", canonical(tools), canonical(tool_choice), canonical(response_format), canonical(every system and developer message, wherever it appears, in order))`, then `h_i = H(h_{i-1}, canonical(i-th other message))`. Canonical means sorted keys, no whitespace, decoded string escapes and no `cache_control` members, so re-serialization and moved markers don't change it; model, stream, user and sampling parameters are not part of it. A system message added mid-conversation, a `json_object` switch (the adapter's JSON instruction joins the system prompt) or a `tool_choice` change changes every position: a miss everywhere, exact for Anthropic and only pessimistic for providers that cache implicitly. Thinking and effort parameters, which also invalidate Anthropic's message cache, are not hashed (a known overestimate).
- **Record.** After a served upstream response with T = cached + written input tokens reported for it (T > 0), the gateway records, asynchronously, the positions the provider can serve from cache on the next request. On a deployment that caches at breakpoints, those are the positions where a breakpoint sent ends what the position covers: position 0 for a marker on the block that ends the tools-and-system prefix (the last system block when there is system content, else the last tool), position i for a marker on the last block of the i-th non-system message. A marker elsewhere (a tool while there is system content, an earlier system block, an earlier part of a message) caches a shorter prefix that no chain position covers, so it is recorded nowhere. Positions whose estimate is below 1,024 tokens are skipped (below a model's minimum nothing is cached; the floor errs toward recording nothing). On providers that cache implicitly, the whole prompt `h_n` and the prefix `h_0` (when there are tools or system messages). Each position gets `(deployment, min(T, the estimate of the input it covers))` under `sy:pa:v1:<tenant>:<hex h_i>`, for `prompt_cache.affinity_ttl` (5m), or an hour after 1-hour markers or reported 1-hour writes. A response that reports nothing cached records nothing and deletes the entry its lookup matched on the same deployment: the discount is observed, not assumed, so a provider that doesn't cache, or a prompt under its minimum, gets none, with no per-model minimum table. Records are counted in `switchyard_prompt_cache_records_total{result}` (`written`, `deleted`, `dropped`, `error`).
- **Lookup.** Before routing, the gateway looks up `h_n … h_{n−lookback}` (8 by default; positions count non-system messages, so the previous turn is usually 2 back, and a tool step is one plus its number of tool calls) and `h_0` in one batch, within `prompt_cache.lookup_timeout` (20 ms), and the longest match feeds the router's estimate (§9.2) with whether a deployment that caches at breakpoints can read it: Anthropic checks at most 20 block positions back from each breakpoint (`promptcache.LookbackBlocks`), so it can when a breakpoint the request carries sits at the matched position, or after it with fewer than 20 blocks between. Blocks are estimated from the messages after the match: a string content counts 1, an array its parts, a tool call 1, a tool message 1 (Anthropic counts a run of tool results as one position, so this errs toward no discount). `prompt_cache.lookback` is only how deep the chain lookup goes. The explain endpoint reads the store too but records nothing. In observe mode affinity steers the decision observe mode measures, not the pinned one it serves. Response-cache hits, dry runs and shadow or judge calls record nothing; the legacy completions shim does no lookup.
- **Store.** In memory per replica (LRU of `prompt_cache.max_entries`), or the state Redis with `storage.mode: redis`, shared by every replica: one MGET per lookup and one pipelined `SET … PX` per record, from a bounded write pool that never delays the client. A failure or timeout is a miss counted as `error`, never an error for the client. After 10 consecutive failures, timeouts included, a circuit (`promptcache.Circuit`) skips Redis for 2 s, then probes it (failures count across requests, so at hundreds a second a Redis whose p99 is near the timeout times out a few lookups in a row now and then; ten in a row means down or hung, and affinity should not switch off for a slow tail): lookups meanwhile count as `skipped` and records as `dropped`, so requests stop waiting `lookup_timeout` for a Redis that is down. Redis entries are bounded by their lifetime, not by `max_entries`: up to two keys of about 150 bytes per response that reported cache tokens, so 1,000 such responses a second with the 5-minute lifetime hold about 600,000 keys (on the order of 100 MB), and 1-hour markers twelve times that. Size the state instance, which never evicts, for it.
- **Admission.** Budget admission prices all input at the input price, or, on a deployment the request carries breakpoints to, at the larger of the input and cache-write prices, so it never undershoots: a cache read could only lower the bill, and settlement charges what the provider reports. The router's remaining-budget filter uses the same estimate (§9.2).
- **Privacy.** Affinity keys are tenant-scoped, so one tenant's routing never reveals that another sent the same prompt, and only hashes, deployment ids, token counts and times are stored, never content. Within a tenant they are shared by every key and user, whatever the response cache's scope, so a key can see (`prefix_affinity`, the explanation) that another key of its tenant sent the same prefix. The providers' own caches are scoped by organization (or workspace), not by tenant: every tenant sharing a provider credential shares its cache, and the usage the client gets back (`cached_tokens`) shows a hit on a prefix another tenant sent. That was already true of OpenAI's and Gemini's implicit caching; Claude's, which needs breakpoints, now joins them. Tenants that must not learn of each other's prompts need separate provider credentials (workspaces), or `breakpoints: off` and no client markers.
- **Limits.** A provider that reports no cache writes (OpenAI before GPT-5.6) records nothing on the first turn, and later turns record only what was read, an underestimate of what it now holds. Anthropic's lookback checks at most 20 block positions per breakpoint, so a step that adds 20 or more blocks between writes misses until a mid-conversation marker is added (deferred). OpenAI's explicit `prompt_cache_breakpoint` (GPT-5.6+) and Gemini's `cachedContents` are deferred. Asynchronous records may land out of order (a delete and a newer write on one key), which costs at most a miss.
- **Observability.** `switchyard_prompt_cache_affinity_total{result}` (`hit`, `miss`, `error`, `skipped`), `switchyard_prompt_cache_lookup_seconds`, `switchyard_prompt_cache_records_total{result}`, `switchyard_prompt_cache_breakpoints_total{provider,source}`, the request line's `cached_tokens`, `cache_write_tokens`, `prompt_cache` and `prompt_cache_tokens`, the route reason `prefix_affinity` (the primary is the deployment that served this prefix, and its estimate includes the cached discount; it does not say the discount decided), and the explanation's `prompt_cache` and per-candidate `est_cached_tokens`.

### 11.5 Operations and privacy

- The Redis query engine indexes only logical database 0, so with the semantic cache enabled `cache_url` must name database 0 (validated).
- Run the **cache** Redis with `maxmemory` and `allkeys-lru`, and the **state** Redis with `noeviction`, because budgets and rate limits must never be evicted. A small install can point both roles at one Redis with separate logical databases, but that's documented as unsuitable for production because the eviction policy applies to the whole instance.
- An admin endpoint purges a tenant's cache.
- **The cache is the only place Switchyard stores prompt and response content.** It is opt-in, bounded by TTLs, scoped to the tenant and purgeable, and the Redis instance must be private, with AUTH and TLS. Per-tenant encryption at rest is post-MVP.

## 12. Cost tracking, budgets & savings

### 12.1 Cost calculation

A request's cost is the sum, over each token class, of tokens × the deployment's price for that class. The classes are uncached input, cached input (read), cache write, 1-hour cache write (Anthropic's `ttl: "1h"`, priced at `cache_write_1h`, else `cache_write`, else input), and output (which includes reasoning tokens). Prices in config are USD per million tokens.

| Source | Reported | Normalized |
|---|---|---|
| OpenAI-wire | `prompt_tokens` (includes cached tokens), `prompt_tokens_details.cached_tokens`, `completion_tokens` | uncached = prompt − cached; cached; output = completion |
| Anthropic | `input_tokens` (excludes cached tokens), `cache_read_input_tokens`, `cache_creation_input_tokens` with its `cache_creation` split by lifetime, `output_tokens` | Mapped one to one; the 1-hour part of the creation is its own class |
| Usage missing (stream aborted, or omitted by the provider) | Nothing | Estimated from Switchyard's token estimate and the aggregated output, with `usage_estimated = true` |

- The prices used are copied into each usage event, so later catalog edits never rewrite history.
- **Dated prices.** A deployment's `pricing.changes` give announced prices with the time they take effect. The catalog resolves the prices in force when the gateway's snapshot is built, and the gateway rebuilds the snapshot at each change (§14.8), so a request is costed at the prices in force when it started. A date means 00:00 UTC; for a provider that names no time zone, switching early overstates cost for a few hours, the safer error for budgets. Every consumer (ranking, cost caps, accounting, budgets, the judge and the semantic cache's embedder) reads that one resolved price set.
- **Money representation:** the ledger uses Postgres `NUMERIC`, which is exact decimal. Budget counters on the hot path use integer micro-USD, rounded up, which is conservative and avoids floating-point drift.

### 12.2 Usage ledger

Every request appends one event, including cache hits and failures:

`id (UUIDv7) · ts · tenant · key · endpoint · requested_model · profile · served_deployment · provider · cache_status · status · attempts · fallback_reason · input / cached / cache_write / cache_write_1h / output tokens · usage_estimated · cost_usd · baseline_model · baseline_cost_usd · overhead_cost_usd · latency_ms · ttft_ms · tags (jsonb) · route_reason · matched_rule · shadow_deployment (observe mode) · hedge · hedge_delay_ms · hedge_overhead_cost_usd (§14.9) · config_version`

- **Failed attempts that were billed.** `cost_usd` is the served deployment's tokens at its prices. An attempt the upstream answered and billed but the adapter failed (Gemini's `MALFORMED_FUNCTION_CALL`, `MALFORMED_RESPONSE`, or `MISSING_THOUGHT_SIGNATURE` on a 200; `providers.Error.Billed` with its usage) is charged its exact usage at its own deployment's prices into `overhead_cost_usd`, whether or not a fallback then served the request, and into the budgets' settlement and `cost_usd_total` for that deployment. Its tokens are not added to the event's token counts, which stay the served deployment's. **Attribution differs by view:** the ledger records the cost on the request's one event, so reports grouped by model or provider count it under the deployment that served the request (for example Anthropic after a Gemini attempt), while `switchyard_cost_usd_total` counts it under the deployment that billed it. Totals agree. A request no upstream served is otherwise charged its estimate when an attempt may have been billed (a timeout, a 5xx, a cancellation), as before. A hedge race's loser canceled after its request reached the upstream is charged its estimated input into `overhead_cost_usd` too, marked by `hedge_overhead_cost_usd` (§14.9).
- The Postgres table is partitioned by month, so retention is cheap (drop old partitions), and indexed on `(tenant, ts)`.
- **Writer:** a bounded in-memory queue feeds batches of 500 events, or whatever has arrived after 1 s, written with `COPY`. If the database is down, the writer buffers and retries with backoff. If the buffer overflows, the oldest events are dropped, `usage_events_dropped_total` increments, and an alert fires; a disk spool is a post-MVP option. Graceful shutdown flushes the queue.
- In the MVP, reports read the event table directly. A daily rollup table can be added when volume calls for it, and the sink interface allows ClickHouse in a SaaS deployment.

### 12.3 Budgets

- **Settings:** scopes are `tenant` and `key`. Windows are `day` and `month`, in UTC. Each budget has a `limit_usd`, an optional `soft_at` threshold with a `soft_profile`, and `on_exhausted` set to `block` or `notify`.
- **Admission** (step 10). A Lua script atomically rejects the request if `spent + estimate > limit`, and otherwise adds the estimate to `spent`. **Settlement** (step 13) adds `actual − estimate`. If a fallback goes to a pricier deployment, the difference is admitted first. If the process crashes between admission and settlement, the estimate stays counted, so the error is always an over-count, never an under-count.
- Overshoot can come only from under-estimates on requests that were already admitted, never from a race between concurrent admissions. To keep under-estimates rare, admission prices the output at `max_tokens` when the request sets it. (The routing estimate uses the smaller expected output, §9.1.)
- **If Redis state is unavailable**, `budgets.fail_mode` decides. The default, `open`, keeps serving with per-request caps still enforced and raises an alert. `closed` rejects requests instead.

### 12.4 Savings, defined honestly

- **Baseline model:** the requested model when the request names a concrete one; otherwise `policy.baseline_model`, which is required whenever `auto` is allowed.
- **`baseline_cost`:** the same token counts priced at the baseline model's cheapest deployment. This is an approximation, since another model would tokenize and answer differently, and every report says so.
- **Routing savings** = `baseline_cost − actual_cost`. This can be negative, for example when a fallback costs more, and it's reported as is.
- **Cache savings** = the `baseline_cost` of the call the cache avoided.
- **Net savings** = gross savings − overhead. Overhead covers the gateway's own spend (embedding calls, shadow and judge calls) and provider spend on attempts an upstream billed without serving the request (§12.2), so a failed Gemini answer lowers the net savings of the request that then succeeded elsewhere. Grouped by `credential` (P16), each payer's overhead is what its key was billed; shadow and judge calls always run on the operator's keys, so their cost is the operator's: on the request's own event when the operator paid for it, else on the request's operator overhead-only event, which the gateway records for every sampled request a tenant's key paid for.
- **In observe mode**, projected savings = `baseline_cost` − the estimated cost of the deployment Switchyard would have chosen. Projected savings are reported separately and marked unverified until Phase 8's shadow evaluation checks quality.

### 12.5 Reporting API

`GET /switchyard/v1/usage?from=2026-11-01&to=2026-11-09&group_by=model` returns:

```json
{
  "period": { "from": "2026-11-01", "to": "2026-11-09" },
  "totals": {
    "requests": 120345,
    "cost_usd": "412.18",
    "overhead_usd": "3.85",
    "baseline_cost_usd": "1290.55",
    "savings_usd": { "routing": "731.02", "cache": "151.20", "net": "878.37" },
    "cache_hit_rate": 0.21,
    "fallback_rate": 0.004
  },
  "groups": [
    { "model": "llama-3.3-70b", "requests": 70211, "cost_usd": "61.40" }
  ]
}
```

`cost_usd` includes overhead, so `net = baseline − cost`. Money is serialized as decimal strings. Supported groupings are day, model, provider, key, tag, profile and cache status. A billed failed attempt's cost (§12.2) is overhead on its request's event, so a model or provider group counts it under the deployment that served the request; `switchyard_cost_usd_total` counts it under the deployment that billed it.

## 13. Policies & rule engine

**Policy fields**

| Field | Meaning | Default |
|---|---|---|
| `extends` | The policy this one inherits from (§13.3) | None |
| `profile`, `allowed_profiles` | The default profile, and the profiles callers may select | `routing.default_profile`; all |
| `allow`, `deny` | Glob patterns over deployment IDs (`model@provider`) | Allow all |
| `prefer` | Ordered globs; earlier patterns form higher preference tiers | None |
| `require_tags` | A deployment must carry all of these tags, e.g. `zdr`, `region_eu`, `self_hosted` | None |
| `substitution` | `mode` (`pinned` or `equivalent`) and `max_quality_drop` | `pinned`, 0.05 |
| `routing_mode` | `enforce` or `observe` | `enforce` |
| `baseline_model` | The savings baseline for `auto` requests | Required if `auto` is allowed |
| `max_cost_per_request_usd` | Hard cap on a request's estimated cost | None |
| `on_unmet` | What happens when soft constraints can't be met: `best_effort` or `reject` | `best_effort` |
| `shadow` | `sample_rate`: the fraction of requests shadow-evaluated (§10.7) | 0 |
| `cache` | `exact{enabled, ttl, scope, deterministic_only}` and `semantic{enabled, min_similarity, ttl, max_chars}` (§11) | Both off |
| `prompt_cache` | `affinity`, `breakpoints`, `ttl` (§11.4) | Affinity on, breakpoints off |
| `hedging` | `enabled`, `delay`, `min_delay`, `max_extra_cost_ratio`, `budget_ratio` (§14.9) | Off |
| `tenant_endpoints` | `allow` or `deny` the tenant's own endpoints (§17.3) | `allow` |
| `rules` | An ordered list of `{name, when, match, set}` | None |

Budgets and rate limits belong to tenants and keys, not policies, and an unsupported parameter is always dropped or filtered by capability (§9.2), so policies have no fields for them.

Policies come from the configuration (`policies:`) or, with `control_plane.policies.enabled`, from the control plane's database (§13.5).

**Rules**

- Rules form two layers. A rule is a **quality rule** when its `match` uses `task`, `difficulty_gte`, `difficulty_lt` or `est_input_tokens_gte`, or its `when` expression reads `task`, `difficulty` or `est_input_tokens`: conditions the request's content or the client's hints decide. Every other rule is a **governance rule**. The first matching governance rule applies its `set`, then the first matching quality rule applies its `min_quality` and `prefer` on top, the only fields a quality rule may set, so a request can never steer past a governance rule through its content.
- **`match`** succeeds only if every condition holds. Conditions: `model` (glob), `profile`, `task`, `difficulty_gte` and `difficulty_lt`, `key`, `key_tags`, `header` (a header name mapped to a glob), `tags`, `stream`, `has_tools`, `has_images`, `est_input_tokens_gte`.
- **`when`** is a rule expression (§13.2), ANDed with `match`.
- **`set`** can override any policy field except `rules`, `shadow`, `baseline_model` and `tenant_endpoints`: for example `profile`, `min_quality`, `prefer`, `allow`, `deny`, `require_tags`, `substitution`, `routing_mode`, `max_cost_per_request_usd`, `on_unmet`, and whole `cache`, `prompt_cache` and `hedging` blocks.
- Rules are written by the operator and trusted, so they may loosen or tighten the policy. Request headers may only tighten it, and so may a tenant's own policy (§13.4).
- Validation rejects unknown fields, warns about governance rules placed after an unconditional one (they could never match), and rejects references to unknown profiles or models.

### 13.2 Rule expressions

A rule's `when:` is a small, safe expression language, built in (package `internal/policy/expr`, no dependencies):

- **Literals:** strings (`"batch"`, with `\"`, `\\`, `\n`, `\t`), numbers (`3`, `-2`, `0.75`; no exponents), `true`, `false`, and lists of strings or of numbers (`["a", "b"]`, at most 64).
- **Attributes:** `model`, `profile` (the profile the request selected), `task`, `difficulty`, `key.id`, `key.tags` (a set, only on the right of `in`), `tags.<key>` (an `X-Switchyard-Tags` value, `""` when absent), `header("Name")` (the header's first value, `""` when absent; the name is canonicalized when the expression compiles), `stream`, `has_tools`, `has_images`, `est_input_tokens`, `time.hour` (0-23) and `time.weekday` (0-6, Sunday 0), both in UTC.
- **Operators**, lowest precedence first: `||`, `&&`, `!`, then `== != < <= > >=` and `in` (comparisons do not chain). `glob(s, "pattern")` matches with `path.Match` semantics (the pattern is a literal, checked when compiling); `has(tags.<key>)` and `has(header("Name"))` test presence.
- **Types:** string, number (float64, so `difficulty >= 0.7` works), bool, and lists. Every expression is type-checked when the policy is loaded or stored, and must be bool; errors are positioned, as in `rules[0].when: 1:7: == needs operands of the same type, got string and number`.
- **Limits:** 1,024 bytes, 32 levels of nesting, 128 nodes. There are no loops, no user functions and no regular expressions, so evaluation is linear in the expression's size.
- **Headers.** `header("Name")` reads the header's *first* value, while a `match.header` condition holds when *any* value matches its glob; a client that sends a header twice can pick which value `header()` sees, so a rule that must hold for every value belongs in `match.header` with a pattern that every value has to meet, or should only restrict. `Host` is not a header here: Go's HTTP server moves it out of the header map, so `header("Host")` is always `""`.
- **Globs** (`glob()`, `match.model`, `match.header`, `match.tags`) use `internal/policy/glob`: `path.Match`'s exact results (its greedy placement of each star-separated chunk included, fuzzed against `path.Match`), found by a bit-parallel pass over bounded blocks of the subject, so a match costs O((len(subject) + len(pattern)) × ⌈chunk atoms/64⌉) word operations and allocates nothing; patterns are compiled when the policy is. A character class costs one table lookup per ASCII byte (the masks of a chunk's `?` and class atoms, shared by the bytes they agree on), and a non-ASCII rune a binary search over the chunk's merged class ranges, each interval between them holding its mask. `path.Match` itself is O(len(subject) × len(pattern)): about a million byte comparisons for a 256-byte pattern over a 4 KiB value, where the matcher takes about 5 µs. A `match.header` condition looks its header up by canonical name, one map lookup however many headers a request sends (an operator's rule also finds a differently cased key of a hand-built map), and the policy headers are read in one pass over the request's headers.
- **What a tenant writes is bounded** (§13.4): in a tenant policy, a glob pattern the tenant writes is at most 256 bytes with at most 16 runs of `*` and 16 character classes of at most 32 ranges in all; a list the tenant writes (`allow`, `deny`, `prefer`, `require_tags`, and in a rule's `set`) has at most 64 entries; a tenant's glob never matches a value longer than 4 KiB, nor a header whose values add up to more (a tenant rule that does not match only makes the tenant's own policy apply less, and tightening keeps that safe, but an end user can pad a header to make such a rule not apply, so tenants tighten unless a header matches, never only when it does); and the rules and lists the tenant wrote along a policy's chain have at most 32 glob conditions and 2,048 evaluation units (1 per rule, per match condition, per expression node and per list entry, plus 1 per class range), checked when a policy is stored. Only what the tenant wrote counts: lists and rules it inherits from its base are the operator's, never counted or capped (flattening records which policy of the chain each field comes from). The most expensive chains that pass, with literal-, star-, class-heavy (ASCII and non-ASCII) and mixed patterns, a maximal deny list, 8,000 request headers, and ASCII, non-ASCII, mixed-script and invalid UTF-8 values, resolve in 0.04-0.93 ms on the build machine (`TestWorstTenantChainResolvesFast`); before these bounds, a chain of three tenant policies could burn 12.5 s of CPU per request, and a class-heavy chain 16 ms. Lists are merged by tightening in time linear in their lengths. The router reads a policy's `allow`, `deny` and `prefer` globs from an index of the deployments each glob matches (a bit per deployment), built with the policies, never by requests: the gateway indexes every glob of its policies (the configuration's when a snapshot is built, the database's when their overlay is, or when a reload primes it), reusing the previous index's matches for unchanged globs and deployments; equal sets are stored once, and a glob that needs more bytes, or a literal byte, than an id has is not matched against it. A decision then reads one bit per glob and candidate, takes no lock and allocates nothing: 64 star-heavy deny globs cost a decision over 200 deployments 0.18 ms rather than 4.8 ms, and 20 tenants' maximal lists in turn 0.07 ms each. Tenant-endpoint deployments, a tenant's own, are matched directly. 500 operator and 2,000 tenant policies with maximal distinct lists (480,000 globs) index in about 15 MB beyond the glob strings, in 0.15-0.25 s on 10 CPUs. (Round 2's cache filled by requests thrashed past 1,024 globs and was replaced.) Operator and configuration policies keep unbounded patterns (they are trusted) on the same matcher.
- **Cost.** An expression is compiled once, to typed closures; evaluating one allocates nothing (its environment comes from a pool, and only for a policy that has `when` rules). `BenchmarkResolve`: a policy with `when` rules resolves in the same 3 allocations as one without.
- Fuzz tests cover the parser and the evaluator (`FuzzCompile`, `FuzzEval`).

### 13.3 Inheritance

`extends: <policy id>` names a parent. A policy that extends another is **flattened** when it is loaded or stored: every field it sets replaces its parent's; the `cache`, `prompt_cache` and `hedging` blocks merge field by field (setting `cache.exact.enabled: false` keeps the parent's TTL and scope); and its rules come first, followed by its parent's. Only fields the policy actually sets count, explicit zeros included (`max_quality_drop: 0`, `allow: []`). Chains are acyclic and at most 4 `extends` deep; an unknown parent, a cycle or a deeper chain is refused with the chain in the message (`the extends chain p5 -> p4 -> p3 -> p2 -> p1 -> p0 is more than 4 deep`). A child's rule may reuse a parent rule's name; route explain tells them apart by the policy each comes `from`.

Configuration policies may extend configuration policies. A database operator policy may extend a configuration policy or another operator policy; a tenant policy may extend the policy the operator assigned to its tenant or its tenant's own policies, nothing else (another tenant's policies answer as not found).

A configuration policy that extends another is flattened when the configuration loads and is final from then on: a database policy extending it inherits its fields as loaded, never a re-merge of it onto its parent (`TestDatabaseChildFlattensLikeConfigChain` compares every example policy and generated configuration chains with the same chain written in the configuration).

Each flattened policy has a **content hash**: the first 16 hex digits of the SHA-256 of its full body as canonical JSON (ids and `extends` left out) and of the definitions (`min_quality`, `objective`, `max_ttft_ms`) of the profiles it can select, so that a profile edit on a reload changes it too. Cached auto-routed entries are keyed by policy id *and* hash, so editing a policy or any of its ancestors never serves an entry routed under the old rules (a tenant policy's key also carries its base's hash).

### 13.4 Tenant policies

A tenant may author policies of its own, `~<tenant>.<name>`, through the admin API with its own admin tokens, and assign them to its own keys. They can only **tighten** what the operator gave the tenant: its *base*, the tenant's policy, else the configuration's `default`, else the built-in defaults. A tenant policy's chain must root in that base, and the fields that stay the operator's, `routing_mode` (in the policy and in its rules), `baseline_model`, `shadow` and `tenant_endpoints`, are refused (400 `operator_only_field`) rather than ignored.

For every request under a tenant policy, the gateway resolves the base and the tenant policy separately (each with its own rules and the header tightening) and returns the base's result tightened by the tenant's, so no combination of rules on either side can loosen the base:

| Field | Result |
|---|---|
| `allow` | Both lists must hold: the base's `allow` and the tenant's (kept as two glob sets, `TenantAllow`, never intersected as globs) |
| `deny`, `require_tags` | The union |
| `max_cost_per_request_usd`, latency target, `max_quality_drop` | The lower |
| quality bar (`min_quality`, the quality floor) | The higher, but the tenant's own contribution (its rules', its headers') never above the highest bar among the profiles the base allows, or under a budget's soft threshold the soft profile's: the base's ceiling exists so callers cannot ask for more quality, and cost, than it lets them select |
| `substitution.mode`, `on_unmet` | `pinned`, `reject` win |
| `profile` | The tenant's, when the base allows callers to select it and did not force its own (a governance rule's profile or a budget's soft profile); `allowed_profiles` are those both allow |
| `cache` | On only when both turn it on; TTLs and `max_chars` the lower, `min_similarity` the higher, `deterministic_only` if either; scope the narrower (`tenant` is the widest; `key` against `user`, which share along different lines, turns both caches off) |
| `prompt_cache` | Affinity on only if both, `breakpoints: auto` only if both, `ttl: 1h` only if both |
| `hedging` | On only if both; `min_delay` the higher, the ratios the lower, the delay the base's (the longer when both are fixed) |
| `prefer` | The tenant's first, then the base's it does not repeat |
| `routing_mode`, `baseline_model`, `shadow`, `tenant_endpoints` | The base's |

A request header the tightened result did not apply gets one `X-Switchyard-Policy-Warning`, whichever resolution ignored it. The access log and explain report the base's matched rules as `matched_rule` and `matched_quality_rule`, and the tenant's as `tenant_rule` and `tenant_quality_rule`.

`TestTenantPolicyNeverLooser` checks this over thousands of random base and tenant policies (whose rules try to loosen everything; the base a random database policy or a configuration chain), random requests (profile, cost, quality and latency headers, key tags) and budget downgrades, with a lower and an upper bound on every two-sided field (quality bar, profile, allowed profiles, objective, prefer). A tenant policy costs a second resolution: `BenchmarkResolve` 8 allocations against 3, and 2 more allocations through the whole gateway (`BenchmarkExecutePolicy`).

### 13.5 Policies at runtime

With `control_plane.policies.enabled`, the control plane stores operator and tenant policies in `cp_policies` (migration 0009; §17.2) and syncs them like keys. Each directory build flattens and validates every database policy against the configuration in force with `config.CheckPolicy`, the validator configuration loading and the admin API use too; a policy that fails (after a reload that removed a profile, a model or the embedding model, say) is **skipped** with a reason, logged once, and counted in `switchyard_policy_skipped{policy, reason}` (a tenant policy's id never appears in a label: tenant policies count under `tenant_policy`). Tenants and keys that name a missing or skipped policy are skipped too, failing closed (P14's dangling-reference rule). A directory whose policy rows and configuration did not change keeps its predecessor's policy set, and the build reuses each policy whose chain did not change.

The gateway joins the set to its snapshot's engine as an immutable **overlay** (`policy.Engine.WithPolicies`), built lazily, once per change of the snapshot or of the policy set, under a lock, and reused from then on; an overlay built on a replaced snapshot serves its request but is never kept, and a commit drops it. Every consumer of the policy (routing, embeddings, `/v1/models`, the known-caller check, the cache, prompt cache, hedging and shadow decisions, explain) goes through it, with one engine per request. The overlay lives on the snapshot (built once per snapshot and policy set, freed with the snapshot) and is kept only while its set is still the directory's: a request still on a replaced snapshot reuses that snapshot's overlay, and one built for a set no longer in force serves its request without replacing the current one. A request loads the directory once, when it authenticates, and takes its caller, its policy engine and its endpoints and credentials from that one load. Reading the overlay is one atomic load and a pointer comparison; with no database policies, the snapshot's own engine serves. Every request reads the clock once (`policy.Request.Now`), so both resolutions of a tenant policy and the explain trace see the same `time.hour`. A database operator policy resolves exactly as a configuration one does (`BenchmarkResolve`: 3 allocations each; `BenchmarkExecutePolicy`: 204 each).

Features wired at startup (the exact cache's shared Redis store, the semantic cache, shadow sampling, prompt-cache affinity) cannot be turned on by a database policy that the gateway did not start with: the write answers 400 `feature_not_enabled` naming the feature. Replicas can differ (a restart with another configuration, a write on another replica): a replica compiles a database policy that needs a feature it does not run with that feature off, logs it once and counts it in `switchyard_policy_degraded{policy, reason="feature_not_enabled"}`; the policy never silently does nothing, and never fails closed on one replica only.

With `control_plane.policies.enabled: false`, the database's policies are not in force at all: the directory ignores them, tenants and keys that name one fail closed as dangling (logged once), the admin API refuses references to them, and the policy routes still list, read and delete them so that the operator can clean up.

Stored bodies are decoded strictly: a replica older than the one that wrote a policy using a newer field skips it (`unreadable`) and its tenants fail closed there, so roll every replica out before using new policy fields. A replace of a policy that would invalidate a policy extending it answers 409 `policy_breaks_children` listing them, unless `?force=true` (a dry run lists them as `breaks_children`); the check reads the replica's directory and is best effort, and the directory build is the authority (a child the change invalidates is skipped with a reason and a log line); a configuration reload that invalidates database policies logs each skipped one by id.

**Explain.** Route explain adds the policy's chain (`policy_chain`), content hash (`policy_hash`), a tenant policy's base (`base_policy`) and a **rule trace** (`rule_trace`): every rule in order, of the tenant policy and then of its base, with whether it matched, whether it applied, and otherwise the first condition or `when` sub-expression that failed (`"when: time.hour >= 22"`). The explain endpoint is open to every API key, so it shows the failing condition only for rules the caller's own tenant wrote; every other rule (the operator's, which may name other tenants' keys or internal header values) shows its name, its source and `"condition not met"`. The operator's explanation (`switchyard route explain`) shows every condition. The trace is computed only for explain; a routed request does none of this work.

## 14. Reliability: retries, fallback, circuit breaking

### 14.1 Error taxonomy

| Kind | Examples | Retry same deployment | Fall back | Counts toward breaker |
|---|---|---|---|---|
| `transport` | DNS failure, connection refused or reset, TLS error | ✓ | ✓ | ✓ |
| `timeout` | Connect, first token, idle between chunks | ✓ | ✓ | ✓ |
| `server` / `overloaded` | 500, 502, 503, 504, Anthropic's 529 | ✓ | ✓ | ✓ |
| `rate_limited` | 429 | Only if `Retry-After` fits the deadline | ✓ | ✗ (a short cooldown instead) |
| `auth` | 401 or 403 on our provider credential | ✗ | ✓ | ✓, plus an alert |
| `not_found` / `context_length` | Unknown upstream model, context exceeded | ✗ | ✓ | ✗ |
| `invalid_request` | 400, 422 | ✗ | ✗ | ✗ |
| `content_filter` | Refusal, safety block | ✗ | ✗ | ✗ |

### 14.2 Retries

- By default each deployment gets at most one retry (configurable). The backoff is exponential with full jitter, starting at 250 ms and capped at 2 s.
- `Retry-After` is honored when it fits within the remaining deadline. Otherwise Switchyard moves straight to the next candidate.
- **Retry budget:** retries to a deployment may not exceed 20 % of its requests over a sliding 10-second window. This prevents retry storms during an outage.
- There's no retry after the commit point, and none past the deadline.

### 14.3 Fallback plans

A plan holds up to N candidates (default 3), all of which satisfy every hard constraint. Each fallback slot prefers a provider that isn't already in the plan. A failure on one deployment moves on to the next one in the plan.

### 14.4 Circuit breakers

There is one breaker per deployment on each replica. It opens after 5 consecutive failures, or after a failure ratio of at least 50 % across at least 20 requests within 30 s. It stays open for 30 s, then goes half-open and admits up to 3 probe requests; a success closes it again. Only the kinds marked in §14.1 count as failures. Breaker state is exported as a metric and shown on `/admin/v1/providers`.

### 14.5 Timeouts and deadlines

Timeouts are set per provider and can be overridden per model: 5 s to connect, 30 s to the first token (raise this for reasoning models), and 60 s idle between chunks. The total deadline is the smallest of the server maximum, the policy's value and the header's value. The deadline travels in the `context` to every call, Redis calls included.

### 14.6 Concurrency limits and spillover

Each deployment can set `max_concurrency`, enforced per replica. The router skips saturated deployments, so overflow goes to the next cheapest one (§9.4).

### 14.7 Degraded modes

| Dependency down | Behavior | Signal |
|---|---|---|
| Redis cache | Lookups and writes are skipped and treated as misses | `cache_lookups_total{result="error"}`, plus a rate-limited warning log |
| Redis state | Rate limits fail open (configurable); budgets follow `fail_mode`; namespace versions use the last known value | `state_errors_total`, plus an alert |
| Postgres | Events are buffered; on overflow the oldest are dropped. Requests are unaffected. | `usage_queue_depth`, `usage_events_dropped_total` |
| Embedding deployment | The semantic cache is skipped | `cache_lookups_total{layer="semantic",result="error"}` |
| One provider | Its breaker opens and the router routes around it | Breaker gauge, `fallbacks_total` |
| Every candidate | `503 no_healthy_upstream`, with the attempts listed | Errors by code |

### 14.8 Shutdown and hot reload

- **On SIGTERM**, readiness starts failing, the listener stops accepting new connections, and in-flight requests drain for up to `shutdown_grace` (default 60 s, since streams can be long). Anything still running after that is cancelled. Then, within one 15 s post-drain bound and in this order (money before optimisations): shadow work and cache writes, the usage-ledger flush, the span flush (≤ 2 s), and the log drain (≤ 2 s). The worst case is `shutdown_delay + shutdown_grace + 15s`; that is compose's `stop_grace_period`, and the value to use for Kubernetes' `terminationGracePeriodSeconds`. The Helm chart derives `terminationGracePeriodSeconds` from its rendered config with the gateway's own defaults (a zero or unset `shutdown_grace` counts as 60 s; durations need units), and defaults `shutdown_delay` to 5 s so endpoints are removed before the listener closes.
- **Hot reload** is triggered by SIGHUP or `POST /admin/v1/reload`. Switchyard loads and validates the new config, stages a new snapshot, and swaps it in atomically. An invalid config is rejected and the old one keeps serving; the error is logged, counted and returned to the admin caller, without secrets. In-flight requests finish on the snapshot they started with. Breaker and latency state is keyed by deployment ID, so it survives reloads.
  - **Staging has no side effects.** Health-tracker changes (new deployments, provider `max_concurrency`, latency hints) are collected while staging and applied only at commit, so a reload rejected after staging leaves nothing behind. Reloads are serialized.
  - **Keys.** The gateway snapshot is committed first, then the directory of tenants and keys (§17.2) is rebuilt from the new configuration and the control plane's database part the replica already holds; the snapshot holds no tenant state, so its adapters and their connection pools are untouched by control-plane changes. A request keeps the directory entry it authenticated with (its tenant's settings and budget scopes), so a key or tenant removed by a reload finishes the requests already admitted and refuses the next ones, as a control-plane revocation does. The gateway refuses with `401 invalid_api_key` a caller whose policy its snapshot doesn't define, so no key is served under a snapshot without its policy, not even by a request that authenticated just before the swap.
  - **Restart-only fields** (`config.RestartOnly()`, from which docs/configuration.md is generated) are reported as `restart_required` and not applied: listeners and the other `server.*` fields except `admin_token`, TLS, `storage.*`, `logging.*`, `telemetry.*`, `cache.*`, `semantic_cache.*`, `prompt_cache.*` (the affinity store; the per-policy `prompt_cache` blocks reload), the breaker, cooldown and retry-budget settings, and `evaluation.*`. Everything else applies, including tenants and keys, policies, catalog, routing, budgets and rate limits.
  - **Startup-only parts.** The semantic cache and the shadow runner keep their startup provider adapters and deployments, so a rotated provider key reaches them only after a restart; their charges use their deployment's prices in force (the last known ones if a reload removes it). An unpinned judge or embedding model whose cheapest permitted deployment changes with prices therefore moves at each replica's next restart, so replicas can differ until they all restart; `switchyard eval`'s default judge makes the live choice at the time it runs. Deployments removed by a reload stay listed in `/admin/v1/providers` until a restart.
  - **Price changes.** A timer set for the catalog's next dated price change (§12.1), and set again after every switch and reload, wakes the gateway at that time. It stages a new snapshot from the configuration in force, at the time it read, without reading the files, and commits it; health, rate limits and keys are untouched. It does not repeat the reload's judge and embedding-deployment checks: the configuration passed them, and those choices depend on prices only among the deployments the policies permit (the cheapest permitted one is picked), so a price change can never make them fail; the shadow runner and the semantic cache keep their startup deployment anyway. A check once a minute retries a failed switch and catches one the timer missed (a clock jump, a suspended machine); a failure is logged and counted. A reload reads the clock once: when a change is due it still rebuilds, even with the config unchanged, and logs and counts the switch, reporting only the dated change's prices.
  - Reloads are counted in `config_reloads_total{result}` and `config_last_reload_success_timestamp_seconds`, and audited (§15.1). Price switches are counted in `catalog_price_switches_total{result}`, and `catalog_next_price_change_timestamp_seconds` gives the next one (0 when none is pending).

### 14.9 Tail latency: hedged requests (P15)

A slow upstream holds a request until its `first_token` timeout. Hedging ("The Tail at Scale", Dean and Barroso) starts a second attempt when the first is slower than usual, keeps whichever answers first and cancels the other, so a request's latency becomes roughly the better of two draws at a cost of a few percent more calls.

- **Policy.** A `hedging` block per policy (`enabled`, `delay`, `min_delay`, `max_extra_cost_ratio`, `budget_ratio`), off by default, replaced whole by a governance rule's `set.hedging` (quality rules may not set it). It applies to chat, legacy completions and the Responses API (both paths), not to embeddings.
- **When.** Only a request's first attempt races, as the **primary**. The executor's sequential loop is unchanged otherwise, and a request whose policy does not hedge takes exactly the old path (the same allocations, no goroutine). If the primary fails before the delay, no hedge starts and it is an ordinary first attempt (retries included).
- **What is never hedged.** A request that asks the provider to act on its own: a tool that is not a `function` tool (hosted or server-side tools such as `mcp`, `code_interpreter`, `image_generation`, `web_search`, `file_search`, `computer_use`, or any unknown type), or chat's `web_search_options`, on every endpoint (`skipped_tools`). Function tools are only described to the model, which answers with calls the client makes, so a second attempt is harmless; a hosted tool could run twice (a ticket filed twice, two search fees), and canceling the loser does not undo it. Responses requests that need stored state (`previous_response_id`, `conversation`, `background`, item references) are refused before routing, and the native path sends `store: false`, so nothing provider-stateful reaches a race.
- **The delay.** A fixed duration, or `auto`: the primary deployment's p95 time to first token. The health tracker keeps two sketches per deployment, one for streams (time to the first event) and one for non-streaming answers (time to the response headers, which most providers send with the whole answer): a ring of the last 256 observations, whose p95 (nearest rank) is computed by sorting a copy on the stack at most once per 16 new observations, under the deployment's existing lock, without allocating. Until 20 are measured, the catalog's `latency_hint` stands in: `ttft_ms` for a stream; for a non-streaming request, whose commit point is the whole answer, `ttft_ms` plus the expected output (`max_tokens`, or `routing.expected_output_tokens`) at `tokens_per_sec`, when the hint has both. Without an estimate the request is not hedged. `auto` is at least `min_delay` (0 sets no floor). A primary canceled because the hedge won adds the time it had waited to its sketch and to the EWMA the router reads, a lower bound of its time to first token, so that hedging does not hide the slow tail it reacts to from the delay or from latency-aware routing; both still under-estimate a deployment hedged often, a little, since the lower bound is short of the true time. A fixed delay at or above `routing.request_timeout` or every provider's `first_token` timeout is warned about at load.
- **The hedge.** At the delay, if the primary has not reached its commit point: the hedge budget (`budget_ratio` of the primary deployment's requests over the retry budget's sliding 10 s window, at least one per window) must have room; the candidate is the next plan entry of another provider, else of the same one, whose breaker and cooldown admit it, whose provider is below `max_concurrency` and whose estimate is at most `max_extra_cost_ratio` times the primary's (it is simply an entry of the same plan, so it has every capability the request needs and respects `max_deployments`); its provider slot and breaker admission are taken; the hedge budget is taken; and last, its estimate is reserved against the request's budgets on top of the primary's (a sum, since both may bill). A refused reservation gives the hedge budget back, so nothing is ever reserved for a hedge that does not start. Any refusal skips the hedge, counted by reason. `budget_ratio` and `max_extra_cost_ratio` may not be 0: an explicit 0 is refused at load (`enabled: false` turns hedging off).
- **The race.** Each lane's upstream call runs on its own goroutine up to its commit point (a stream's first event, or the whole non-streaming answer); the lane that gets there first takes the race with one compare-and-swap. Only the handler's goroutine writes to the client, and only after receiving the winner, so no byte of the loser's can reach it; a stress test (both lanes released by one channel) checks it under the race detector. The loser releases itself on its own goroutine (closes its stream, cancels its call, gives back its slot, ends its admission as neutral), since the handler is busy serving the winner. A lane that fails while the other runs is recorded as any failed attempt and the request waits for the other; if both fail, the plan's fallback continues from its unused entries. A failure that does not fall back (400, content filter) is answered once no lane is left.
- **Keep-alives.** A keep-alive commits the response, so a race never sends one while two lanes run: when the first keep-alive is due before the delay ends, the request does not race (`skipped_keepalive`); when one falls due mid-race, the race is decided for the primary, the hedge is canceled (`cut_keepalive`) and keep-alives go on as usual. A lane that ended just as a keep-alive fell due is handled first, so a keep-alive never commits the response to a lane that has already failed.
- **Accounting.** The winner is charged as usual. A loser canceled after its request reached the upstream is charged as overhead at its own prices: its exact usage when its upstream reported it (a non-streaming answer that arrived in full just after the winner's, or what a stream reported), else its estimated input, marked estimated, because providers may bill input already processed; one canceled before is free. The ledger's `hedge_overhead_cost_usd` is that part of `overhead_cost_usd`. A request neither lane served is settled at the estimates of the attempts that reached their upstream and may have been billed: the admitted estimate when an attempt other than the hedge did, plus the hedge's reservation only when the hedge itself failed after reaching its upstream; a loser canceled by a keep-alive is charged as overhead, never also through the reservation. The usage event and the ledger (migration 0006) record `hedge` (`primary`, `hedge`, or `failed` when both failed) and `hedge_delay_ms`; the access log has the same two fields, and its `attempt_chain` marks the hedge's attempt `deployment:outcome:hedge`. A lane that failed with a real upstream error just before it would have been canceled is recorded as that failure in its deployment's health, and an answer it was billed for is charged exactly.
- **Observability.** `X-Switchyard-Hedge: primary|hedge` on a hedged response; one `upstream.attempt` span per lane, marked `switchyard.hedge`; `switchyard_hedges_total{deployment,outcome}` and `switchyard_hedge_delay_seconds{deployment}`; the explanation's `hedging` (primary, delay and its source, candidate, or why the request would not race: `tools`, `no estimate`, `keepalive`, `no candidate`); the admin providers report's p95s and hedges started.
- **Deferred.** Hedging the same deployment, more than one hedge, hedging JSON on a first-byte signal, and coalescing across replicas.

## 15. Observability

### 15.1 Logs

Logs are JSON from `slog`, with one access-log line per request carrying these fields:

`ts · level · msg · request_id · trace_id · tenant · key_id (never the key) · endpoint · stream · requested_model · profile · served_deployment · attempts · fallback_reason · cache · status · error_code · latency_ms · ttft_ms · overhead_ms · input_tokens · output_tokens · cached_tokens · cache_write_tokens · prompt_cache · prompt_cache_tokens · cost_usd · savings_usd · route_reason · matched_rule`

Lines carry `trace_id` and `span_id` whenever a valid trace context exists. The access log is written through a bounded asynchronous writer, so a slow log sink never blocks a request. When the queue is full, lines are dropped and counted (`log_lines_dropped_total`), except audit lines (`msg="audit"`, one per reload and cache purge, with action, result, remote address and, for reloads, the config fingerprint), which wait up to 1 s instead. The writer is drained on shutdown.

Full route explanations are logged at debug level, or sampled. **Prompt and response content is never logged.** A redacting handler masks anything that looks like a credential, and tests verify it. Payload logging is post-MVP: opt-in, sampled, and written to a separate sink.

### 15.2 Metrics

All metric names are prefixed `switchyard_`.

| Metric | Type | Labels |
|---|---|---|
| `requests_total` | counter | endpoint, status_class, cache |
| `request_duration_seconds` | histogram | endpoint, stream |
| `overhead_duration_seconds` | histogram | endpoint. This is the gateway's own SLI. |
| `upstream_requests_total` | counter | provider, model, outcome (`ok`, `rate_limited`, `timeout`, `server_error`, `client_error`, `auth`, `transport`, `not_found`, …), credential (`operator` or `tenant`, never an id) |
| `upstream_ttft_seconds`, `upstream_duration_seconds` | histogram | provider, model |
| `tokens_total` | counter | provider, model, class (`input`, `cached_input`, `cache_write`, `cache_write_1h`, `output`) |
| `cost_usd_total` | counter | provider, model |
| `savings_usd_total` | counter | source (`routing`, `cache`) |
| `cache_lookups_total` | counter | layer (`exact`, `semantic`), result (`hit`, `miss`, `error`, `skipped`, `policy`, `budget`) |
| `cache_writes_total` | counter | layer, result (`ok`, `error`, `dropped`, `too_large`, `not_cacheable`) |
| `cache_similarity` | histogram | outcome (`hit`, `miss`) |
| `cache_lookup_seconds` | histogram | layer |
| `cache_coalesced_total` | counter | |
| `cache_coalesced_streams_total` | counter | outcome (`served`, `overflow`, `deadline`, `lagged`, `leader_failed`, `policy`, `leader_gone`, `handed_off`) |
| `hedges_total` | counter | deployment (the primary's), outcome (`launched`, `won_primary`, `won_hedge`, `both_failed`, `canceled`, `cut_keepalive`, `skipped_budget`, `skipped_cost`, `skipped_saturated`, `skipped_breaker`, `skipped_spend`, `skipped_no_candidate`, `skipped_no_estimate`, `skipped_keepalive`, `skipped_tools`) |
| `hedge_delay_seconds` | histogram | deployment |
| `prompt_cache_affinity_total` | counter | result (`hit`, `miss`, `error`, `skipped`); only for requests whose policy has affinity on, never for dry runs |
| `prompt_cache_records_total` | counter | result (`written`, `deleted`, `dropped`, `error`) |
| `prompt_cache_lookup_seconds` | histogram | none |
| `prompt_cache_breakpoints_total` | counter | provider, source (`client`, `auto`): `cache_control` markers sent upstream |
| `route_decisions_total` | counter | profile, served_model, reason |
| `route_relaxations_total` | counter | constraint |
| `fallbacks_total` | counter | from, to, reason |
| `retries_total` | counter | provider, reason |
| `circuit_state` | gauge | deployment, scope (`deployment`, or `operator_key`: the operator key's circuit) |
| `budget_utilization_ratio` | gauge | scope (tenant label optional) |
| `state_errors_total` | counter | operation |
| `usage_queue_depth` | gauge | none |
| `usage_events_dropped_total` | counter | none |
| `ratelimit_decisions_total` | counter | kind (`request`, `stream`), result (`allowed`, `limited`, `error`) |
| `ratelimit_auth_limited_total` | counter | none |
| `config_reloads_total` | counter | result (`ok`, `error`) |
| `catalog_price_switches_total` | counter | result (`ok`, `error`) |
| `catalog_next_price_change_timestamp_seconds` | gauge | none (0 when no change is pending) |
| `config_last_reload_success_timestamp_seconds` | gauge | none |
| `control_plane_version` | gauge | none: the highest control-plane version the directory applied (§17.2) |
| `control_plane_syncs_total` | counter | trigger (`start`, `notify`, `poll`, `full`, `regression`), result (`ok`, `error`, `wrong_installation`) |
| `control_plane_last_sync_timestamp_seconds` | gauge | none; when the last successful sync started reading: its age is the directory's staleness |
| `control_plane_principals` | gauge | source (`config`, `database`), kind (`tenants`, `keys`) |
| `control_plane_skipped_total` | counter | reason (`id_collision`, `hash_collision`, `dangling_policy`, `dangling_profile`), counted when an entry starts being skipped |
| `control_plane_stale_rejections_total` | counter | none: database keys refused past `max_staleness` |
| `tracing_spans_exported_total`, `tracing_spans_dropped_total` | counter | none |
| `log_lines_dropped_total` | counter | none |

**Cardinality rules.** The tenant label is configurable: turn it on for self-hosted installs with few tenants and off for SaaS, where per-tenant reporting comes from the ledger. Tags never become labels. Model and provider labels are bounded by the catalog.

### 15.3 Traces

Traces use OpenTelemetry. Switchyard accepts W3C `traceparent` from clients and, if configured, propagates it upstream. Each request produces a span tree: the request span, with children for `auth`, `ratelimit`, `policy`, `cache.exact`, `cache.semantic` (with `embed` and `search`), `route`, `budget.admit`, `upstream.attempt[n]` (provider, model, status, retry reason) and `usage.record`. Attributes follow the OpenTelemetry GenAI semantic conventions where they exist, such as `gen_ai.request.model` and `gen_ai.usage.input_tokens`, so LLM observability tools understand the traces. Sampling is parent-based with a ratio, and the collector does tail-based sampling of errors.

As built in P7:
- **Export** is OTLP/HTTP protobuf only, through Switchyard's own small exporter and span processor (no gRPC). The processor's queue holds 2,048 spans, exports in batches of 512, never blocks a request, and counts queue-full drops and failed exports in `tracing_spans_dropped_total`. With tracing disabled, spans cost no allocations.
- **Propagation.** W3C trace context is always extracted, so a client's trace ID reaches the logs even with tracing off. Clients therefore control the trace ID and, through the parent's sampled flag, sampling. Upstream propagation (`propagate_upstream`) sends only `traceparent`, only from a span the gateway created, and only with tracing enabled: never `tracestate` or baggage.
- **Attributes.** Spans carry metadata only, never content. The root span carries `switchyard.*` (tenant, key_id, profile, cache status, route reason, cost_usd, attempts) and GenAI attributes. Each `upstream.attempt` carries `attempt.number`, provider, deployment, outcome and retry reason.

### 15.4 Dashboards and alerts

These ship in `deploy/`. The Grafana dashboard covers traffic, overhead, upstream errors by provider, breaker states, cost and savings, cache hit rate, routing mix by profile, and relaxations.

The Prometheus alert rules fire when:

- a provider's error rate stays above 5 % for 5 minutes,
- a breaker stays open for more than 5 minutes,
- a budget passes 90 %,
- overhead p99 stays above 25 ms for 10 minutes,
- usage events are dropped,
- the cache error rate is elevated,
- a config reload fails, or
- tracing spans are dropped.

The breaker alert is `max_over_time(switchyard_circuit_state{scope="deployment"}[3m]) == 2` for 5 minutes (a refused operator key is `SwitchyardUpstreamAuthFailures`, on `credential_attempts_total{credential="operator",outcome="auth"}`, so a tenant's own refused key never pages the operator), so it clears for a deployment that tripped and then gets no more traffic. promtool unit tests cover every rule (`make check-deploy`).

### 15.5 Introspection

- `/admin/v1/providers` shows live health, breaker state, latency stats and in-flight count for each deployment.
- `/readyz` reports the config version hash, which reveals config drift between replicas.
- The explain endpoint shows why any request would be routed where it is.

## 16. Configuration

### 16.1 Files and precedence

Settings resolve in this order, with later sources overriding earlier ones:

1. built-in defaults;
2. the YAML file or files;
3. a short list of operational env overrides: `SWITCHYARD_CONFIG`, `SWITCHYARD_LISTEN`, `SWITCHYARD_ADMIN_LISTEN`, `SWITCHYARD_LOG_LEVEL`;
4. CLI flags.

`include:` splits config across files using globs. List sections are concatenated, and a duplicate ID is a validation error. The model catalog normally lives in its own files, because prices change more often than policies do.

### 16.2 Secrets

Secrets are never written literally into config. They are referenced as `${VAR}` (a required env var), `${VAR:-default}`, or `${file:/run/secrets/name}` (for Docker and Kubernetes secrets). Validation warns when a literal value looks like a credential, for example one starting with `sk-`.

**Tenants' own provider keys (bring your own key, P16).** A tenant with `byok: preferred` or `required` has its attempts on a provider it holds a credential for carry its own API key (`providers.Request.APIKey`, which each adapter sends instead of the configured key and scrubs, with the configured one, from request ids and error bodies), and in `required` mode only those providers are eligible. A configuration tenant declares its credentials as secrets (`tenants[].credentials`). A database tenant's are stored through the admin API, **sealed** (`internal/secrets`): AES-256-GCM under a fresh 256-bit data key and a random 96-bit nonce, with additional authenticated data that binds the ciphertext to its tenant, credential id and provider (length-prefixed, after a format label), so a ciphertext copied to another row does not open; the data key is wrapped by the key-encryption key of a KMS — `local` (keys in the config, several ids for rotation), HashiCorp Vault Transit, AWS KMS (Signature V4 implemented in-house and checked against AWS's published examples; credentials from the environment or EKS web identity through STS) or Google Cloud KMS (tokens from the metadata server or a service-account key file's JWT grant) — which binds the wrapping to the same fields where it can (AWS's encryption context, Cloud KMS's AAD). Postgres (migration 0007) and the synced directory data hold only the ciphertext, nonce, wrapped key, backend, key id and a four-character hint; a deleted credential's row loses its key material.

The **`CredentialResolver`** turns a synced credential into its plaintext key when a request needs it. Its cache is keyed by tenant and credential id, and a hit also requires the very same sealed payload (provider, nonce, ciphertext). So a replaced key is never served from the old entry, and a rewrap (a new wrapping and version, the same payload) is a hit with no KMS call; the directory's sync forgets a credential only when its payload changes or it is deleted, and the gateway keeps each credential's health under a fingerprint of its payload, so a rewrap keeps a rejection or a cooldown either. A slow decryption of a replaced payload never overwrites the newer entry. The sync publishes the new directory first, then forgets each deleted or replaced payload with a tombstone that lasts two TTLs, so a request still holding the previous directory is served but cannot cache that plaintext again. The resolver has a TTL (`control_plane.credentials.cache_ttl`, 10 minutes), one KMS call per credential for a burst (the others wait for it), failures remembered for 10 seconds so an outage does not become a stampede, and, while the KMS fails, a cached key served for up to one more TTL (counted as `stale`). A cached credential costs a read lock and a map lookup, with no allocation. A credential that cannot be decrypted makes its provider ineligible for that request (`credential_unavailable`): the gateway never falls back to the operator's key for a tenant that expected to pay. Go cannot guarantee that secrets are wiped from memory; data keys are zeroed after use where the code holds the only copy.

### 16.3 Main config example

```yaml
# switchyard.yaml
version: 1

server:
  listen: ":8080"
  admin_listen: "127.0.0.1:9090"      # /metrics and /admin/v1/*; keep private
  max_request_bytes: 10MiB
  shutdown_grace: 60s

storage:
  mode: redis                          # memory (quickstart and dev only) | redis
  redis:
    cache_url: ${REDIS_CACHE_URL:-redis://localhost:6379/0}   # evictable: allkeys-lru
    state_url: ${REDIS_STATE_URL:-redis://localhost:6380/0}   # budgets and limits: noeviction
  ledger:
    driver: postgres                   # memory | postgres
    dsn: ${DATABASE_URL}

include:
  - catalog/*.yaml                     # models, deployments, prices, quality priors

providers:
  - id: openai
    type: openai
    base_url: https://api.openai.com/v1
    api_key: ${OPENAI_API_KEY}
  - id: anthropic
    type: anthropic
    base_url: https://api.anthropic.com
    api_key: ${ANTHROPIC_API_KEY}
    forward_headers: [anthropic-beta]  # client headers are not forwarded unless listed
  - id: google
    type: gemini                       # Google's native API; type openai with .../v1beta/openai also works
    base_url: https://generativelanguage.googleapis.com/v1beta
    api_key: ${GEMINI_API_KEY}
    timeouts: { first_token: 2m, total: 10m }
  - id: together
    type: openai
    base_url: https://api.together.xyz/v1
    api_key: ${TOGETHER_API_KEY}
  - id: gpu-cluster                    # self-hosted vLLM
    type: openai
    base_url: http://vllm.internal:8000/v1
    tags: [self_hosted, zdr]
    max_concurrency: 64                # per replica; when saturated, traffic spills over
    timeouts: { connect: 2s, first_token: 20s }

routing:
  default_profile: balanced
  expected_output_tokens: 500
  profiles:
    cheap:    { min_quality: 0.65, objective: cost }
    balanced: { min_quality: 0.80, objective: cost }
    quality:  { min_quality: 0.92, objective: cost }
    fast:     { min_quality: 0.80, objective: latency }
  assessor:
    type: heuristic                    # signal weights can be tuned here
  fallback: { max_deployments: 3, retries_per_deployment: 1 }

aliases:                               # virtual model names for applications
  code-review: auto:quality
  autocomplete: auto:fast

semantic_cache:
  embedding_model: text-embedding-3-small@openai   # or a self-hosted TEI or Ollama deployment
  lookup_timeout: 150ms

policies:
  - id: default
    profile: balanced
    baseline_model: claude-sonnet-5-5  # "what you'd have used without Switchyard"
    substitution: { mode: pinned }     # pinned | equivalent (with max_quality_drop)
    routing_mode: enforce              # enforce | observe
    max_cost_per_request_usd: 0.50
    budgets:
      - { scope: tenant, window: month, limit_usd: 2000, soft_at: 0.8, soft_profile: cheap, on_exhausted: block }
      - { scope: key,    window: day,   limit_usd: 100,  on_exhausted: notify }
    cache:
      exact:    { enabled: true, ttl: 24h, scope: tenant }
      semantic: { enabled: false, min_similarity: 0.95, ttl: 72h, max_chars: 2000 }
    rules:                             # first match wins
      - name: staging-is-cheap
        match: { header: { x-env: staging } }
        set:   { profile: cheap }
      - name: eu-keys-stay-in-eu
        match: { key_tags: [eu] }
        set:   { require_tags: [region_eu] }
      - name: code-needs-quality
        match: { task: coding, difficulty_gte: 0.5 }
        set:   { min_quality: 0.85 }

tenants:
  - id: acme
    policy: default
    keys:
      - id: acme-backend
        hash: sha256:4be1c0…           # from `switchyard keys generate`; the key itself is never stored
        tags: [prod]
```

### 16.4 Catalog example

```yaml
# catalog/models.yaml
# Illustrative entries. Real IDs, prices and priors are curated and dated in Phase 2.
# Prices are USD per 1M tokens. Quality priors are 0..1 starting estimates (§10.2).
models:
  - id: llama-3.3-70b
    context_window: 131072
    max_output_tokens: 8192
    capabilities: [streaming, tools, json_mode]
    quality: { general: 0.70, coding: 0.62, reasoning: 0.58, extraction: 0.75 }
    token_ratio: 1.05                  # relative to the bytes/4 estimate
    deployments:
      - provider: gpu-cluster
        upstream_model: meta-llama/Llama-3.3-70B-Instruct
        pricing: { input: 0.10, output: 0.10 }            # amortized GPU cost
      - provider: together
        upstream_model: meta-llama/Llama-3.3-70B-Instruct-Turbo
        pricing: { input: 0.88, output: 0.88 }
        quality_offset: -0.02                             # quantized variant

  - id: claude-sonnet-5-5
    context_window: 200000
    capabilities: [streaming, tools, parallel_tools, vision, json_schema, prompt_caching]
    quality: { general: 0.93, coding: 0.95, reasoning: 0.92, extraction: 0.94, tool_use: 0.95 }
    deployments:
      - provider: anthropic
        upstream_model: claude-sonnet-5-5
        pricing: { input: 3.00, output: 15.00, cached_input: 0.30, cache_write: 3.75 }
        # An announced change, in block style: pricing.changes: [{from: "2027-01-01", input: 2.50}].
        # from is a date (00:00 UTC) or an RFC 3339 time; prices a change omits are inherited.
        latency_hint: { ttft_ms: 900, tokens_per_sec: 70 }

  - id: text-embedding-3-small
    type: embedding
    dimensions: 1536
    deployments:
      - provider: openai
        upstream_model: text-embedding-3-small
        pricing: { input: 0.02 }
```

### 16.5 Validation

Validation fails fast but reports every error, not just the first. It checks that:

- there are no unknown keys;
- every reference resolves: deployments to providers, policies to profiles and models, aliases to targets, and the embedding model whenever any policy enables the semantic cache;
- numbers are in range: prices ≥ 0, qualities within [0, 1], thresholds within (0, 1];
- dated price changes have a well-formed `from`, in strictly increasing order, and each sets at least one price;
- key hashes are well formed and unique;
- `baseline_model` is set wherever `auto` is allowed;
- Redis is configured whenever a feature needs it.

`switchyard config validate` runs the same checks, so CI can run them too.

### 16.6 Reload

See §14.8.

## 17. Security considerations

### 17.1 Threats and controls

| Threat | Controls |
|---|---|
| **Provider credentials leak.** These are the most valuable asset: a leaked key is direct spend. | Secrets come only from env vars or secret files, with KMS or Vault later. They are never logged: a redacting log handler enforces this and tests scan the log output. The admin config endpoint never exposes them. Outbound traffic goes only to configured base URLs. |
| **Gateway keys are stolen or guessed.** | Keys are 32 random bytes, base64url-encoded, with an `sy_` prefix that secret scanners can recognize. They're stored only as SHA-256 hashes. Because the keys are 256-bit random rather than human-chosen passwords, a fast hash is safe and keeps auth in microseconds. Comparison is constant-time. Keys can be revoked by config, or at runtime through the control plane (§17.2), which also gives keys an expiry and rotation with a grace period; repeated auth failures are rate-limited. |
| **Data leaks across tenants.** | The tenant ID is part of every cache key, budget key and ledger row. Reporting queries are filtered by tenant in the store layer, not in the handlers, and isolation tests cover this. |
| **Denial of wallet.** An attacker or a bug runs up cost. | Per-request cost caps, budgets, a `max_tokens` cap, requests-per-minute and concurrent-stream limits, and allow lists. Inflating a request's apparent difficulty can't push its cost past the policy's cap. |
| **Denial of service and resource exhaustion.** | Body limit (10 MiB) and header limits, a JSON depth limit, `ReadHeaderTimeout`, idle timeouts, per-write deadlines on streams, and per-deployment concurrency caps. |
| **SSRF.** | Switchyard never fetches URLs supplied by a client. Image URLs are passed through, or the deployment is filtered out. Operator provider URLs come from operator config. Tenants' own endpoints (P17, §17.3) are the one place a tenant chooses a URL the gateway connects to: every such connection passes the egress policy, checked at dial time on the address actually connected to (no proxy, no redirects, private, loopback, link-local and metadata ranges and IPv6 forms that embed them denied by default), so the operator's network, cloud metadata and the gateway itself are unreachable by construction. |
| **Sensitive data at rest.** | Content is never logged. The ledger holds metadata only. Cached content is opt-in, bounded by TTLs, scoped to the tenant and purgeable. Redis and Postgres must be private, with AUTH and TLS. |
| **Admin surface exposed.** | The admin API listens on a separate port bound to localhost by default. When `server.admin_token` is set, `/admin/v1/*` requires it as a Bearer token, compared in constant time; failures get `401 invalid_admin_token` and are limited per address by the auth-failure guard. The token must be at least 32 characters with no whitespace or control characters, and it is required whenever `admin_listen` isn't a loopback address; a reload can't remove it from an exposed listener. `/metrics`, `/healthz` and `/readyz` on the admin listener stay open. Reloads, purges and every control-plane write (§17.2) are written to an audit log, never with key material. Because a web page can reach a loopback listener with a "simple" cross-site request (no CORS preflight), and a loopback listener may run without a token, every `/admin/v1/*` request that carries `Origin` or a cross-site `Sec-Fetch-Site` gets `403 cross_site_request`, and one with a non-empty body that is not `application/json` gets `415`: operators' tools send neither header, and the JSON type forces a browser into a preflight the listener never grants. On a loopback listener the `Host` must be a loopback name (`403 invalid_host` otherwise), which stops DNS rebinding from reading admin GETs. The header checks run before the token's, so a page cannot use up the failed-token limit of the operator's address; the media-type check, which may read a byte of a chunked body (within 5 s), runs after it, so an unauthenticated client gets its 401 with nothing read. |
| **Client headers smuggled upstream.** | Client headers aren't forwarded except through a per-provider allow list (e.g. `anthropic-beta`). The client's `Authorization` header is never forwarded, and neither are its `tracestate` or baggage (§15.3). |
| **Policy evasion through prompt content.** | Content affects only the quality estimate, never authorization, allow lists, budgets or caps. |
| **Refusal shopping.** | Refusals and content-filter responses are never retried on another provider (§7). |
| **Compliance.** | Data residency and zero-data-retention requirements are enforced as hard filters through deployment tags (`region_eu`, `zdr`). |
| **Kubernetes deployment.** | The Helm chart's pods pass Pod Security "restricted" (non-root, read-only root filesystem, no capabilities, `RuntimeDefault` seccomp, no service-account token, no service links). Secrets reach the pod only from a Secret through `envFrom`; the chart refuses to render a secret field of the config (admin token, provider keys, Redis URLs, the ledger DSN) that isn't a single `${VAR}`, `${VAR:-default}` or `${file:…}` reference, and its errors name the field, never the value. A NetworkPolicy is on by default: the API port from anywhere, the admin port (`/metrics` open, `/admin/v1/*` behind the token) only from the release's namespace or the peers you list. It is enforced only where the cluster's network plugin enforces NetworkPolicy. |
| **Tenant credentials (BYOK) leak or are misused.** A tenant's provider key in the database is as valuable as the operator's. | Envelope encryption under a KMS (§16.2): the database holds ciphertext bound to its tenant, credential id and provider, and a database dump without the KMS is useless; moving a ciphertext to another row does not open. The plaintext lives only in each replica's cache, for a TTL, and never in the synced data, logs, metrics, errors, the ledger or admin answers (only a four-character hint); the adapters scrub both the tenant's and the operator's key from what providers echo; the log scrubber also matches `sya_` tokens, Vault tokens and Google access tokens; the conformance leak scan covers all of them. Refusals and rate limits belong to the key that got them, in both directions: a tenant key's go to its credential (a 403 or 404 to that deployment only), the operator key's keep the deployment out for the operator's key only (a circuit of its own, not the breaker, and the rate-limit cooldown), and only key-independent failures (5xx, timeouts, connection errors) feed the shared breaker; every path that records an attempt's health (the executor and the hedge race) sorts them the same way. A tenant expecting to pay is never silently served with the operator's key. |
| **KMS compromise or outage.** | The KMS backends use the standard library only, with a timeout, a bounded response and no redirects; their errors name the backend, operation and status, never a token, key material, signed header or body. KMS credentials are config secrets (Vault token or token file re-read on change) or ambient (AWS environment and web identity, the GCE metadata server). An outage keeps cached credentials working and makes uncached ones' providers ineligible, counted in `kms_requests_total` and `credential_resolutions_total`. Rotation: a new active key wraps new credentials, old key ids stay readable, and `POST /admin/v1/credentials/rewrap` moves every credential, idempotently. |
| **Tenant admin tokens stolen or over-reaching.** | `sya_` plus 32 random bytes, stored as SHA-256 with a hint, with expiry and immediate revocation synced like keys. Default-deny: only routes registered as tenant routes take them, each confining the token to its own tenant (another tenant's objects answer 404, as missing ones do); every operator route, and any key field a policy matches on (tags, policy, rate limit), is 403 `forbidden_scope`. Only the operator creates them. The admin guard and failure limiter apply as to the operator's token, and audit lines name the actor. |
| **Supply chain.** | Few dependencies with pinned versions, `govulncheck` in CI, an SBOM, and a distroless image that runs as non-root on a read-only filesystem. GitHub Actions are pinned by commit SHA, and base and compose images by digest. The release workflow is split into a read-only `check` job (tests, chart lint, kubeconform, the kind install test, and chart packaging) and a `release` job that holds the write permissions and runs only the checkout, Go, artifact, Docker and GoReleaser steps it needs (no helm). The BuildKit frontend (`# syntax=`) is pinned by digest too. Go tools run via `go run module@version` and never enter go.mod. |

### 17.2 Dynamic control plane (P14)

Tenants and API keys can be issued, changed and revoked at runtime through the admin API ([admin-api.md](admin-api.md)), without a config edit or a reload, with `control_plane.enabled` (which requires the Postgres ledger: the control plane's tables live in the same database and migration sequence, 0005). Code: `internal/controlplane`.

- **Two sources, one directory.** The configuration's tenants and keys stay as they are, read only. The database adds tenants (`cp_tenants`: policy, rate limit, budgets) and keys (`cp_keys`: tenant, hash, last-four hint, tags, policy, rate limit, expiry). Each replica holds an immutable in-memory *directory* of both, swapped atomically: authentication is one atomic load, one SHA-256 and one map lookup, plus a time comparison for a database key (its expiry, and `max_staleness`). The `auth.Principal` a key authenticates as carries the key's view of its tenant (its policy, rate limit and budgets, with only this key's tags and policy) and its precomputed budget scopes, so the policy engine never scans a tenant's keys, and a request sees one consistent tenant for its whole life: a revocation stops new requests, and in-flight ones finish. The gateway snapshot (catalog, adapters, policy engine, router) holds no tenant state, so a control-plane change never rebuilds it and never drops the adapters' connection pools.
- **Writes.** Every write is one transaction that takes an advisory lock, then one value of the `cp_version` sequence for every row it changes, and sends `NOTIFY switchyard_control_plane, '<version>'`. The lock makes versions commit in order, so a replica that has applied version *v* has seen every change up to *v*, and an incremental read of `version > v` can never skip a concurrent writer's row. Deletes are soft (`deleted_at`, `revoked_at`); deleting a tenant revokes its keys in the same write.
- **Propagation.** Each replica loads every active row at startup, before it is ready (`/readyz` checks `control_plane`), then keeps a dedicated `LISTEN` connection (reconnected with jittered backoff from 100 ms to 5 s) and, on each notification, reads the rows changed since its version in one repeatable-read transaction, applies them and rebuilds its directory. It also polls every `control_plane.poll_interval` (default 5 s), so a lost notification, or a pooler that drops `LISTEN`, delays a change by one interval at most. The replica that served an admin write syncs at once and waits up to a second for a sync whose read started after the write (a read sequence number, not a version, which a restore could fool), saying in `X-Switchyard-Applied` whether one succeeded; usually it has, so a key created there authenticates there as soon as the response arrives. In tests, a change reaches a second replica in a few milliseconds by notification.
- **History that goes back.** An incremental read trusts that the database never forgets a version it has shown. A restore from a backup, or a failover to an asynchronous standby, breaks that: rows the replicas applied can vanish (a "ghost" key that no admin call can find, hence revoke) and new writes can reuse versions the replicas think they have seen. So each read also returns the database's head (the highest version of any row and of the `cp_version` sequence, in the same snapshot); a head below the replica's version triggers a full reload that **replaces** the database part, logged at WARN and counted (`trigger="regression"`). A failover can leave the sequence ahead of the lost rows, which the head check cannot see, so every replica also does a full, replacing reload every 5 minutes (`FullResyncInterval`, `trigger="full"`): any divergence heals within that. A key lost this way comes back only by being created again, not by a revocation. A replacing reload would also trust any database that answers, so migration 0005 writes a random installation id in `cp_meta` (copied by restores and replicas): a replica remembers the id it loaded at startup and refuses every read from another installation, or from a database without one (ERROR, `result="wrong_installation"`), keeping its directory and letting its staleness grow, and its admin writes answer 503 without touching that database (as they do before the full load); a deliberate move needs a restart. `cp_meta` holds one row at most (a `singleton` primary key), and its `gen_random_uuid()` makes PostgreSQL 13 the minimum.
- **Cost.** Authenticating a config key through the directory costs what it did through the old key store (about 64 ns and one 48-byte allocation, `BenchmarkAuthenticate` in `auth` and `controlplane`); a database key with an expiry and `max_staleness` adds one clock read (about 91 ns, the same allocation). The Principal grew from 80 to 128 bytes (the tenant view and budget scopes it carries) and is boxed into the request context once per request; the allocation count through the auth middleware is unchanged (`BenchmarkMiddleware`). A sync that changes anything rebuilds the whole directory, linear in keys: on the build machine (Apple M-series, 2026-11-30, without the race detector), a directory of 100,000 database keys builds in about 47 ms and 82 MB of short-lived allocations (`BenchmarkBuild100k`), a full load of them from Postgres plus the build takes about 140 ms, and one change on top of them reaches the directory in about 110 ms. The bounds tested are 5 s for the full load and 1 s for one change (`TestPostgresSync100k`, up to five rounds); well beyond a few hundred thousand keys, an incrementally updated directory would be the next step.
- **Budget gauge.** `budget_utilization_ratio` reports the configuration's budget scopes only, as before P14. The database's budgets are enforced the same way but left out of the gauge, which reads the budget store once per scope at every scrape, under one 1 s timeout, and would need a series per database tenant and key; their spend is in the usage report.
- **Fail-safe staleness.** When syncs fail, a replica keeps its last directory: keys keep working, `control_plane_syncs_total{result="error"}` counts the failures, `control_plane_last_sync_timestamp_seconds` shows the age, and the first failure is logged at WARN (the recovery at INFO). The age counts from the *start* of the last successful read, since its data is as of then. With `control_plane.max_staleness` set, the database's keys are refused once the age passes it (counted in `control_plane_stale_rejections_total`): for operators who prefer refusing to serving a key that may have been revoked. Validation requires at least 1 s and 3 × `poll_interval`: just before a poll ends, a healthy replica's directory is one interval plus a read and a rebuild old, and the margin also covers one failed poll. A stale refusal is the gateway's condition, not a bad key, so it answers `503 control_plane_stale` with `Retry-After: 1` and is not reported to the per-address limit on failed authentications: the configuration's keys keep working, from the same client address too. The auth middleware learns why a key was refused through `auth.Checker`; an expired key gets 401 but is not counted either (its hash matched a real entry), while a revoked or deleted one is gone from the directory and counts like a guess.
- **Clocks.** Expiry is checked on each replica's own clock, a rotation's grace period starts at the database's `now()`, and "in the future" on create is the serving replica's clock; with skew between them a key expires at slightly different instants on different replicas, and a short grace period is only as exact as the clocks. That is accepted: replicas run NTP.
- **IDs and collisions.** Tenant and key IDs follow the config's rules and are unique across sources: the admin API refuses (409) an ID or key hash the configuration uses, and writes to a config entry get 409 `read_only_source`. If a later reload adds a colliding ID or hash, the configuration wins: the database entry is skipped (a tenant with its keys), logged at WARN and counted in `control_plane_skipped_total`, and listings show it, and the keys of a skipped tenant, with `"skipped"`. A colliding id addresses the configuration's entry for reads and writes alike (a write gets 409 `read_only_source`); the skipped database row is reached with `?source=database`. Ids carry state: a tenant's cache namespace, budget spend and usage history are keyed by id, whatever the source. The admin API refuses an id a database tenant ever had (soft-deleted rows keep their key), but it cannot know an id a configuration file had and dropped, so a retired config id reused through the API (or the other way round) inherits that state; operators must never reuse one.
- **Policies.** A database tenant may name a configuration policy or a database operator policy; a database key also one of its own tenant's policies; budgets only a profile in force, checked by the config's own validation (`config.CheckTenantWith`) and again within the store's write, which refuses a database policy that is deleted or out of scope. If a reload removes a policy, or invalidates a database one, the entries naming it are skipped (fail closed) until it is back.
- **Policies in the database (P18).** `cp_policies` (migration 0009: id, tenant, `extends`, the policy's own fields as a JSON body, timestamps, soft deletes and versions from `cp_version`, in the syncer's changes and head) holds operator policies and tenant policies `~<tenant>.<name>` (§13.3-13.5). Writes check, within their transaction, the chain of database policies they extend (scope, cycles, depth) and every policy reference (a tenant's, a key's, an `extends`): a deleted database policy or a tenant policy id without a row is refused (`ErrUnknownPolicy`), and an id the database has no row for is resolved against the configuration in force, which the app hands the store (`Store.SetConfigPolicies`; a store never told it refuses every such id, failing closed), so a delete racing a reference can never leave a dangling one. Creating a policy whose id an active tenant, key or policy already names (a deleted id, or a configuration policy a reload removed) answers 409 `policy_id_referenced` listing them, checked within the create's write, unless `?adopt=true` (audited as such): they would silently route by it. A delete refuses (409 `policy_in_use`) while an active tenant, key or policy names the policy, listing them, unless a configuration policy of the same id shadows the row (those references use the configuration's); deleting a tenant deletes its policies. A reload builds its new directory and compiles its database policies for the staged snapshot (glob index included) without the directory's lock, then commits the snapshot and puts the directory in force under it (rebuilding first if a sync landed meanwhile), so no request on the new snapshot uses policies flattened on the previous configuration and syncs never wait on the compile; once the directory is in force the snapshot drops the primed overlay, so a request still on a replaced snapshot uses the policy set in force. Explain never decrypts a stored credential (it takes it as usable), so callers cannot make the gateway call the KMS at will. The operator explains a request as any key with the directory and policies in force (`POST /admin/v1/explain`, full rule trace; a tenant admin token its own keys, with the API key's view). The admin API (`/admin/v1/policies` for the operator, `/admin/v1/tenants/{id}/policies` for the operator and the tenant's tokens) has ETags, strict 64 KiB bodies, `?dry_run=true` (validate and answer the flattened policy and its hash, storing nothing), audit lines and limits (`control_plane.policies`: 20 per tenant, 64 rules per policy, 500 operator policies). A tenant token may assign its own policies to its own keys, and only to keys whose policy is none or one of its own: a policy the operator assigned to a key, and the tenant's base, stay the operator's (an operator-assigned key policy is per key: a tenant token can revoke that key and create one that gets the tenant's base, so restrictions every key must carry belong in the base; and the operator's policies created under a tenant's path are the tenant's to edit). A tenant token's `extends` must be its base or one of its own policies, checked before any lookup, with one fixed answer for anything else (or a chain that does not resolve), so it learns nothing of other policies; its view of a flattened policy shows the rules it inherits from its base by name and source only, and its chain up to the base. Dry runs are audited like writes (`dry_run: true`); `DELETE ?dry_run=true` is refused (400). A database policy may not take a configuration policy's id (refused, and skipped if a reload adds it) or `default`.
- **Keys.** Created server side (the plaintext `sy_` key is returned once, by create and rotate, and only its SHA-256 and last four characters are stored) or from a caller-supplied hash. An optional `expires_at`; revocation is immediate and soft; rotation issues a new key with the tags, policy, rate limit and own expiry the rotation's write reads from the old row, and gives the old one a grace period (`grace`, default none: revoked at once). The own expiry (`expires_at`) and the grace end (`grace_until`) are separate columns, the key stops at the earlier of the two, and a grace end only ever moves earlier, so a retried rotation neither loses the own expiry nor extends the grace; a revoked or expired key cannot be rotated (409 `key_inactive`). The admin API accepts `expires_at` from 1970 to 9999; the directory clamps any stored value to the int64-nanosecond range without wrapping (before 1677: expired; after 2262: never), and a stored `0001-01-01T00:00:00Z`, Go's zero time, reads as expired, not as "never". Listings show the hint, never the hash.
- **Conventions.** JSON under `/admin/v1/`, behind the admin token; strict decoding (unknown fields are 400); cursor pagination (`limit` up to 1,000, `after`, `include_revoked`) in byte order, which the id columns' `COLLATE "C"` keeps under any database collation; an `ETag` of the row version, honored by `If-Match` on updates, deletes and rotations (412 on a mismatch); errors in the gateway's OpenAI-shaped envelope; and an audit line for every write, accepted or not, with the action, tenant and key IDs, never key material. With the control plane off, the listings show the configuration's entries and the writes answer 404 `control_plane_disabled`.
- **Bring your own key (P16).** The control plane also stores tenants' `byok` mode (`cp_tenants.byok`), their provider credentials, sealed (`cp_credentials`, at most one active per tenant and provider), and their admin tokens (`cp_admin_tokens`, hashed), all in migration 0007 and synced like keys: the directory indexes a database tenant's credentials by provider and its admin tokens by hash (one SHA-256 and a map lookup, with expiry and `max_staleness` as for keys). Neither the synced data nor the directory ever holds a plaintext key; the gateway decrypts through the `CredentialResolver` (§16.2). Credentials and tokens belong to database tenants; a configuration tenant declares its credentials in the file. Deleting a tenant revokes its tokens and deletes its credentials in the same write.
- **Credential ids** are unique per tenant (`cp_credentials` primary key `(tenant_id, id)`), so one tenant can neither learn nor squat another's; everything derived from a credential (the directory, the resolver's cache, its health, the ledger's `credential`, `<tenant>/<id>`) is tenant-qualified. The resolver's cache also checks the sealed payload on every hit, and is reset when the Syncer reloads after a version regression, so a restore can never hand one row's plaintext to another.
- **Shredding.** Deleting a credential clears its ciphertext and wrapped key in the live row only: dead tuples (until VACUUM), the WAL and backups keep the sealed blob (never the plaintext) until they expire. Destroying (or disabling) the KEK, or the key version, that wrapped it is the crypto-shred.
- **Tenant-scoped admin tokens.** The server puts an `AdminActor` (the operator, or a tenant and its token id) in every admin request's context. `HandleAdmin` routes are the operator's and refuse tenant tokens (403 `forbidden_scope`); `HandleAdminTenant` routes take them and confine them to their tenant: its keys (no tags or rate limit, and only its own policies, §13.4), credentials, its own policies, tokens (list and revoke, not create), usage and cache purge. Audit lines carry `actor` (and `actor_tenant`).
- **Deferred:** a CLI over the admin API, last-used timestamps on keys, credentials below the tenant (per key), and a UI. (Tenants' own endpoints and per-credential concurrency limits landed in P17: §17.3.)

### 17.3 Tenant endpoints and the egress policy (P17)

A database tenant can route to endpoints it runs or rents itself (its Azure OpenAI resource, a self-hosted vLLM or TGI server, a regional provider) through the admin API (`/admin/v1/tenants/{id}/endpoints`, [admin-api.md](admin-api.md)), with `control_plane.endpoints.enabled`. Code: `internal/egress`, `internal/controlplane` (`endpoint.go`, `admin_endpoints.go`), `internal/gateway/endpoints.go`.

- **What an endpoint is.** A wire (`openai`, `anthropic` or `gemini`: the existing adapters), a base URL, an auth mode (the wire's own header, `bearer`, `api-key` for Azure, or `none`), timeouts at most the operator's (`control_plane.endpoints.timeouts`, also the defaults), an optional `max_concurrency` (capped by `control_plane.endpoints.max_concurrency`), operator-only `tags`, and up to `max_models` models. A model either **serves** a catalog chat model (the endpoint becomes one more deployment of it for this tenant only, with the catalog model's context, quality and capabilities, which it may only narrow) or is a **tenant-only** model with a name that may not be a catalog model, an alias or `auto…` (409 `model_name_conflict`). Prices are the tenant's, exact decimals; unknown prices rank last, as in the catalog. Stored in `cp_endpoints` (migration 0008), synced like credentials; the endpoint's key is an ordinary P16 credential whose provider is `endpoint:<id>`, sealed and AAD-bound as before, and deleting the endpoint deletes and shreds that credential in the same write. Configuration tenants have none (409 `read_only_source`: the operator declares providers in the file).
- **Namespacing.** An endpoint's provider id is `~<tenant>.<endpoint>` and its deployment id `<model>@~<tenant>.<endpoint>`. Config ids cannot contain `~` or `.`, so a tenant endpoint never shares an id, a health handle, an adapter, an affinity entry or a cache validation with an operator provider, and an operator glob such as `*@openai` never matches it; a policy's explicit allow and deny lists apply to tenant deployments by these ids, and `tenant_endpoints: deny` on a policy excludes them all (`denied by policy (tenant_endpoints: deny)`).
- **The overlay.** Tenant deployments never enter the catalog or the router of a snapshot. Each replica keeps, per endpoint version, the endpoint's adapter (built once, with the guarded transport and the auth mode) and its health handles (breaker, cooldown, TTFT statistics and concurrency, detached from the shared tracker), and per tenant and snapshot an *overlay*: the endpoints' deployments, resolution tables and a `router.Overlay` (the router's deployments plus the tenant's, built once). A request takes its tenant's overlay with one directory lookup and one comparison of the endpoints' versions; a tenant without endpoints pays the lookup only, so `BenchmarkExecute` is unchanged. Resolution consults the overlay first (tenant-only names and pinned tenant deployments), then the catalog, whose concrete models gain the endpoints that serve them; `auto` and equivalent substitution include serving endpoints (a tenant-only model has no quality prior, so it is reachable by name only, with substitution off). Routing then treats tenant deployments like any other candidate: cost-aware (a self-hosted endpoint priced at 0 wins), health, failover to the operator's deployments, hedging. Explain marks them `source: tenant_endpoint`. A sync that deletes or replaces an endpoint drops its entry on every replica (the app prunes after each directory change), closing its idle connections and forgetting its health; a request still holding it gets an adapter that fails like an unreachable host.
- **What never uses them.** Shadow sampling and the judge (a request a tenant endpoint served is not offered, and a comparison is never a tenant deployment), the semantic cache's embedder (an operator deployment), savings baselines (catalog deployments only; a tenant-only model's requests save nothing), and observe mode, which serves the catalog's deployments of the requested model. The exact and semantic caches are tenant-scoped already, and a hit is validated against the request's own overlay, so an entry from a deleted endpoint is a miss.
- **The egress policy** (`control_plane.endpoints.egress`, `internal/egress`) applies to every connection to a tenant endpoint: requests, streams, reconnects of the pooled client, and `?verify=true`. The adapter's transport has no proxy (`Proxy: nil`: a proxy would make the dial-time check see the proxy, not the target), certificate verification always on, response headers capped at 64 KiB, redirects refused (and counted), and the existing body caps. Its dialer resolves the host once, checks each answer, dials the allowed ones as IP literals (so there is no second resolution to rebind), and a `net.Dialer.Control` hook checks the socket's actual remote address again before connecting. Denied by default: 0/8, 10/8, 100.64/10, 127/8, 169.254/16 (cloud metadata), 172.16/12, 192.0.0/24, 192.0.2/24, 192.88.99/24, 192.168/16, 198.18/15, 198.51.100/24, 203.0.113/24, 224/4, 240/4; `::`, `::1`, IPv4-compatible `::/96`, NAT64 (`64:ff9b::/96`, `64:ff9b:1::/48`), `100::/64`, ORCHID, `2001:db8::/32`, `fc00::/7` (including AWS's `fd00:ec2::254`), `fe80::/10`, `fec0::/10`, `ff00::/8`; IPv4-mapped addresses are checked as their IPv4, and 6to4 and Teredo addresses by the IPv4 they embed. The operator adds `deny_cidrs`, opens holes with `allow_cidrs` (a peered VPC range; never over `deny_cidrs`), restricts host names with `allow_hosts` globs and sets `allowed_ports` (default 443) and `allow_http` (default false). At create and update time the same rules check the URL's shape (scheme, port, userinfo, query, literal IPs in every form Go's parser or a resolver might accept, `localhost`, single-label names and internal suffixes such as `.internal`, `.local`, `metadata.*`), answering 400 `egress_denied` with a reason category; a refusal at resolution or dial time is reported to the tenant like an unreachable host (502 `endpoint_unreachable` on verification, a failover or 502 on a request), so the API cannot be used to map the operator's network. Every refusal counts in `switchyard_egress_denied_total{reason}`, and the `SwitchyardEgressDenied` alert fires on dial-time ones. Operator providers and the KMS clients keep their own transports.
- **Per-credential concurrency.** A database credential may set `max_concurrency`, bounded by `control_plane.credentials.max_concurrency` (default and cap), and an endpoint likewise; both are per replica. Each attempt holds a slot of its provider's handle and of its credential's (taken and given back together on every path: the executor, retries, hedges), and a saturated credential or endpoint makes its deployments ineligible for the request (`credential_saturated`), so routing moves on; when every candidate is saturated the answer is 429 `tenant_credential_saturated` with `Retry-After: 1`. A credential without a limit has no handle and costs nothing.
- **Accounting and metrics.** Costs use the tenant's prices; budgets count them. The payer is the endpoint's credential (`<tenant>/<credential id>`) or, with auth `none`, `<tenant>/endpoint:<id>`. Metrics never carry tenant-chosen strings: tenant deployments are labeled `deployment="tenant_endpoint"`, `provider="tenant_endpoint"` and the served catalog model or `model="tenant_model"`; usage events keep the real ids, which only the tenant's own reports show.
- **Hardening after review (round 1, 2026-12-04).**
  - *Destinations.* Cloud metadata and link-local addresses (169.254.0.0/16, including 169.254.169.254 and ECS's 169.254.170.2; `fe80::/10`; AWS's `fd00:ec2::254`; Alibaba's 100.100.100.200; Oracle's 192.0.0.192), also when embedded in an IPv6 address, form a hard deny set that `allow_cidrs` can never open; validation refuses `allow_cidrs` entries broader than /8 (IPv4) or /32 (IPv6). IPv6 is allowed only inside global unicast `2000::/3`, minus the special ranges (now also `::ffff:0:0:0/96` SIIT with its IPv4 checked, `3fff::/20`, `5f00::/16`, `2001:2::/48`); NAT64 addresses are decoded at RFC 6052's positions for `/96` and the local-use `/48`, and ISATAP interface ids by their IPv4.
  - *Resolution and dialing.* Names are resolved fully qualified (a trailing dot), so the resolver's search domains (Kubernetes' `<ns>.svc.cluster.local` and the like) never apply; the connect timeout bounds the lookup and every address attempt together.
  - *Responses.* The guarded transport asks for no compression and never inflates; a response, a whole stream included, is cut at `control_plane.endpoints.max_response_bytes` (64 MiB) as an upstream error. Connections per endpoint are capped at its concurrency limit, which defaults to 32 (`control_plane.endpoints.max_concurrency.default`) instead of unlimited.
  - *Keys follow only the URL they were stored for.* A replace that changes an endpoint's base URL (scheme, host, port, path or query: a path-routed gateway's other account is another destination; round 2, A22), wire or auth mode deletes and shreds its credential in the same write (`"credential": "removed"` in the answer, `credential_removed` in the audit line, both from what the write itself reports); the key must be stored again. A credential for `endpoint:<id>` is checked, inside its own write (Postgres: `FOR SHARE` on the endpoint row), against an active endpoint that sends a key, so a concurrent delete can never leave a live key behind.
  - *Loop protection.* Requests to tenant endpoints carry `X-Switchyard-Hop` (the hops of the client's request, then this installation's hop id, a hash of the control plane's installation id); a request carrying the gateway's own hop id, or more than 8 hops, is refused with 508 `loop_detected` before routing. No trace context (`traceparent`) is sent to tenant endpoints.
  - *Concurrency.* An endpoint keeps one concurrency handle across its versions (a replace changes its limit, never its count), and credential limits are kept per tenant and provider, so neither a replace nor a delete-and-recreate admits attempts past the cap. A saturated candidate makes the answer a retryable 429 even when other candidates were excluded for other reasons.
  - *Isolation details.* Policy globs follow `path.Match` for every deployment id, the catalog's and tenants' alike (round 2, B22): a list treats a model the same whoever serves it. Tenant-only names may not contain `/`, so `*@~*` and `*@~acme.*` cover every tenant-only deployment; a served catalog model with a `/` in its id needs `*/*@~*`, exactly as its catalog deployments need `*/*@<provider>`. `tenant_endpoints: deny` is the complete switch. A tenant-only model keeps its name for its tenant when the operator later adds a catalog model or alias with it, an alias to `auto` included (the tenant's own names are resolved first; the admin API lists the conflict), rather than silently moving the tenant's traffic to the operator's providers. A request uses the adapter of the endpoint version it was planned on. Overlays are rebuilt from the directory under the layer's lock (so a request racing a delete never resurrects an endpoint), dropped when a new snapshot commits, and pruned after reloads as after syncs; a tenant overlay holds only the tenant's deployments and shares the catalog's (about 500 bytes of router state per overlay, whatever the catalog's size). The metric bucket names (`tenant_endpoint`, `tenant_model`, `tenant_credential`) are reserved as provider and model ids.
  - *Round 2.* The hard deny set also holds Azure's WireServer (168.63.129.16), GCP's IPv6 metadata server (`fd20:ce::254`) and AWS's IPv6 link-local services (`fd00:ec2::/64`: IMDS and EKS Pod Identity). Inside the local-use NAT64 prefix `64:ff9b:1::/48` (denied unless `allow_cidrs` opens it) every RFC 6052 layout a translator there may use (/48, /56, /64, /96) is read, and any denied reading denies the address (a reading in 0.0.0.0/8, which is how one layout sees another's zero padding, is skipped). `allow_cidrs` and `deny_cidrs` take at most 64 entries each, and refusal log lines are limited to one per endpoint and reason per 10 seconds, with the count suppressed since. Endpoint verification builds a throwaway adapter and touches no live endpoint's state (a High finding: it shared the layer's handle map without its lock). A credential's concurrency handle forgotten while in use is dropped when its last attempt ends; an overlay built on a replaced snapshot serves its request but is never cached; a request takes its endpoints and their credentials from one directory load. The loop-protection hop id is a stable hash, derived from the installation id or from `control_plane.endpoints.loop_id`, which separately operated deployments sharing an installation id (a staging restored from a production backup, regions sharing a control plane) must set to distinct values; an intermediary that strips `X-Switchyard-Hop` defeats the check, and the endpoint concurrency limit and the key's rate limit then bound a loop.
  - *Round 3.* A retired credential handle's pending drop is one-shot and is canceled when a credential for the provider takes the handle back; a Release with nothing in flight is ignored, counted and logged once per handle. Under `tenant_endpoints: deny` routing skips the tenant's overlay entirely, so its model names capture nothing. On the gemini wire, whose adapter puts `upstream_model` in the URL path, it may not contain `..` or a `/` beyond a leading `models/`.
  - *Accounting.* A request a tenant endpoint served records no savings (the metric gets nothing; the ledger's baseline is its own cost), since its usage is the tenant's server's word.
  - *Observability.* Dial-time and resolution-time refusals are logged at INFO with the tenant and endpoint ids and the host (never the address); the `SwitchyardEgressDenied` alert fires on denied destinations only, not on redirects, which a tenant's server sends at will. Traces, unlike metrics, carry tenant and endpoint ids (the deployment and provider attributes), as they already carry tenant ids.
- **Deferred:** background health probes of endpoints, mTLS client certificates and custom CA bundles, private connectivity beyond `allow_cidrs`, tenant quality priors for `auto` on tenant-only models, embeddings on tenant endpoints, and cluster-wide concurrency limits.

## 18. Deployment: self-hosted & SaaS

The same binary serves every deployment model.

### 18.1 Self-hosted tiers

| Tier | Topology | State |
|---|---|---|
| Quickstart | A single binary or container with `storage.mode: memory` and one provider key | In-process; lost on restart |
| Small production | `docker compose`: 1–2 replicas, Redis for cache and state, Postgres | Shared |
| High availability | Kubernetes with the Helm chart in `deploy/helm/switchyard` (P9; docs/kubernetes.md): at least 3 replicas, autoscaling on CPU and in-flight requests, separate Redis instances for cache and state, managed Postgres, an OTel collector | Shared |

**Helm chart (P9).** The chart deploys only the gateway; Redis and Postgres are your own (managed or otherwise), given as URLs in a Secret. A config, catalog or Secret change rolls the pods through checksum annotations, with `maxUnavailable: 0`. Because the ConfigMaps and the Secret have fixed names, a failed upgrade leaves the new config in place for any old pod that restarts, so the documented upgrade is `helm upgrade --wait --rollback-on-failure` (`--atomic` in Helm 3) after a `switchyard config validate` of the rendered config. With autoscaling on, the chart keeps rendering `replicas`, from the live Deployment through `lookup`, so enabling the HPA never drops pods.

### 18.2 SaaS evolution

The SaaS build swaps implementations behind the seams that already exist, with no rewrite:

| Seam | Self-hosted MVP | SaaS |
|---|---|---|
| `ConfigSource` | YAML files | A control-plane API or database, cached as a snapshot and pushed or polled |
| `KeyStore` | Key hashes in config, plus the control plane's tenants, keys and tenant-scoped admin tokens in Postgres with LISTEN/NOTIFY propagation into each replica's directory (P14, P16, §17.2) | The same, with policies in the database |
| `CredentialResolver` | Env vars and secret files for the operator's keys; tenants' own keys from the config, or from Postgres sealed under a KMS (local, Vault, AWS, Cloud KMS) and decrypted into a per-replica cache (P16, §16.2) | The same, with tenants' own endpoints behind an egress policy and per-credential concurrency |
| `UsageSink` | Postgres | Kafka or ClickHouse for analytics and billing export |
| `VectorIndex` | Redis | Redis, or a dedicated vector database per region |
| Isolation | The operator is the trust boundary | Per-tenant quotas, noisy-neighbor limits, optionally dedicated data planes |

Architecturally, SaaS adds a **control plane** (tenants, keys, policies, billing, UI) next to the existing **data plane**, which stays the stateless gateway described here. Data planes can be deployed per region to meet data-residency needs.

## 19. Project structure

```
switchyard/
├── cmd/switchyard/            # CLI: serve · config validate · keys generate · route explain
├── internal/
│   ├── app/                   # composition root: config snapshot → wired components
│   ├── server/                # listeners, middleware, graceful shutdown
│   ├── api/
│   │   ├── openaiapi/         # /v1/* handlers, OpenAI error envelope
│   │   ├── syapi/             # /switchyard/v1/* (usage, explain, feedback)
│   │   └── adminapi/          # /admin/v1/*
│   ├── schema/                # canonical OpenAI-shaped types, validation, capability extraction
│   ├── gateway/               # pipeline orchestration per endpoint
│   ├── auth/                  # keys, principals, admin auth
│   ├── controlplane/          # tenants and keys at runtime: directory, Postgres store, syncer, admin API (P14)
│   ├── config/                # schema, loading, ${…} expansion, validation, reload
│   ├── catalog/               # models, deployments, pricing, capabilities, aliases
│   ├── policy/                # policies, rules, matching, header tightening
│   ├── quality/               # Assessor, Estimator, heuristic implementation
│   ├── router/                # filters, estimates, ranking, plans, explanations
│   ├── executor/              # attempts, retries, fallback, breakers, deadlines
│   ├── providers/             # Adapter interface, error kinds, registry
│   │   ├── openai/            # OpenAI and every OpenAI-compatible upstream
│   │   ├── anthropic/         # Messages API, including SSE translation
│   │   └── gemini/            # generateContent, SSE translation, signature-carrying ids
│   ├── sse/                   # reader, writer, aggregator, replay
│   ├── cache/                 # exact, semantic, key derivation, embedder client
│   ├── promptcache/           # prefix chains, cache_control markers, affinity store (memory, Redis)
│   ├── budget/
│   ├── ratelimit/
│   ├── usage/                 # cost calculation, events, sinks, reports, savings
│   ├── health/                # latency stats, breaker registry, in-flight counts
│   ├── store/
│   │   ├── redisstore/        # including embedded Lua scripts
│   │   ├── pgstore/           # including embedded migrations/
│   │   └── memstore/          # dev/test implementations of every store
│   └── telemetry/             # slog, Prometheus, OpenTelemetry
├── configs/
│   ├── switchyard.example.yaml
│   ├── quickstart.yaml        # memory mode, one provider
│   └── catalog/               # curated model catalog
├── deploy/
│   ├── Dockerfile
│   ├── compose.yaml           # gateway, Redis ×2, Postgres (+ optional observability stack, TEI)
│   ├── grafana/
│   └── prometheus/            # scrape config, alert rules
├── test/
│   ├── fakeupstream/          # scriptable fake OpenAI and Anthropic servers (faults, latency, SSE)
│   ├── fixtures/              # recorded or handcrafted provider payloads and streams
│   ├── conformance/           # openai-go SDK suite run against the gateway
│   └── load/                  # overhead and soak harness
├── docs/
│   ├── DESIGN.md
│   ├── PLAN.md
│   ├── admin-api.md           # the admin API, every endpoint (P14)
│   └── adr/                   # one file per decision, added when a decision is revisited
├── Makefile
└── go.mod
```

**Rules**

- Everything lives under `internal/`, so the MVP makes no commitments to a public Go API.
- Domain packages depend on interfaces. Only `app` imports concrete adapters and stores.
- `gateway` is the only package that knows the order of the pipeline's steps.
- There are no package-level mutable globals. The metrics registry, clock and random source are injected, so tests are deterministic.

## 20. Testing strategy

| Layer | What | How |
|---|---|---|
| Unit | Router, policy, quality, cost calculation, cache keys, error classification | Table-driven tests, plus property tests with `rapid` |
| Translation | Adapter requests, responses and streams | Golden files from recorded or handcrafted fixtures; fuzzing of the SSE parser and decoders |
| Component | Executor, budgets, rate limits | Scripted fake upstreams (`httptest`) with fault injection; `miniredis` with Lua |
| Integration | Redis 8 vector search, Postgres ledger | `testcontainers-go`, behind an `integration` build tag |
| Conformance | OpenAI compatibility | The official `openai-go` SDK run against the gateway, with a fake upstream for each adapter |
| Load and soak | Overhead, leaks | A Go load harness with a mock upstream, pprof, and a 1-hour soak |
| Live smoke (manual) | Real providers | `make smoke` with real keys, opt-in only and never in CI |

**Critical paths that must have tests:**

1. OpenAI wire fidelity, including streaming and tool calls.
2. Translation correctness for each adapter.
3. Commit-point semantics: no retry after the first byte, and a client disconnect cancels the upstream.
4. Error classification, and the retry and fallback decisions that follow from it.
5. Router invariants: the hard constraints always hold, the cheapest option within a preference tier wins, and explanations are accurate.
6. Budget admission under concurrency.
7. Cost calculation for each provider, including cached tokens.
8. Cache key derivation, tenant isolation, and the semantic near-miss set.
9. Auth: key verification, admin isolation, and no secrets in logs.

CI runs unit and component tests on every push, and integration and conformance tests on every pull request. Load tests run nightly or on demand.

## 21. Decision log

| # | Decision | Alternatives considered | Why |
|---|---|---|---|
| D1 | Go for the data plane | Python/FastAPI, Rust, TypeScript | See §8.1. |
| D2 | OpenAI Chat Completions as the canonical internal format | A neutral internal schema; pairwise translators | Most clients and many upstreams already speak it, so OpenAI-wire upstreams need no translation. It also means N adapters instead of N² translators. |
| D3 | Routing as deterministic constrained optimization | A weighted score; an ML router in the hot path | It matches the stated goal (the cheapest model that meets the requirements), and it's explainable and testable. ML can still plug in through `Estimator`. |
| D4 | Quality from priors combined with heuristic difficulty (§10.4) | Static tiers only; an LLM classifier on every request | Needs no training data, adds only microseconds, and can be calibrated later. |
| D5 | Substitution is opt-in (`pinned` by default), with an observe mode | Substitute by default | Silent model swaps destroy trust. Observe mode shows the money first. |
| D6 | Redis in cache and state roles, a Postgres ledger, and in-memory implementations | Redis only; SQLite; ClickHouse | Redis suits hot counters and caches, while money needs a durable SQL ledger. The memory implementations serve tests and the quickstart. |
| D7 | Semantic cache off by default, partitioned exactly, failing open | On by default; embedding the whole conversation | False positives are the main risk, and exact partitioning removes most of them. |
| D8 | No retries after the commit point | Buffering the first N tokens before committing | Buffering adds latency to every stream, and retrying after bytes have reached the client corrupts the output. |
| D9 | Upstream calls use the same stream mode as the client | Always stream upstream and aggregate | Keeps non-streaming responses byte-faithful. The aggregator still exists for caching. |
| D10 | Budgets via atomic admission of the estimate, then settlement, in integer micro-USD | Check-then-act; reservations with expiry | No overshoot from concurrency; a crash errs toward over-counting; one key per window. |
| D11 | YAML with `${…}` secret references, strict decoding and atomic reload | TOML; env vars only; viper or koanf | YAML fits ops tooling such as Helm and Kubernetes, strict decoding catches typos, and the approach needs few dependencies. |
| D12 | A native Anthropic adapter; Gemini through Google's OpenAI-compatible endpoint for the MVP (the Gemini half is superseded by D18) | Native adapters for every provider; the compatibility endpoints for all of them | Anthropic positions its compatibility endpoint for testing rather than production, and it lacks some features. Google's endpoint is good enough to start with. |
| D13 | First-match declarative rules now, CEL later | CEL now; a custom DSL | It's the simplest thing that covers the stated needs, and CEL fits the same rule shape later. |
| D14 | Gateway endpoints under `/switchyard/v1`, with admin on a separate listener | Adding them under `/v1`; a single listener | Avoids collisions with future OpenAI paths and keeps admin from being exposed by accident. |
| D15 | No payload logging; the cache is the only content store, and it's opt-in | Logging prompts for debugging | Privacy by default. Storing content is an explicit operator choice. |
| D16 | Refusals and content filters are never retried on another provider | Treating them as retryable | Prevents policy evasion by refusal shopping. |
| D17 | Dated prices are resolved when the catalog is built, and the gateway rebuilds its snapshot at each change, on a timer for the next one (P10, 2026-11-23) | Every consumer looking prices up by time; editing the catalog on the day; a fixed once-a-minute check (up to a minute late) | One price set per snapshot keeps ranking, caps, accounting and budgets consistent with each other, and an announced change applies on time without anyone editing the catalog. Price-dependent choices (the judge's and embedder's deployment) pick among permitted deployments only, so no price change can fail a switch or a startup. |
| D18 | A native Gemini adapter (generateContent v1beta) as the default for `google`, carrying thought signatures in the tool-call id (`gm1_` + base64url of a model hash, Gemini's id, the signature and a check), with Google's skip value for ids without a signature for the model; the `openai` and `anthropic` adapters shorten tool-call ids over 40 and 64 characters to a hash (P11, 2026-11-25) | Keeping the OpenAI-compatible endpoint; emitting and accepting `extra_content.google.thought_signature` as that endpoint does; caching signatures in the gateway by id (Redis, with a TTL); the Interactions API | The compatibility endpoint is beta and lacks cached and thinking token reporting, forced tools, JSON mode and long output, and standard OpenAI clients drop its signature field, which breaks multi-turn tools on Gemini 3 and 4. The id is the one field every client echoes, so the design needs no state, no TTL and no client changes. The cost is long ids (about 4/3 of the signature), which other providers' limits make the gateway shorten when a conversation moves on. The Interactions API keeps state on Google's side. |
| D19 | Prompt-cache affinity is a cost, not a rule: the router's estimate prices the cached plus written tokens a deployment's provider last reported for the request's prefix at `cached_input` when the request can read them, and the uncached rest at `cache_write` where breakpoints go; an entry is recorded only where the provider can serve it (Anthropic: at the breakpoints sent); the budget filter and admission stay pessimistic; affinity is keyed by a tenant-scoped chain of SHA-256 hashes over the rendered prefix in memory or the state Redis; client `cache_control` is forwarded to Anthropic and removed for OpenAI; automatic block-level breakpoints are opt-in per policy (on in the shipped configs); 1-hour writes have their own price and token class (P12, 2026-11-29) | Sticky sessions (always the same deployment); assuming a discount from a per-model minimum table; top-level automatic `cache_control`; hashing the raw request bytes; storing content or the conversation id | A sticky rule would keep a conversation on a deployment even when moving is cheaper, and ignore tiers and caps; as a cost, the warm deployment wins exactly when staying is cheaper and everything else about routing is unchanged. Observed tokens need no minimum table and give no discount to providers or prompts that don't cache. Block-level markers work on every Anthropic host, Bedrock's `bedrock-runtime` included. Canonical hashes survive client re-serialization and moved markers; tenant scoping and storing only hashes keep one tenant's prompts from leaking into another's routing. |
| D20 | The Responses API is stateless, with two paths chosen per attempt: native passthrough (model replaced, `store: false`) on deployments with the `responses` capability, and a chat shim elsewhere; routing always reads the request's chat translation, with a per-endpoint capability view in which `responses` supplies the tool capabilities; stored-state features are refused everywhere, and features with no chat equivalent plan only native deployments (P13, 2026-11-29) | Storing responses so `previous_response_id` works; translating every request to chat, OpenAI's included; a separate capability vocabulary for Responses | Storage would make the gateway a database of prompts and answers, and a fallback could never continue another provider's stored state; clients replaying output items is the docs' own recipe for `store: false`. Passthrough keeps what chat cannot carry (encrypted reasoning, built-in tools) where the upstream speaks the API. One routing view keeps policies, budgets and affinity identical across endpoints; capabilities too, except that `responses` includes the API's function tools (`tools`, `parallel_tools`, `forced_tools` hold on native deployments for this endpoint), since GPT-6 calls tools only through it and the catalog lists describe Chat Completions. Widening more (`json_schema`, `vision`) would hide gaps that hold on both APIs. |
| D21 | Tenants and keys at runtime live in the ledger's Postgres (migration 0005) beside the configuration's read-only ones; each replica merges both into an immutable directory swapped atomically, outside the gateway snapshot; changes propagate by LISTEN/NOTIFY with polling as the safety net, under an advisory lock that makes versions commit in order; a request keeps the directory entry it authenticated with; config wins collisions and dangling policies fail closed (P14, 2026-11-30) | A second datastore (etcd, Redis pub/sub); rebuilding the gateway snapshot per change; Redis pub/sub for revocation; per-request database lookups with a TTL cache; storing policies in the database too | No new dependency to run, and money and identity share one durable store. Rebuilding the snapshot would recreate every provider adapter and its connection pool for each key issued. A per-request lookup puts the database on the hot path and makes revocation as slow as the TTL; the directory keeps authentication at one hash and one map lookup. NOTIFY gives sub-second revocation, and polling bounds the delay when notifications are lost (poolers often drop LISTEN). Without the lock, two concurrent writers could commit out of version order and an incremental read could skip one forever. Keeping policies in the file keeps governance reviewable and reloadable as before. |
| D22 | Hedged requests are a per-policy opt-in that races the first attempt against at most one hedge on the next plan entry after a delay of the primary's measured p95 time to first token, decided by a compare-and-swap at the commit point, with only the handler's goroutine writing; the hedge's estimate is reserved as a sum and a canceled loser that reached its upstream is charged its exact usage when its upstream reported it, else its estimated input; requests with hosted tools are never hedged; streaming misses coalesce by replaying a bounded buffer of the leader's events, and a leader that leaves hands the stream over to its followers (P15, 2026-11-30) | Hedging every request, or every attempt; a fixed delay only; an EWMA-based delay; lanes writing through a shared, locked exchange; buffering a stream's first events before committing; charging nothing for a canceled loser; coalescing streams by re-chunking the cached aggregate | Hedging is extra spend, so it is a governance decision with a per-deployment budget like retries. A p95 hedges about one request in twenty by construction, where an EWMA (a mean) would hedge about half; a short ring buffer adapts to a provider's changing latency and costs no allocation. Deciding before any byte and writing from one goroutine makes "exactly one writer" structural rather than a locking discipline. Providers bill input they processed, so a free loser would understate spend. Replaying the leader's exact bytes keeps every follower's stream identical to the leader's, keep-alives included, which a re-chunked aggregate would not. A hosted tool's side effect cannot be canceled, so such requests are left alone. Handing a stream over keeps one request's client (another key's, perhaps) from ending everyone's stream; capping the flight at its leader's deadline, and letting a request follow only when that cap costs it at most a tenth of its timeout, keeps anyone from holding a leader's response or bill open past its own deadline while still letting clients that set their own timeout share. |
| D23 | Bring your own key (P16, 2026-12-01): a tenant's own provider key per configured provider, used per its `byok` mode (`off`, `preferred`, `required`), sealed with envelope encryption (AES-256-GCM per credential under a fresh data key bound to tenant, credential and provider; the data key wrapped by a KMS: local, Vault Transit, AWS KMS or Cloud KMS, all over `net/http` with SigV4 and JWT grants in-house) and decrypted into a per-replica cache keyed by tenant and credential id and checked against the sealed payload on every hit; health per key (the tenant's credential or the operator's key) for refusals and rate limits, the breaker for key-independent failures only; a credential that cannot be used makes its provider ineligible, never falling back to the operator's key; tenant-scoped admin tokens, default-deny | Plaintext keys in Postgres; one KMS call per request; cloud SDKs; tenants' keys sharing the deployment's breaker; silently using the operator's key when the tenant's fails; per-route allow lists in every handler without a server-side default | Enterprise tenants must pay providers on their own contracts, and an operator must never carry spend a tenant expected to pay. A database dump without the KMS is useless, and a moved ciphertext does not open. The cache keeps the KMS off the hot path (a cached credential costs a map lookup) and an outage of it from failing tenants with cached keys. Per-credential health keeps one tenant's bad key from taking a deployment away from everyone. The standard library keeps the dependency count flat (§17.1). Default-deny authorization means a new admin route is operator-only until someone decides otherwise. |
| D24 | Tenant endpoints (P17, 2026-12-03): a database tenant's own endpoints, as deployments that exist only in its per-request overlay (provider `~<tenant>.<endpoint>`), serving catalog models or tenant-only models, with their keys as P16 credentials; every connection through an egress policy enforced at dial time on the dialed IP (resolve once, dial literals, a `Control` hook re-checks; no proxy; redirects refused) with a deny-by-default range table, plus per-credential and per-endpoint concurrency limits per replica | Validating URLs only at create time; a hostname allow list as the only control; an outbound proxy for tenant traffic; adding tenant deployments to the shared catalog and router; rebuilding the router per request; letting tenant endpoints serve other tenants or the operator's shadow and judge | A create-time check cannot stop DNS rebinding or multi-record answers; checking the address the socket connects to can. A proxy would hide the target from the check and add an operational dependency. Keeping tenant deployments out of the catalog makes cross-tenant use impossible by construction rather than by filtering, and the per-tenant overlay keeps the hot path of tenants without endpoints untouched. Metrics bucket tenant ids, so tenants cannot blow up cardinality or read each other's names. |

## 22. Risks & mitigations

| Risk | Impact | Mitigation |
|---|---|---|
| Quality is misjudged and hard requests go to weak models | Visible quality regressions and lost trust | `pinned` default, observe mode, conservative bars, client hints, the explain endpoint, relaxation metrics, and Phase 8 evaluations with shadow sampling |
| Gaps in translation, especially tools and streaming edge cases | Broken clients | A conformance suite using the official SDK against every adapter, golden fixtures, and filtering on capabilities instead of lossy mapping |
| Semantic cache false positives | Wrong answers | Off by default, exact partitions, a high threshold, near-miss tests, and similarity telemetry |
| Stale prices in the catalog | Wrong costs and savings | Prices snapshotted into each event, the catalog version in reports, a price-review checklist, and price sync after the MVP |
| Overstated savings | Lost credibility | Conservative definitions, overhead subtracted, the approximation stated in every report, and projected savings kept separate from realized savings |
| The gateway becomes a single point of failure | Every LLM feature goes down at once | Stateless replicas, optimizations that fail open, the degraded-mode table, readiness gates, and load tests |
| Provider rate limits and quotas | Storms of 429s | Per-deployment concurrency caps, 429 cooldowns, the retry budget, and provider diversity in plans |
| Scope creep (Responses API, a UI, and so on) | The MVP never ships | Explicit non-goals and a post-MVP backlog |

## 23. Open questions

1. **Language.** Are you happy with Go? Python is viable; switching would change §8 and the project layout, not the architecture.
2. **Name.** Keep "Switchyard"? From Phase 0 on, it determines the binary, header and env var names.
3. **Substitution default.** The proposal is `pinned`, with savings coming from `auto:*` models, provider arbitrage, caching and observe-mode previews. Should any tenant type default to `equivalent`?
4. **Ledger.** The proposal is Postgres in production and in-memory for development. Do you also need a zero-dependency durable option, such as SQLite, for single-node self-hosting?
5. **Providers.** Which upstreams and self-hosted servers matter most to you first? Do you have API keys for live smoke tests and for recording fixtures?
6. **Scale horizon.** What request rate and how many tenants do you expect within 12 months? The answer sets metric-cardinality defaults and when ClickHouse and control-plane work should start.
7. **License.** Apache-2.0 helps adoption; AGPL or BSL protects a SaaS business. This doesn't block Phase 0.
