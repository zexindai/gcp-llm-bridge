# GCP LLM Bridge for Codex

English | [简体中文](README.zh-CN.md)

A lightweight Node.js 24 authentication and protocol bridge for Google Cloud Agent Platform (formerly Vertex AI) and AI Studio.
Provides raw Chat Completions passthrough (for CC Switch) and an OpenAI Responses API compatibility endpoint (for direct Codex / Codex CLI configuration).
Supports three routing topologies:
```text
Codex → Bridge /v1/responses (protocol translation & auth bridging) → Google Cloud
Codex → CC Switch (protocol translation) → Bridge /v1/chat/completions (auth bridging) → Google Cloud
Codex → CC Switch (aggregated relay) → Bridge /v1/responses (protocol translation & auth bridging) → Google Cloud
```

CC Switch's Codex Chat Completions route sends credentials via `Authorization: Bearer <API Key>`, whereas static Google API keys used here must be sent in `x-goog-api-key`. Because CC Switch treats those authorization headers as protected fields that custom headers cannot override, the bridge handles credential adaptation server-side.

The bridge authenticates each client's `BRIDGE_API_KEY`, strips client credentials, injects the assigned upstream's `GOOGLE_API_KEY_<n>` into `x-goog-api-key`, and relays requests to Google. `/v1/chat/completions` forwards request bytes verbatim, while `/v1/responses` translates requests, responses, and SSE events inside the bridge. When using CC Switch's Chat Completions route, CC Switch continues to handle protocol conversion.

## Quick Start

Requires Docker Compose 2.30.0 or newer. See [Deployment & Operations](docs/en/operations.md#using-prebuilt-images) for prebuilt image setup.

On Windows, use Docker Desktop with the WSL 2 engine and Linux containers mode.

1. Copy `.env.example` to `.env` and set permissions to `600`. Fill in `GOOGLE_PROJECT_ID_1`, `GOOGLE_API_KEY_1`, and an independent `BRIDGE_API_KEY` following the default Vertex example. The bridge constructs upstream URLs automatically. Ports bind to loopback by default; set `BIND_IP` to your host's LAN IP if LAN clients need access.
2. Pull the image and start the service:

   ```bash
   docker compose up -d
   ```

3. Verify the health endpoint (replace `127.0.0.1` if you changed `BIND_IP`):

   ```bash
   curl --fail http://127.0.0.1:4000/healthz
   ```

4. Configure your client using [Direct Codex / Codex CLI Setup](docs/en/codex_config.md) or [CC Switch Setup](docs/en/cc-switch.md).
5. Optionally configure an [Nginx reverse proxy](docs/en/operations.md#nginx-domain-setup).

By default, `compose.yaml` pulls `ghcr.io/zexindai/gcp-llm-bridge:latest`; set `BRIDGE_IMAGE` in `.env` to pin a release tag or another image. To build locally from source, see [Local Build](docs/en/operations.md#local-build).

## Endpoints & Keys

| Endpoint | Auth | Behavior |
| --- | --- | --- |
| `GET /healthz` | None | Local health check |
| `GET /v1/models` | Bridge Bearer Key | Returns the configured model list |
| `GET /v1/usage` | Bridge Bearer Key | Returns per-key request counts, token breakdown, and daily / model / route stats |
| `GET /v1/codex/models` | Bridge Bearer Key | Returns the configured Codex capability catalog (6 models, filtered by key policy) for `model_catalog_url` |
| `POST /v1/chat/completions` | Bridge Bearer Key | Relays to the configured Google upstream |
| `POST /v1/responses` | Bridge Bearer Key | Translates to Chat Completions and returns Responses JSON or SSE |
| `POST /v1/alpha/search` | Bridge Bearer Key | Codex standalone web search via GCP Google Search, returning summary and sources |
| `POST /v1/embeddings` | Bridge Bearer Key | OpenAI-compatible text embeddings (batched, dimensions, Base64); `/v1/embedding` alias supported |

- Clients authenticate with a server-configured Bridge key (at least 24 characters). Both legacy `BRIDGE_API_KEY` and numbered keys (`BRIDGE_API_KEY_1`, `BRIDGE_API_KEY_2`, ...) are supported; see [Multi-Key Configuration](docs/en/configuration.md#one-client-key-per-line).
- Per-key model allowlists can be enforced via `BRIDGE_API_KEY_1_MODELS`, etc.; unauthorized requests are rejected locally with HTTP 403 and model catalogs are filtered per key; see [Per-Key Model Restrictions](docs/en/configuration.md#restrict-models-per-key).
- Each key can query its own usage via `/v1/usage`; SQLite counters are persisted by default in a Docker named volume (or bound to a host directory via `USAGE_DATA_DIR`), and server-side summaries cover all keys; see [Usage Tracking](docs/en/configuration.md#usage-tracking).
- On the host, run `python3 -B script/query_usage_cost.py` to inspect three-way token breakdowns (input, cached input, output) and estimated costs by key and model, with `--date`, `--month`, `--hour 2026-11-24T16`, and `--json` support.
- Clients default to upstream 1. You can [assign Google upstreams per Bridge key](docs/en/configuration.md#assign-google-upstreams-per-bridge-key) to route clients to specific Vertex projects or AI Studio keys. Google keys are server-only and must differ from every Bridge key.
- AI Studio keys (`GOOGLE_API_TYPE_<n>=ai-studio`, no project ID required) are supported in two ways: as a [fallback upstream for Vertex chat and standalone search](docs/en/configuration.md#configure-ai-studio-fallback-for-vertex-chat) (`_FALLBACK_UPSTREAM`, retrying once on HTTP 401/403/429 before output starts for `gemini-4-hydrogen`, `gemini-4-neon`, `gemini-4-carbon`, and standalone search), or as the [primary/fallback upstream for embedding clients](docs/en/configuration.md#assign-ai-studio-upstreams-for-embedding-clients) (exposing `google/gemini-embedding-001` and `google/gemini-embedding-2` only, not as a primary chat/responses/search upstream; Vertex retains the two Text Embedding models; see [Embeddings API](docs/en/configuration.md#embeddings-api)).
- `/v1/responses` supports text, images, function tools, `apply_patch`, reasoning text, and streaming SSE events using stateless full-history replay; single-request `usage.output_tokens` on `/v1/responses` (including streaming) and `/v1/alpha/search` merges separately reported reasoning tokens to align with OpenAI Responses semantics and `/v1/usage` totals; see [Direct Codex Setup](docs/en/codex_config.md).

## Model Catalog

The sample catalog lists the following 20 models; actual availability depends on your Google Cloud project permissions and upstream support:

```text
google/gemini-4-argon
google/gemini-4-hydrogen
google/gemini-4-carbon
google/gemini-4-neon
google/gemini-3.8-flash
google/gemini-3.7-flash
google/gemini-3.6-flash
google/gemini-3.5-flash
google/gemini-3.5-flash-lite
google/gemini-3.1-pro-preview
google/gemini-3.1-pro-preview-customtools
google/gemini-3.1-flash-lite
google/gemini-3-flash-preview
google/gemini-2.5-flash
xai/grok-4.20-reasoning
xai/grok-4.20-non-reasoning
deepseek-ai/deepseek-v4.1-flash-1017-maas
zai-org/glm-5.2-maas
openai/gpt-oss-120b-maas
google/gemma-4-26b-a4b-it-maas
```

## Documentation

- [Configuration](docs/en/configuration.md) · [Operations & Nginx](docs/en/operations.md) · [CC Switch](docs/en/cc-switch.md) · [Codex / Codex CLI](docs/en/codex_config.md) · [中文文档](README.zh-CN.md)

## License

[MIT](LICENSE)
