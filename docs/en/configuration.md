# Configuration & Routing Policy

English | [简体中文](../zh-CN/configuration.md)

LLM Bridge splits secrets by container while unifying topology metadata in **3 root private configuration files** (plus 2 static repository catalogs under `config/`):

| File | Purpose | Container Access | Permissions & Git |
| --- | --- | --- | --- |
| `.env` | Host Compose interpolation (`BIND_IP`, `PORT`, `USAGE_DATA_DIR`), gateway runtime settings, downstream `CLIENT_KEY_*` secrets | Host Compose & **`gateway` only** | `0600`, gitignored (`!.env.example`) |
| `auth.env` | Upstream `UPSTREAM_*` static API keys | **`auth` only** | `0600`, gitignored (`!auth.env.example`) |
| `config.json` | Upstream slots (`upstreams`) + client routing policies (`clients`), zero secrets | `gateway` & `auth` (`:ro`) | Example in `config.example.json` |
| `config/codex/models.json` | Codex capability catalog for `GET /v1/codex/models` | `gateway` (`:ro`) | Tracked in repo |
| `config/pricing/*.json` | Manually verified USD pricing snapshots (`gcp-global-standard.json`, `google-ai-studio-paid.json`) | `gateway` (`:ro`) | Tracked in repo |

## 1. Environment Files

### `.env`

```bash
cp .env.example .env && chmod 600 .env
```

- `PORT` (`4000`), `BIND_IP` (`127.0.0.1`), & `USAGE_DATA_DIR` (`bridge-usage` named volume or host path): Compose host interpolation and port/volume bindings. Inside the container `gateway` always binds `LISTEN_HOST=0.0.0.0`, uses `/run/llm-bridge-auth/app.sock`, `/app/config.json`, `/app/config/codex/models.json`, `/app/config/pricing`, and `/app/data/usage.sqlite` (configured in `compose*.yaml` — never override with `/app/...` paths in `.env`).
- `USAGE_TIMEZONE` (`UTC`), `CONNECT_TIMEOUT_MS` (`10000`), `IDLE_TIMEOUT_MS` (`600000`).
- `CLIENT_KEY_*`: downstream client Bearer keys. Each must be at least 24 characters, distinct, non-placeholder, and a valid HTTP header value. **Never place upstream API keys in `.env`.**

### `auth.env`

```bash
cp auth.env.example auth.env && chmod 600 auth.env
```

- Stores only static upstream secrets referenced by `config.json`'s `upstreams.<slot>.auth.secret_env` (e.g. `UPSTREAM_GOOGLE_AI_PLATFORM_KEY`, `UPSTREAM_GOOGLE_AI_STUDIO_KEY_1`, `UPSTREAM_GOOGLE_AI_STUDIO_KEY_2`). Leading `#` comment lines (such as GCP project numbers for AI Studio keys) are ignored by Docker Compose `format: raw`.
- OAuth `access_token`, `refresh_token`, `id_token`, and `nonce` live exclusively in the `auth-credentials` volume under `slots/<slot>/session.json` (`0700` dir / `0600` file).

## 2. Declarative Topology (`config.json`)

`config.json` rejects duplicate JSON keys and unknown fields at every nesting level (Fail-Fast startup):

- **`upstreams`** section (read by both `auth` and `gateway`):
  - `ai-platform` (`vendor: "google"`, `auth.type: "api_key"`): requires GCP `project_id` and `embedding_location` (default `us-central1`).
  - `ai-studio` (`vendor: "google"`, `auth.type: "api_key"`): uses Gemini Developer API endpoints without `project_id`.
  - `siwc-responses` (`vendor: "openai"`, `auth.type: "oauth"`, `provider: "openai-siwc"`): supports `max_concurrency` (`1..16`), `max_body_bytes`, `max_text_chars`.
  - `visibility`: `"shared"` or `"personal"`.
  - `billing`: `{ "mode": "payg" | "subscription" | "free", "pricing"?: "<profile>" }`. `pricing` is allowed only when `mode === "payg"` and loads `config/pricing/<profile>.json`.

- **`clients`** section (read by `gateway`; ignored by `auth`):
  - Maps each `client_id` (linked to `key_env` in `.env`) to an ordered list of rules using either exact `models` (`publisher/model`) or `model_prefix` (e.g., `"chatgpt/"` with `strip_prefix: true`). Exact `models` match before `model_prefix`.
  - **Personal subscription guard**: Any client with `allow_personal !== true` that references a `visibility: "personal"` upstream (directly or as `fallback`) fails startup immediately.
  - **Fallback rules**: `ai-platform` or `ai-studio` routes may specify a distinct `ai-studio` slot as `fallback` (triggered once before downstream output on HTTP `401`/`403`/`429` for `gemini-4-hydrogen`/`neon`/`carbon`, `gemini-embedding-001`/`2` on AI Studio, or standalone search). `siwc-responses` does not allow `fallback`.
  - **`search_model`**: Optional per-client override for `POST /v1/alpha/search` (must resolve to a Google upstream permitted for that client).

Validate changes offline at any time without reading secrets (add `-f compose.build.yaml` for local builds, or use `docker compose exec -T gateway node src/policy-cli.mjs` when running):

```bash
docker compose run --rm --no-deps --entrypoint node gateway src/policy-cli.mjs
```

## 3. Multi-Protocol Behavior

- **Chat Completions (`POST /v1/chat/completions`)**: Supports `ai-platform` (raw bytes & `gzip`/`deflate`/`br` preserved up to 64 MiB) and `ai-studio`; rejects `siwc-responses` with HTTP `400 unsupported_protocol`.
- **Responses (`POST /v1/responses`)**:
  - For Google upstreams: stateless Responses ↔ Chat Completions translation (custom `apply_patch` tool, AES-256-GCM sealed thought signature bound to client key & call ID, live web search grounding).
  - For `siwc-responses`: native `/v1/responses` streaming/non-streaming passthrough with prefix stripping (`chatgpt/gpt-5.2-codex` -> `gpt-5.2-codex`), explicit `Content-Length`, `X-Upstream-Request-Id` forwarding, and OAuth concurrency/terminal checks enforced in `auth`.
- **Embeddings (`POST /v1/embeddings`, alias `/v1/embedding`)**: Supports `1–32` strings, `dimensions`, and `float`/`base64`. AI Platform routes `google/gemini-embedding-001`, `text-embedding-005`, `text-multilingual-embedding-002` via `:predict`; AI Studio routes `google/gemini-embedding-001` and `google/gemini-embedding-2` via `:countTokens` + `:embedContent`.

## 4. Usage v2, Pricing, and Migration

- **Single hourly bucket table**: `gateway` writes `(client_id, hour_utc, upstream, route, model)` buckets into `usage_buckets` (with `cache_write_input_tokens` reserved). Rotating a client's `CLIENT_KEY_*` keeps full history under `client_id`.
- **Isolated `GET /v1/usage`**: Clients see their own `totals`, `daily`, `hourly`, `models`, and `routes` (`?date=YYYY-MM-DD`, `?month=YYYY-MM`, `?hour=YYYY-MM-DDTHH`) without exposing internal `upstream` slot names.
- **Built-in pricing snapshots (verified `2026-12-14`)**:
  - `config/pricing/gcp-global-standard.json`: Official Google AI Platform Global Standard PAYG rates for `google/gemini-4-neon`, `google/gemini-4-hydrogen`, `google/gemini-4-carbon`, `google/gemini-4-argon` (including scheduled `cache_write` effective `2027-01-12`; `argon` is deprecated `2026-12-15` and redirects to `carbon`), `deepseek-ai/deepseek-v4.1-flash-1017-maas` (`$0.006/1M` cache hit), `zai-org/glm-5.2-maas`, and online text embeddings (`google/gemini-embedding-001`, `google/gemini-embedding-2`). Character-billed legacy `text-embedding-005` and `text-multilingual-embedding-002` (`$0.000025/1K chars` on Vertex AI) are intentionally left unpriced in token-based reports rather than miscalculated.
  - `config/pricing/google-ai-studio-paid.json`: Official Google AI Studio Paid Tier rates for Gemini 4 and Gemini Embedding `001`/`2` (text input). If an AI Studio key runs on Free Tier, set `"billing": { "mode": "free" }` on that upstream slot in `config.json`.
- **Operator Cost CLI (`gateway/src/usage-cli.mjs`)**: Pure Node.js BigInt fixed-point decimal math cleanly separates `payg`, `subscription`, and `free` buckets so subscription traffic never triggers unpriced alerts or pollutes `payg` USD totals:

```bash
docker compose exec -T gateway node src/usage-cli.mjs --cost
docker compose exec -T gateway node src/usage-cli.mjs --cost --month 2026-12 --client selfuse --nonzero
docker compose exec -T gateway node src/usage-cli.mjs --cost --upstream legacy-gcp --json
```

- **Legacy `gcp-llm-bridge` migration (`migrate-usage-cli.mjs`)**: Imports v1 `usage.sqlite` (read-only) before production cutover, writing hourly rows under `upstream = "legacy-gcp"` and pre-hourly daily deltas into read-only `legacy_daily_usage` with full counter reconciliation:

```bash
node gateway/src/migrate-usage-cli.mjs \
  --from /path/to/old-usage.sqlite \
  --to /path/to/new-usage.sqlite \
  --map /path/to/client-map.json \
  --legacy-env /path/to/old.env
```
