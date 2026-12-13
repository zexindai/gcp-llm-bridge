# Direct Codex / Codex CLI Setup

English | [简体中文](../zh-CN/codex_config.md)

Codex desktop and Codex CLI can connect directly to Bridge via the Responses API without CC Switch. Before starting, deploy Bridge with `/v1/responses` enabled per [Deployment & Operations](operations.md).

## Prepare Configuration Files

Default Codex configuration directories (overridden by `CODEX_HOME` if set):

| OS | Configuration Directory |
| --- | --- |
| Windows | `%USERPROFILE%\.codex\` |
| Linux / macOS | `~/.codex/` |

Place these two repository files into your Codex configuration directory:

- [config.toml.example](../../config/codex/config.toml.example): rename to `config.toml`.
- [models.json](../../config/codex/models.json): keep the filename and place alongside `config.toml`.

If you already have a `config.toml`, back it up first and merge the settings below. Top-level keys belong before the first `[table]` header; update existing keys/tables in place rather than duplicating them, and keep your existing plugin, MCP, and desktop settings.

## Edit config.toml

```toml
model = "google/gemini-4-argon"
model_provider = "gcp_bridge"
model_reasoning_effort = "low"
model_reasoning_summary = "none"
model_catalog_json = "models.json"
web_search = "live"

[features]
standalone_web_search = true

[model_providers.gcp_bridge]
name = "GCP LLM Bridge"
base_url = "https://api.example.com/v1"
experimental_bearer_token = "REPLACE_WITH_BRIDGE_API_KEY"
wire_api = "responses"
requires_openai_auth = false
supports_websockets = false
supports_standalone_web_search = true
stream_idle_timeout_ms = 630000

[model_providers.gcp_bridge.capabilities]
remote_compaction = "unsupported"
external_web_access = true
```

Fields to customize:

| Setting | How to Configure |
| --- | --- |
| `base_url` | Reachable Bridge base URL ending in `/v1`, e.g., `https://api.example.com/v1` or `http://BRIDGE_HOST:4000/v1` (do not append `/responses`) |
| `experimental_bearer_token` | Replace placeholder with `BRIDGE_API_KEY` from server `.env`, keeping quotes (do not enter a Google key) |
| `model` | Default model ID from the table below |
| `model_reasoning_effort` | Default reasoning effort (`low` in example; choose per model support) |
| `model_catalog_json` | Local model capability catalog (`models.json` resolves relative to the directory containing `config.toml`) |

On Windows, single quotes in TOML avoid needing to escape backslashes in absolute paths:

```toml
model_catalog_json = 'C:\Users\YOUR_USER\.codex\models.json'
```

Putting the key directly in `config.toml` requires no extra API key environment variable and leaves your existing subscription `auth.json` untouched. Never share configuration files containing real keys.

## Choose Models

The sample `models.json` includes six models, each configured with a 262,144-token (256K) context window:

| Display Name | Model ID |
| --- | --- |
| Gemini 4 Argon | `google/gemini-4-argon` |
| Gemini 4 Hydrogen | `google/gemini-4-hydrogen` |
| Gemini 4 Carbon | `google/gemini-4-carbon` |
| DeepSeek v4.1 Flash | `deepseek-ai/deepseek-v4.1-flash-1017-maas` |
| GLM 5.2 | `zai-org/glm-5.2-maas` |
| Gemini 4 Neon | `google/gemini-4-neon` |

Update `model` to change the default, or switch models in the desktop model selector or `/model` in CLI after restart. Actual model access and capabilities depend on your Google upstream permissions.

`models.json` is Codex's model capability catalog and cannot be replaced directly with Bridge's `GET /v1/models` response.

## Web Search and Context Compaction

The configuration above enables live web search. Codex calls GCP Google Search via Bridge's `/v1/alpha/search` for keyword search and cited sources; opening web pages, clicking links, find-in-page, screenshots, and strict domain/recency/location filters are not supported.

When chatting with models like DeepSeek, you can set `SEARCH_MODEL=google/gemini-4-hydrogen` in Bridge's `.env` so Hydrogen executes standalone searches and Codex feeds the cited results back to your chat model without changing your default client model. Both the chat model and search model must be allowed for that Bridge key; see [Dedicated Search Model](configuration.md#dedicated-search-model).

To ensure live search is active in Codex, switch web search from cached to Live in the UI or keep:

```toml
web_search = "live"
```

To disable web search completely, set:

```toml
web_search = "disabled"
```

`remote_compaction = "unsupported"` disables calling a remote compact endpoint. Context compaction runs client-side in Codex using ordinary generation requests; `auto_compact_token_limit: null` in `models.json` uses the client's default threshold rather than disabling compaction.

## Launch and Verify

1. Confirm the client can reach `http://BRIDGE_HOST:4000/healthz` (or `https://api.example.com/healthz`) and receives `{"status":"ok"}`.
2. Save `config.toml` and `models.json`.
3. Fully quit and relaunch the Codex desktop app, or exit and restart `codex` CLI. If a shared app-server daemon is running, restart it too (e.g., `codex app-server daemon restart` on CLI 0.169.0).
4. Start a new thread and confirm it uses `GCP LLM Bridge` and the target Gemini model (existing threads may retain their original provider/model).
5. Test short text first, then read-only project file tools and live web search.

After modifying providers or `models.json`, opening a new thread alone may not refresh the model menu—reload both the client and any background app-server daemon.

## Troubleshooting

- **401**: verify `experimental_bearer_token` matches `BRIDGE_API_KEY` on the server.
- **404**: verify your Bridge version exposes `/v1/responses` and `base_url` ends with `/v1`.
- **Still seeing GPT models**: confirm you edited the active Codex home directory, `model_provider = "gcp_bridge"` is set, and both the client and app-server restarted.
- **Model catalog failed to load**: verify `models.json` is in the expected directory, or switch `model_catalog_json` to an absolute path.
- **Search error about unsupported parameters**: use standard keyword search, keep Live search enabled, and disable strict domain/recency/location filters.
- **Tool call failures in old threads after switching keys or models**: start a new thread, as prior encrypted tool state is bound to the original key and model.
