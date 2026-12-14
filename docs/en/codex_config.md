# Direct Codex / Codex CLI Setup

English | [简体中文](../zh-CN/codex_config.md)

Codex desktop and Codex CLI connect directly to `gateway`'s `/v1/responses` endpoint (both Google models via protocol translation and ChatGPT OAuth `chatgpt/*` models via native SIWC passthrough).

## Prepare Configuration Files

Place these repository files into your Codex home directory (`~/.codex/` on Linux/macOS, `%USERPROFILE%\.codex\` on Windows):

- [config.toml.example](../../config/codex/config.toml.example) → `config.toml`
- [models.json](../../config/codex/models.json) → `models.json`

Merge top-level keys before the first `[table]` header in `config.toml`:

```toml
model = "google/gemini-4-hydrogen"
model_provider = "llm_bridge"
model_reasoning_effort = "low"
model_reasoning_summary = "none"
model_catalog_json = "models.json"
web_search = "live"

[features]
standalone_web_search = true

[model_providers.llm_bridge]
name = "LLM Bridge"
base_url = "https://api.example.com/v1"
experimental_bearer_token = "REPLACE_WITH_CLIENT_KEY"
wire_api = "responses"
requires_openai_auth = false
supports_websockets = false
supports_standalone_web_search = true
stream_idle_timeout_ms = 630000

[model_providers.llm_bridge.capabilities]
remote_compaction = "unsupported"
external_web_access = true
```

Customize `base_url` (`https://your-domain/v1` or `http://BRIDGE_HOST:4000/v1`), `experimental_bearer_token` (your `CLIENT_KEY_*` from `.env` — **never** an upstream key), and `model` (note: `google/gemini-4-argon` is deprecated effective `2026-12-15` and redirects upstream to `google/gemini-4-carbon`; prefer `google/gemini-4-hydrogen`, `google/gemini-4-neon`, or `google/gemini-4-carbon`).

## Search & Multi-Upstream Usage

- When using Google models with `web_search = "live"`, standalone web search calls `POST /v1/alpha/search` (returning grounded results and URLs). Set `search_model` per client in `config.json` (e.g. `"google/gemini-4-hydrogen"`) so chats on DeepSeek/GLM use Hydrogen for search automatically.
- Clients whose `config.json` entry includes `allow_personal: true` and `model_prefix: "chatgpt/"` can also query `chatgpt/<slug>` models on `/v1/responses`; dynamic available slugs appear in `GET /v1/models`.

## Verification

1. Confirm `curl --fail http://BRIDGE_HOST:4000/healthz` returns `{"status":"ok"}`.
2. Restart Codex (and any running `codex app-server` daemon).
3. Test short text, file tools (`apply_patch`), and live search in a fresh thread.

If you switch keys in `config.toml`, start a new conversation thread because AES-256-GCM sealed thought signatures (`encrypted_content`) are bound to the client key.
