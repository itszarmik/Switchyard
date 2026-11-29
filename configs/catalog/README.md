# Model catalog

`models.yaml` is the curated Phase 2 catalog that `configs/switchyard.example.yaml` includes. Every model ID, price, context window and output limit in it was checked against the provider's official pages on **2026-11-11**. Each deployment's `pricing.source` and `pricing.checked` record where and when.

Re-check prices at least every 90 days. `switchyard catalog lint` reports older entries. Two Gemini prices change sooner than that; both changes are in the catalog as dated price changes (see below).

## Sources

| Provider | Prices | Model IDs, limits, features |
|---|---|---|
| OpenAI | <https://developers.openai.com/api/docs/pricing> | Model pages under <https://developers.openai.com/api/docs/models/>, the GPT-6 guide <https://developers.openai.com/api/docs/guides/latest-model>, the prompt caching guide, the Chat Completions API reference, and <https://developers.openai.com/api/docs/guides/embeddings> |
| Anthropic | <https://platform.claude.com/docs/en/about-claude/pricing> | <https://platform.claude.com/docs/en/about-claude/models/overview> and the structured outputs page. Cross-checked with the `claude-api` skill's model table (cached 2026-11-03), which agrees. |
| Google | <https://aistudio.google.com/docs/pricing> (where `ai.google.dev/gemini-api/docs/pricing` now redirects) | `https://aistudio.google.com/docs/models/<id>`; for the native API (rechecked 2026-11-21) the generateContent reference <https://aistudio.google.com/api-reference/generate-content/generate-content> and the function-calling, structured-output, thinking, caching and long-decode guides under <https://aistudio.google.com/docs/>; the OpenAI compatibility page <https://aistudio.google.com/docs/openai> |
| Together | <https://docs.together.ai/docs/serverless/models>, which matches <https://www.together.ai/pricing> | The same table (context length, function calling, structured outputs), plus the chat completions reference, the parameters page and the OpenAI compatibility page |
| Self-hosted | none (see below) | Model card <https://huggingface.co/Qwen/Qwen3.5-9B>, plus vLLM's request schema in `vllm/entrypoints/openai/chat_completion/protocol.py` and `vllm/sampling_params.py` on `main` |

## How the entries were chosen

- **OpenAI.** Small: `gpt-6-luna`. Mid: `gpt-6.1-sol`. Frontier: `gpt-6-astra`. These are the three models OpenAI's model catalog recommends as starting points. The embedding model is `text-embedding-3-small`.
- **Anthropic.** The current lineup from the models overview: `claude-fable-5-2`, `claude-opus-5-5`, `claude-sonnet-5-5` and `claude-haiku-5-5`. Claude Mythos 5.2 is left out because only verified organizations can use it.
- **Google.** `gemini-3.8-flash` (the model in Google's compatibility examples) and `gemini-4-carbon` (the most capable model). Both are stable.
- **Open weight.** `Qwen/Qwen3.5-9B`, an Apache-2.0 model served by Together and on the self-hosted vLLM cluster. Together's serverless catalog currently has no Llama model.

## Price conventions

- Prices are USD per 1M tokens, written as strings so the decimal text stays exact.
- `cached_input` is the cache-hit price. `cache_write` is the per-token cache-write price:
  - Anthropic: the 5-minute write (1.25x input). Its 1-hour write is `cache_write_1h` (2x input), from the same pricing page, rechecked on 2026-11-29 with the other Claude prices. The gateway bills a 1-hour write at `cache_write_1h` when Anthropic reports it (`usage.cache_creation.ephemeral_1h_input_tokens`): from a client's `"ttl": "1h"` marker or from a policy's `prompt_cache: {breakpoints: auto, ttl: 1h}`. Without the price such writes would be billed at `cache_write`, and `config validate` warns about a policy that places 1-hour markers on a deployment without it.
  - OpenAI GPT-6: the default 30-minute write (1.25x input).
  - Gemini: not set, because Gemini charges storage per token-hour, not per token written.
- Only one price tier fits the schema, so each entry uses the default tier. These tiers are left out:
  - OpenAI GPT-6 prompts over 272K input tokens cost 2x for input and cache, and 1.5x for output.
  - Claude Haiku 5.5 prompts over 100,000 tokens cost 0.50 input and 2.50 output.
  - Batch, flex and fast/priority tiers, and regional uplifts.

## Dated price changes

A provider that announces a price change gets it in `pricing.changes`, so the change takes effect on its date without anyone editing the catalog that day:

```yaml
pricing:
  input: "2.00"
  output: "10.00"
  cached_input: "0.10"
  source: https://aistudio.google.com/docs/pricing
  checked: "2026-11-11"
  changes:
    - from: "2026-12-01"
      input: "4.00"
      output: "20.00"
      cached_input: "0.20"
```

- **Format.** Each change has a `from` and at least one of `input`, `output`, `cached_input`, `cache_write` and `cache_write_1h`. Changes are listed in strictly increasing `from` order.
- **Inheritance.** A change replaces the prices it gives. A price it leaves out keeps its value from before the change: the base prices, or the earlier changes'.
- **Time zone.** `from` is a date, `YYYY-MM-DD`, which means 00:00 UTC, or an RFC 3339 timestamp with an offset, such as `2026-12-01T00:00:00-08:00`, for a provider that names a time zone. Google names none for its changes, so they take effect at 00:00 UTC: if Google switches later in the day, the gateway overstates cost for those hours, which is the safer error for budgets.
- **When it applies.** Prices are resolved when the gateway builds its snapshot: at startup, on each reload, and at each change's time, without a reload (a timer wakes the gateway then; a check once a minute retries a failed switch). Costs in the usage ledger, budget spend, routing and cost caps all switch then; requests in flight finish at the prices they started with. `switchyard route explain` and `switchyard eval` use the prices in force when they run.
- **Lint.** `switchyard catalog lint` shows each deployment's next change as a notice, and a change already in force as a notice too, so lint keeps passing on the day a change takes effect. Fold such a change into the base prices and remove it when convenient, and update `checked` once you have verified them.

The two changes in the catalog:

- `gemini-4-carbon`: Google lists 2.00 / 10.00 / 0.10 "through November 30, 2026", then 4.00 / 20.00 / 0.20 from December 1, 2026.
- `gemini-3.8-flash`: Google lists 0.75 / 3.75 / 0.075 through December 31, 2026, then 1.50 / 7.50 / 0.15 from January 1, 2027.

## Self-hosted price: deliberately unset

`qwen3.5-9b@gpu-cluster` has no price. An amortized price depends on your GPU cost, utilization and measured throughput, and no provider page can verify those. The deployment is therefore commented out in `models.yaml`, so the shipped catalog passes `catalog lint`. Uncomment it once you have a price; an unpriced deployment ranks last and fails `catalog lint`. To compute one:

```
USD per 1M tokens = (GPU $/hour × GPUs) / (sustained tokens/sec × 3600 × utilization) × 1,000,000
```

For example, with made-up numbers that are **not a price**: one GPU at $2.00/hour, 1,500 tokens/s and 50% utilization gives 2 / (1500 × 3600 × 0.5) × 1e6 ≈ 0.74. Use the same figure for input and output unless you measure prefill and decode separately.

## Capabilities

A capability is listed only when the provider documents it for that model, on the endpoint Switchyard calls (Chat Completions, the Messages API, or Gemini's generateContent; `responses` is the Responses API itself). The comments in `models.yaml` say why each capability is listed or left out. The main gaps:

- **responses on GPT-6.** The three GPT-6 models list `responses`: the gateway serves `POST /v1/responses` on them natively, forwarding the client's Responses body (with `store: false`) instead of translating it to Chat Completions, which keeps encrypted reasoning items and built-in tools. `responses` also means the Responses API's function tools: for a `/v1/responses` request, such a deployment counts as having `tools`, `parallel_tools` and `forced_tools` even though its list (which describes Chat Completions) lacks them, so GPT-6 serves function-calling Responses requests natively while chat completions with tools still never reach it. Only those three are widened: the other capabilities (`json_schema`, `vision` and the rest) are the model's own and hold on either API, and a widening beyond what the Responses API itself adds would hide real gaps. Other deployments serve the endpoint through the chat shim, with their lists as written. Only an OpenAI-wire deployment can use the capability; list it on an OpenAI-compatible host only if that host implements the Responses API, function calling included.
- **GPT-6 has no `tools` capability** (for Chat Completions; see `responses` above for `/v1/responses`). OpenAI says Astra and Sol support tool calling only through the Responses API. Luna supports function calling in Chat Completions only with `reasoning_effort: "none"`, and its default is `medium`.
- **json_schema** means native structured outputs everywhere; no adapter emulates it. On Claude, the adapter reduces the client's schema to the subset Anthropic supports, as Anthropic's SDKs do: unsupported keywords (`minimum`, `maxLength`, `maxItems` and so on) move into the field's description and every object gets `additionalProperties: false`.
- **json_mode on Claude.** Listed for all four models. The anthropic adapter emulates `json_object` with a system-prompt instruction, never with a forced tool, so it works on the models that reject forced tools. It is best effort: the output is not constrained to valid JSON. Use `json_schema` (native structured outputs) when validity matters.
- **forced_tools on Claude.** Fable 5.2, Opus 5.5 and Sonnet 5.5 return 400 for a forced `tool_choice` (`any` or `tool`), so only Haiku 5.5 lists `forced_tools`. The gateway never sends `tool_choice: "required"` or a named function to the others.
- **sampling.** Not listed for any Claude model (Opus 5.5 and Fable reject `temperature` and `top_p`; Sonnet 5.5 and Haiku 5.5 reject non-default values), for GPT-6 (the GPT-6 guide says to remove them when reasoning is on, which is the default), or for Gemini (Google's guides say Gemini 3.6+ and Gemini 4 ignore them). The gateway always removes `temperature` and `top_p` for a deployment without `sampling`. Listed for Qwen on Together and vLLM.
- **Gemini on the native API** (provider type `gemini`, the shipped default). Both models list `streaming`, `stream_usage`, `tools`, `parallel_tools`, `forced_tools`, `vision`, `json_mode`, `json_schema` and `prompt_caching`:
  - `parallel_tools`: the model returns several function calls in one turn. Google has no switch to turn that off, so `parallel_tool_calls: false` is not honored.
  - `forced_tools`: `tool_choice: "required"` and a named function map to mode `ANY`, with `allowedFunctionNames` for the name.
  - `json_mode` and `json_schema`: `responseMimeType: application/json`, plus `responseJsonSchema` with the client's JSON Schema as is (Google ignores keywords it does not support rather than rejecting them).
  - `prompt_caching`: implicit caching is on by default from 4,096 input tokens on these models, and hits are reported as `cachedContentTokenCount`, which the gateway prices at `cached_input`.
  - `vision`: base64 data URLs only. The gateway does not fetch https image URLs, so such a request goes to another deployment.
  - Left out: `n` (`candidateCount` is unsupported on Gemini 3 and later), `logprobs`, `seed` and `penalties` (not documented for these models), `sampling` (see above), `temperature_2` and `completions`.
- **Gemini through Google's OpenAI-compatible endpoint** (provider type `openai`, `base_url: https://generativelanguage.googleapis.com/v1beta/openai`). The catalog's lists then claim more than that endpoint documents: it shows only `tool_choice: "auto"`, does not document `json_object`, parallel tool calls or cached-token reporting, and standard OpenAI clients drop the thought signatures it sends. Give each Gemini deployment a deployment-level list in your copy of the catalog:

  ```yaml
  deployments:
    - provider: google
      upstream_model: gemini-4-carbon
      capabilities: [streaming, stream_usage, tools, vision, json_schema]
  ```

- **Together vs vLLM.** The vLLM deployment is commented out until you set its price (see above). It gets a deployment-level override, because it accepts more than Together documents: `stream_usage`, `n`, `logprobs`, `temperature_2` (it validates temperature in [0, 2]) and `completions`. Tool calling on vLLM needs `--enable-auto-tool-choice --tool-call-parser qwen3_coder`. `prompt_caching` needs `--enable-prompt-tokens-details`.

## Quality priors

These are **starting estimates** (DESIGN §10.2). Only `general` is set, and the other categories fall back to it.

Each value is the model's [Artificial Analysis Intelligence Index](https://artificialanalysis.ai/leaderboards/models) (read 2026-11-11), divided by 70 and rounded to two places. The index is taken at the model's default reasoning effort, or at `high` where no default is documented. I found no public per-category source covering all of these models.

| Model | Effort used | Index | Prior |
|---|---|---|---|
| claude-fable-5-2 | high (default) | 62 | 0.89 |
| gemini-4-carbon | high | 60 | 0.86 |
| gpt-6-astra | high | 55 | 0.79 |
| claude-opus-5-5 | medium (default) | 48 | 0.69 |
| gpt-6.1-sol | medium (default) | 46 | 0.66 |
| claude-sonnet-5-5 | high (default) | 42 | 0.60 |
| gemini-3.8-flash | high | 31 | 0.44 |
| claude-haiku-5-5 | medium (default) | 25 | 0.36 |
| gpt-6-luna | medium (default) | 18 | 0.26 |
| qwen3.5-9b | — | not listed | unset |

Replace these with measurements from your own traffic in Phase 8.
