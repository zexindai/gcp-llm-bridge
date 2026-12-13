# Configuration

English | [简体中文](../zh-CN/configuration.md)

Create and edit `.env` in the project root. Docker Compose injects variables into the container in `raw` format.

Commands below use the default prebuilt image configuration (`compose.yaml`). When building locally with `compose.build.yaml`, append `-f compose.build.yaml` after `docker compose`.

## Creating Configuration

For initial setup, copy `.env.example` and restrict permissions; if `.env` already exists, edit it directly:

```bash
cp .env.example .env
chmod 600 .env
```

The default example configures Vertex AI. After filling in `BRIDGE_API_KEY`, `GOOGLE_API_KEY_1`, and `GOOGLE_PROJECT_ID_1`, Bridge generates the upstream URL automatically. Adjust the port, bind IP, and model list as needed.

## Two API Keys

| Variable | Purpose |
| --- | --- |
| `BRIDGE_API_KEY` | Bearer key sent by clients to Bridge (at least 24 characters, matches server config exactly; user-defined) |
| `BRIDGE_API_KEY_<n>` | Numbered per-client keys, e.g., `BRIDGE_API_KEY_1`, `BRIDGE_API_KEY_2`; same validation rules as `BRIDGE_API_KEY` |
| `GOOGLE_API_KEY_<n>` | Server-side Google API key for upstream `<n>`, placed only in `x-goog-api-key` |

Set `BRIDGE_API_KEY` to an independent random secret and configure the same value in your client. Bridge keys and Google keys must be distinct. After authenticating the client key, Bridge sends only the server-configured Google key upstream.

### One Client Key Per Line

To issue separate keys to multiple clients, configure numbered keys in `.env`:

```dotenv
BRIDGE_API_KEY_1=replace-me-with-first-independent-random-key
BRIDGE_API_KEY_2=replace-me-with-second-independent-random-key
BRIDGE_API_KEY_3=replace-me-with-third-independent-random-key
```

Replace the placeholders with independent random strings of at least 24 characters, none equal to any Google key. Give each client its own key. Numbering may have gaps, and identical duplicate keys are deduplicated.

The legacy `BRIDGE_API_KEY` remains valid and can be used alongside numbered keys; at least one Bridge key is required. If using only numbered keys, delete or comment out `BRIDGE_API_KEY`—do not leave empty or placeholder values, as any invalid configured key fails startup.

By default, all Bridge keys share upstream 1, or you can assign different upstreams per key. Responses tool-call state is encrypted with the matched client key, so a conversation must continue using the same key; start a new conversation after switching keys. Recreate the container after adding, modifying, or removing keys:

```bash
docker compose up -d --force-recreate
```

After a key is removed, subsequent requests with that key return 401 while other keys continue working.

### Restrict Models Per Key

Append `_MODELS` to a key name with a comma-separated list of allowed full model IDs:

```dotenv
BRIDGE_API_KEY_1=replace-me-with-first-independent-random-key
BRIDGE_API_KEY_1_MODELS=google/gemini-4-argon,google/gemini-3.8-flash
BRIDGE_API_KEY_2=replace-me-with-second-independent-random-key
BRIDGE_API_KEY_2_MODELS=google/gemini-4-hydrogen
```

For the legacy key, use `BRIDGE_API_KEY_MODELS`. Omitting `_MODELS` leaves that key unrestricted; when set, only exact model IDs in the list are allowed (no wildcards). Empty lists, invalid model IDs, `_MODELS` without a matching Bridge key, or duplicate keys with conflicting policies fail startup.

Allowlists are enforced on `/v1/chat/completions`, `/v1/responses` (including streaming), `/v1/alpha/search`, and `/v1/embeddings` (`/v1/embedding`). Unauthorized requests fail locally with HTTP 403 (`code: "model_not_allowed"`, `param: "model"`) before touching Google. `/v1/models` and `/v1/codex/models` are filtered per key.

`AVAILABLE_MODELS` still controls the display catalog only; restricted keys see the intersection of `AVAILABLE_MODELS` and their allowlist. Models listed in `_MODELS` outside `AVAILABLE_MODELS` remain callable by exact ID, subject to Google permissions.

For restricted keys, `/v1/chat/completions` buffers and inspects the JSON request body before forwarding the original bytes. Both plain JSON and `gzip`, `deflate`, or Brotli request encodings are supported up to 64 MiB compressed and decoded; responses still stream through directly. Unrestricted keys keep direct request streaming. Recreate the container after policy changes.

## Assign Google Upstreams Per Bridge Key

Each Bridge key selects its primary upstream via `_UPSTREAM` (default `1`). All upstreams share the same numbered variable scheme. The example below assigns the default client to Vertex upstream 1 and reserves upstream 3:

```dotenv
GOOGLE_API_TYPE_1=vertex
GOOGLE_PROJECT_ID_1=YOUR_PROJECT_ID
GOOGLE_API_KEY_1=<first Google API key>
BRIDGE_API_KEY_UPSTREAM=1

# GOOGLE_API_TYPE_3=vertex
# GOOGLE_PROJECT_ID_3=
# GOOGLE_API_KEY_3=
```

Upstream 1 is required; higher numbers may have gaps. To enable upstream 3, uncomment and fill in the required fields. Vertex requires a project ID and API key; AI Studio requires `GOOGLE_API_TYPE_3=ai-studio` and `GOOGLE_API_KEY_3` (leave the project ID commented out). Set `_UPSTREAM` or `_FALLBACK_UPSTREAM` to `3` on the target client and recreate the container. Adding an upstream does not route traffic to it automatically.

The legacy primary key uses `BRIDGE_API_KEY_UPSTREAM`, while numbered keys use `BRIDGE_API_KEY_<n>_UPSTREAM`. Client numbers and upstream numbers are independent. Incomplete upstream configs, references to undefined upstreams, or duplicate Bridge keys mapped to different upstreams fail startup.

Vertex supports Chat, Responses, standalone Search, and Embeddings. Bridge constructs Google endpoints from the project ID, using `EMBEDDING_LOCATION` for Vertex embeddings. No automatic fallback occurs unless configured. Allowlists and usage statistics remain tied to each Bridge key across upstream changes.

### Configure AI Studio Fallback for Vertex Chat

Configure upstream 3 as AI Studio while keeping primary upstream 1 and existing model allowlists for each client:

```dotenv
GOOGLE_API_TYPE_3=ai-studio
GOOGLE_API_KEY_3=<AI Studio key>
BRIDGE_API_KEY_FALLBACK_UPSTREAM=3
BRIDGE_API_KEY_1_FALLBACK_UPSTREAM=3
BRIDGE_API_KEY_2_FALLBACK_UPSTREAM=3
```

Bridge retries once on the fallback upstream only if the primary upstream returns HTTP 401, 403, or 429 before any output begins. Every new request starts on the primary upstream. Local rejections, timeouts, network errors, other HTTP statuses, and streams that already started sending output never trigger fallback.

- Chat and Responses retry only `google/gemini-4-hydrogen`, `google/gemini-4-neon`, and `google/gemini-4-carbon`, stripping the `google/` prefix when calling the [AI Studio OpenAI-compatible endpoint](https://ai.google.dev/gemini-api/docs/openai). DeepSeek, GLM, and other models preserve the primary upstream error.
- Standalone search evaluates eligibility against the actual search model. With `SEARCH_MODEL=google/gemini-4-hydrogen`, even requests initiated with DeepSeek fall back to Hydrogen on AI Studio for [Google Search](https://ai.google.dev/gemini-api/docs/google-search) with grounding verification.
- Inline `web_search_options` inside Chat/Responses cannot be forwarded as-is to the fallback Chat endpoint and therefore retain the primary upstream error. Use standalone search for Codex.

### Assign AI Studio Upstreams for Embedding Clients

The example below restricts `literature-lab` to the two Gemini embedding models, routing every request first to upstream 3 and falling back to upstream 2 when rejected. AI Studio bills against the project associated with the API key (`GOOGLE_PROJECT_ID_2` may remain commented as a note and cannot override billing). Other clients must opt in separately to use AI Studio.

```dotenv
GOOGLE_API_TYPE_2=ai-studio
GOOGLE_API_KEY_2=<backup AI Studio key>
GOOGLE_API_TYPE_3=ai-studio
GOOGLE_API_KEY_3=<primary AI Studio key>
BRIDGE_API_KEY_3=<independent random key >= 24 chars>
BRIDGE_API_KEY_3_NAME=literature-lab
BRIDGE_API_KEY_3_UPSTREAM=3
BRIDGE_API_KEY_3_FALLBACK_UPSTREAM=2
BRIDGE_API_KEY_3_MODELS=google/gemini-embedding-001,google/gemini-embedding-2
```

Append those two model IDs to `AVAILABLE_MODELS` so clients can see them in `/v1/models`. When AI Studio is configured as a key's primary upstream, Bridge permits only those two Gemini embedding models; other models as well as Chat, Responses, and standalone Search requests return HTTP 403 locally. When upgrading, replace retired `_GEMINI_EMBEDDING_UPSTREAM` variables with `_UPSTREAM` (legacy variable names fail startup).

Fallback for embeddings is optional and requires a distinct AI Studio key. Only when the primary upstream returns HTTP 401, 403, or 429 on `countTokens` or `embedContent` does Bridge retry that failed step on the backup upstream, then continue the remaining batch items on the backup without re-sending completed embeddings or counts. Every new batch starts on the primary upstream again. If the backup fails, that error is returned immediately. Local rejections, other HTTP statuses, network errors, and timeouts do not trigger fallback.

Logs record the final upstream in `upstream_id`, plus `fallback_from`, `fallback_status`, and `fallback_action` on fallback. Usage statistics still accumulate under the client's Bridge key and requested model.

## Embeddings API

`POST /v1/embeddings` returns OpenAI Embeddings format (`POST /v1/embedding` is a compatible alias). Vertex uses regional `:predict` (default region `us-central1`); AI Studio uses `generativelanguage.googleapis.com`'s `:embedContent`.

| Model ID | Default / Max Dimensions |
| --- | --- |
| `google/gemini-embedding-001` | 3072 |
| `google/gemini-embedding-2` (AI Studio only) | 3072 |
| `google/text-multilingual-embedding-002` | 768 |
| `google/text-embedding-005` | 768 |

Actual access depends on each key's `_MODELS` allowlist. Requests may omit the `google/` prefix; allowlist checks, response `model`, and usage stats all use the canonical ID. Embedding models added to `AVAILABLE_MODELS` appear in `/v1/models` according to key permissions and are excluded from the Codex chat catalog.

```bash
curl http://BRIDGE_HOST:4000/v1/embeddings \
  -H "Authorization: Bearer $LITERATURE_LAB_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"google/gemini-embedding-001","input":["First abstract","Second abstract"],"dimensions":768,"encoding_format":"float"}'
```

`input` accepts a single nonempty string or an array of 1–32 nonempty strings (token arrays are not supported). `dimensions` must be an integer from 1 to the model's maximum (defaults to full size when omitted). `encoding_format` defaults to `float` and also supports `base64` (little-endian float32); string `user` is accepted but not forwarded to Google. Task type parameters are not exposed and use upstream defaults.

Bridge processes inputs sequentially, returning `object: "list"`, `model`, ordered `data`, and aggregated `usage.prompt_tokens` / `usage.total_tokens`. Each step retries at most once when embedding fallback applies. If any item fails, the batch stops and returns the error while retaining usage already reported for completed items. Oversized inputs return an error rather than silently truncating. Request and upstream response body limits are 64 MiB (uncompressed JSON only). Embedding usage integrates seamlessly with date, month, and hour queries.

The bundled pricing file does not yet list rates for embedding models; the cost script preserves embedding tokens and marks them as unpriced rather than `$0.00`.

For AI Studio, each text first runs `:countTokens` to verify limits (`2048` tokens for `001`, `8192` tokens for `2`). Token accounting prefers `usageMetadata.promptTokenCount` from `embedContent` and falls back to the preflight count if omitted; a preflight alone without embedding is never billed as embedding tokens. Text is forwarded verbatim—for `gemini-embedding-2`, include any retrieval task instruction directly in the input text. Build separate vector indexes when changing model versions. See [Google Embeddings API documentation](https://ai.google.dev/gemini-api/docs/embeddings).

## Environment Variables

| Variable | Default or Meaning |
| --- | --- |
| `BRIDGE_IMAGE` | Defaults to `ghcr.io/zexindai/gcp-llm-bridge:latest`; selects the release image for `compose.yaml` |
| `PORT` | `4000`; container and host use the same port |
| `BIND_IP` | Compose defaults to `127.0.0.1`; controls the host bind interface only |
| `GOOGLE_API_TYPE_<n>` | `vertex` (default) or `ai-studio` |
| `GOOGLE_PROJECT_ID_<n>` | Required for Vertex; ignored for AI Studio |
| `GOOGLE_API_KEY_<n>` | Google API key for each enabled upstream |
| `BRIDGE_API_KEY[_<n>]_UPSTREAM` | Primary upstream number for the client key, default `1` |
| `BRIDGE_API_KEY[_<n>]_FALLBACK_UPSTREAM` | Optional AI Studio fallback upstream number; disabled by default |
| `EMBEDDING_LOCATION` | `us-central1`; Google Cloud region for Vertex `:predict` embeddings |
| `CODEX_MODELS_FILE` | `./config/codex/models.json`; host Codex catalog path bind-mounted read-only by Compose |
| `AVAILABLE_MODELS` | Comma-separated `publisher/model` display list; defaults to Argon only |
| `SEARCH_MODEL` | Optional dedicated model for `/v1/alpha/search`, e.g., `google/gemini-4-hydrogen`; defaults to request model |
| `BRIDGE_API_KEY_NAME`, `BRIDGE_API_KEY_<n>_NAME` | Optional display label (1–64 chars) in usage stats and logs; defaults to variable name |
| `USAGE_DB` | `data/usage.sqlite`; SQLite usage DB path (inside `/app/data` in Docker) |
| `USAGE_DATA_DIR` | Defaults to Docker named volume `bridge-usage`; set to a host directory path to bind-mount `/app/data` (Compose only) |
| `USAGE_TIMEZONE` | `UTC`; timezone for daily/hourly buckets, e.g., `Europe/Paris` (must match existing DB) |
| `CONNECT_TIMEOUT_MS` | `10000`; includes DNS and TCP/TLS connection setup |
| `IDLE_TIMEOUT_MS` | `600000`; upstream idle timeout, not a total generation deadline |

Inside the container, the server listens on `0.0.0.0`. `BIND_IP` only controls the host publish address in Compose: use `127.0.0.1` for local access or your host's LAN IP for LAN clients.

## Usage Tracking

Tracking begins when enabled and does not backfill prior history. Each key can be assigned an independent display label:

```dotenv
BRIDGE_API_KEY_NAME=selfuse
BRIDGE_API_KEY_1_NAME=xbw
BRIDGE_API_KEY_2_NAME=ssy
USAGE_DB=data/usage.sqlite
USAGE_TIMEZONE=Europe/Paris
```

Clients can query their own statistics using their Bearer key:

| Request | Scope |
| --- | --- |
| `GET /v1/usage` | All-time totals |
| `GET /v1/usage?date=2026-11-24` | Specific date in `USAGE_TIMEZONE` |
| `GET /v1/usage?month=2026-11` | Specific month |
| `GET /v1/usage?hour=2026-11-24T16` | Specific local hour (`16:00–17:00`) in `USAGE_TIMEZONE` |

`totals`, `daily`, `models`, and `routes` each include a `token_breakdown` object:

| Breakdown Field | Display | Meaning |
| --- | --- | --- |
| `token_breakdown.input_tokens` | Input | Upstream prompt tokens minus cached hits |
| `token_breakdown.cached_input_tokens` | Cached | Upstream reported cached input tokens |
| `token_breakdown.output_tokens` | Output | Output plus reasoning tokens, without double-counting already-included thoughts |

Raw `input_tokens`, `output_tokens`, `total_tokens`, `cached_input_tokens`, and `reasoning_output_tokens` remain available for upstream reconciliation; `output_tokens_with_reasoning` holds output merged with reasoning. Because Gemini may report thoughts separately while other models include them in `completion_tokens`, queries compare `total_tokens - input_tokens - output_tokens` against reported `reasoning_tokens` and never invent unrelated differences as output. See [Google usage fields](https://docs.cloud.google.com/gemini-enterprise-agent-platform/reference/rest/v1/GenerateContentResponse). Historical rows automatically follow the same calculation without rebuilding the database. Standalone searches attribute tokens to the effective `SEARCH_MODEL`.

Request, success/failure/interrupted, upstream attempt, and usage-report counts are also tracked.

Only authenticated generation, search, and embedding routes are counted. `/healthz`, `/v1/models`, `/v1/codex/models`, `/v1/usage`, and unauthenticated 401 failures are excluded. Local rejections such as 403 count as failed requests with zero upstream attempts. HTTP 200 streams that hit a detected fault or client cancellation also count as failures. Any usage already received before a later failure (such as missing search grounding) is still accumulated. Vertex embeddings use `statistics.token_count` (see [Embeddings API](#embeddings-api) for AI Studio), with zero cached and output tokens; batched requests count as one request and one upstream call while summing item tokens and retaining completed items on failure/cancellation.

Token counts rely solely on upstream `usage` reports and are never estimated from character lengths. Upstream requests without reported usage appear in `requests_without_usage`. Raw `/v1/chat/completions` streaming clients must send `stream_options.include_usage=true` to receive upstream usage; raw response inspection enforces memory bounds (4 MiB per JSON/SSE event, 64 MiB decoded total), skipping metering while still relaying bytes verbatim when exceeded or using unsupported encodings. `/v1/responses` automatically requests streaming usage.

Administrators can inspect all current keys on the server without exposing an admin HTTP route:

```bash
docker compose exec gcp-llm-bridge node src/usage-cli.mjs
docker compose exec gcp-llm-bridge node src/usage-cli.mjs --month 2026-11
docker compose exec gcp-llm-bridge node src/usage-cli.mjs --date 2026-11-24
docker compose exec gcp-llm-bridge node src/usage-cli.mjs --hour 2026-11-24T16
docker compose exec gcp-llm-bridge node src/usage-cli.mjs --json
```

By default, the CLI prints a three-column table (`Input`, `Cached`, `Output`) per key; `--json` outputs raw fields, three-way breakdowns, and per-day/model/route/hour details. When running directly from source, run `node --env-file=.env src/usage-cli.mjs`. Queries do not increment usage counters.

Hourly buckets start recording from `hourly_coverage.started_at` and cannot be reconstructed from prior daily rows. Querying an hour before activation sets `hourly_coverage.complete` to `false` and displays an incomplete-history notice in CLI output. Daily/monthly/all-time summaries continue to include all legacy data, with `hourly_legacy_requests` showing pre-hourly request counts.

Each request is attributed to the local hour at completion time, writing daily and hourly tables atomically in one transaction. JSON `hourly` entries provide UTC start `hour`, offset-aware `local_hour`, and all counters. Across DST fall-back repeated hours, `2026-10-25T02` aggregates both hours while `2026-10-25T02+02:00` and `2026-10-25T02+01:00` query each hour separately (URL-encode `+` as `%2B`). Only one of `date`, `month`, or `hour` may be supplied per query.

### Query Tokens and Estimated Costs by Key and Model

Run from the project root on the host (no extra Python dependencies or container restart required):

```bash
python3 -B script/query_usage_cost.py
python3 -B script/query_usage_cost.py --month 2026-11
python3 -B script/query_usage_cost.py --date 2026-11-24 --key selfuse
python3 -B script/query_usage_cost.py --hour 2026-11-24T16 --key selfuse
python3 -B script/query_usage_cost.py --model google/gemini-4-hydrogen --nonzero
python3 -B script/query_usage_cost.py --json
```

The script queries the database via a read-only transaction inside the running container (`gcp-llm-bridge` by default; override with `--container NAME` or `BRIDGE_CONTAINER`). Host Docker access is required. Queries send no model requests and incur no usage.

Each row displays key, model, input/cached/output tokens, per-part costs, and total cost, plus per-key and grand totals. Zero-usage models in current allowlists and historical models appear by default; `--nonzero` hides zero-token rows without changing totals. `--key` matches display labels or env variable names. JSON monetary values are exact decimal strings. `--hour` uses the database timezone and accepts an optional UTC offset.

Cost formula: `(input * input_rate + cache_hit * cache_hit_rate + output * output_rate) / 1,000,000`. The bundled rate card [gcp-global-standard.json](../../config/pricing/gcp-global-standard.json) captures GCP Global Standard USD pricing verified on 2026-11-24 for Neon, Hydrogen, Carbon, Argon, DeepSeek v4.1 Flash, and GLM 5.2 (including scheduled 2026-12-01 Carbon/Argon rate changes and source URLs). Rates are matched per database day and summed. Promotional pricing reflects published rates; actual discounts depend on your billing account.

Override rates with `--prices /path/to/prices.json` (rates are never fetched automatically). In pricing files, `from` is inclusive, `until` is exclusive, intervals per model cannot overlap, and `input`/`cache_hit`/`output` specify USD per million tokens. Unknown models or dates display as unpriced (`estimated_cost_usd: null` in JSON while retaining `known_cost_usd`) rather than treating unknown costs as zero. Requests without reported usage are noted separately; estimates exclude taxes, search/tool surcharges, cache write/storage fees, and account-specific credits, and do not constitute an invoice.

Data persists by default in the `bridge-usage` Docker volume across restarts and container recreations; do not run `down -v` or delete that volume. To store data directly in a host directory, set `USAGE_DATA_DIR=/path/to/data` in `.env` (container user `node` uses UID/GID `1000:1000`; `700` permissions are recommended). The database stores only stable key digests and aggregate counters—never raw secrets, prompts, or responses. Swapping key variable names or display labels preserves key history, while rotating to a new key starts fresh. Statistics reflect observed Bridge reports rather than official Google billing.

## Dedicated Search Model

You can separate the chat model from the standalone search model by setting in `.env`:

```dotenv
SEARCH_MODEL=google/gemini-4-hydrogen
```

This overrides the upstream model only for `/v1/alpha/search`. Clients can chat with DeepSeek while Hydrogen executes web searches and returns grounded results to Codex. Both the requested model and effective search model must be in the key's allowlist, or Bridge returns HTTP 403 before calling Google. Ordinary `/v1/responses` and `/v1/chat/completions` requests (including inline search tools) are unaffected.

When `SEARCH_MODEL` is unset, standalone search uses the request's model; empty or invalid model IDs fail startup. Logs record the requested model in `model` and the overridden model in `search_model`. Recreate the container after changes.

## Custom Port

Change `PORT` in `.env`, for example from `4000` to `5000`:

```dotenv
PORT=5000
```

Recreate the container to apply:

```bash
docker compose up -d --force-recreate
```

Compose updates both host and container ports to `5000` without editing `compose.yaml`. Update health checks to `http://BRIDGE_HOST:5000/healthz`:

- **Direct CC Switch**: set Request URL to `http://BRIDGE_HOST:5000/v1/chat/completions`.
- **Responses clients**: set base URL to `http://BRIDGE_HOST:5000/v1` (full endpoint `/v1/responses`).
- **Behind Nginx**: update `proxy_pass` port to `5000`, then install, test, and reload Nginx per [Nginx Domain Setup](operations.md#nginx-domain-setup); client HTTPS domain URLs remain unchanged.

## Upstream URLs

Bridge constructs Google HTTPS URLs automatically. Vertex chat uses `https://aiplatform.googleapis.com/v1/projects/<project-id>/locations/global/endpoints/openapi/chat/completions`; embeddings use the endpoints described under [Embeddings API](#embeddings-api).

Legacy `GOOGLE_API_KEY` + `UPSTREAM_URL` pairs still work as Vertex upstream 1. When migrating, rename the key to `GOOGLE_API_KEY_1`, copy the project ID into `GOOGLE_PROJECT_ID_1`, set `GOOGLE_API_TYPE_1=vertex`, and remove `UPSTREAM_URL`. Mixing legacy and numbered upstream 1 settings fails startup.

## Model Catalog

[docs/models.txt](../models.txt) and `.env.example` provide sample model lists. The active display list comes from `AVAILABLE_MODELS` in `.env` (comma-separated), for example:

```dotenv
AVAILABLE_MODELS=google/gemini-4-argon,google/gemini-3.8-flash
```

Editing `docs/models.txt` does not automatically alter the running configuration.

`GET /v1/models` builds an OpenAI models list from `AVAILABLE_MODELS` with `owned_by` set to the publisher prefix. Note that `/v1/models`:

- Does not query Google permissions live.
- Does not restrict request bodies by itself; per-key `_MODELS` allowlists enforce restrictions at request time.

`GET /v1/codex/models` returns the Codex capability catalog filtered by `AVAILABLE_MODELS` (and key allowlists), providing definitions for Argon, Hydrogen, Carbon, DeepSeek v4.1 Flash, GLM 5.2, and Gemini 4 Neon. It differs in format and purpose from `/v1/models`; see [config.toml.example](../../config/codex/config.toml.example).

Compose reads `CODEX_MODELS_FILE` from `.env` and bind-mounts it read-only to `/app/config/codex/models.json` inside the container:

```dotenv
CODEX_MODELS_FILE=./config/codex/models.json
```

Restart Bridge after editing the JSON content, or recreate the container if changing the file path. Direct `npm start` reads `config/codex/models.json` from the project root (`CODEX_MODELS_FILE` is Compose-only).

## Applying Changes

After editing `.env`, recreate the container—a plain `restart` does not reload environment variables:

```bash
docker compose up -d --force-recreate
```

Update your clients as well if you modified any Bridge API key.
