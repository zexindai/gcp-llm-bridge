# CC Switch Setup

English | [简体中文](../zh-CN/cc-switch.md)

Below are the two ways to connect Codex to Bridge through CC Switch. The Chat Completions route works via CC Switch's router/aggregator mode; the native Responses route works in direct, router, or aggregator mode.

Bridge provides both Chat Completions and Responses endpoints. Clients can also connect directly to Responses without CC Switch—see [Direct Codex / Codex CLI Setup](codex_config.md).

## Client Configuration (Completions)

In CC Switch's Codex page, add a custom provider and select `Chat Completions` under advanced settings.

Replace `BRIDGE_HOST` with the Bridge host address reachable by your client, matching `PORT` in `.env`.

In this mode, CC Switch converts Codex's Responses requests to Chat Completions and sends them to Bridge for raw passthrough.

| CC Switch Field | Setting |
| --- | --- |
| Name | `GCP LLM Bridge` (or any label you prefer) |
| API Key | Server `.env` `BRIDGE_API_KEY` (not the Google key) |
| API Request URL | `http://BRIDGE_HOST:4000/v1/chat/completions` |
| Actual Request Model | e.g., `google/gemini-4-argon` |
| Menu Display Name | Any display name, e.g., `Gemini 4 Argon` |
| Upstream Format | `OpenAI Chat Completions` (protocol conversion enabled) |
| Full URL | Enabled |
| Supports Reasoning Effort | Enable when the model supports reasoning effort |
| Supports Thinking Mode | Configure per upstream model capability (recommended: enabled) |

Replace `BRIDGE_HOST` or the example domain with your reachable Bridge address, and keep the port synchronized if you changed `4000` (see [Custom Port](configuration.md#custom-port)).

Always enter the server's `BRIDGE_API_KEY`; CC Switch populates the corresponding authorization configuration automatically.

The Bridge key must match exactly—missing or wrong keys return local HTTP 401. Sync clients whenever you rotate keys and recreate the container.

When using an HTTPS domain, configure the Nginx reverse proxy first per [Deployment & Operations](operations.md), then set the full request URL to `https://api.example.com/v1/chat/completions` with your own domain and `BRIDGE_API_KEY`.

## Client Configuration (Responses)

In CC Switch's Codex page, add a custom provider and select `Responses (native)` under advanced settings.

In this mode, Bridge handles protocol conversion with Google Cloud directly so CC Switch does not rewrite request payloads.

| CC Switch Field | Setting |
| --- | --- |
| Name | `GCP LLM Bridge` (or any label you prefer) |
| API Key | Server `.env` `BRIDGE_API_KEY` (not the Google key) |
| API Request URL | `http://BRIDGE_HOST:4000/v1` |
| Actual Request Model | e.g., `google/gemini-4-argon` |
| Menu Display Name | Any display name, e.g., `Gemini 4 Argon` |
| Upstream Format | `Responses (native)` |
| Keep official Fast tier | Disabled |
| Full URL | Disabled |

Replace `BRIDGE_HOST` or the example domain with your reachable Bridge address, and keep the port synchronized if you changed `4000` (see [Custom Port](configuration.md#custom-port)).

Always enter the server's `BRIDGE_API_KEY`; CC Switch populates the corresponding authorization configuration automatically.

Here, the URL ends with `/v1` because the client appends `/responses`. If you use the full URL `http://BRIDGE_HOST:4000/v1/responses` in router or aggregator mode, enable `Full URL` as well—do not mix the two patterns.

When adding models manually, use upstream IDs such as `google/gemini-4-argon` or `google/gemini-4-hydrogen`.

## Verification Order

1. Verify that the client can reach Bridge's `/healthz`.
2. Save and activate the provider configuration.
3. Restart Codex.
4. Test short text and streaming first, then read-only tools (such as reading project files), and finally live web search with citations if enabled.
5. After modifying `AVAILABLE_MODELS` on the server, re-run `Fetch Models` and save. The returned list comes from server configuration rather than live Google permissions.

The Chat Completions route forwards `model`, `reasoning_effort`, messages, and tools verbatim; the Responses route translates requests, responses, and SSE events while preserving the client-supplied model ID.

## Troubleshooting

- **Connection failed**: verify Bridge is running, `BIND_IP` allows client access, and ports/reverse proxy settings match.
- **Bridge returns 401**: verify the client key matches `BRIDGE_API_KEY` on the server.
- **404 / 405 errors**: check that the URL, Upstream Format, and `Full URL` toggle align, and confirm CC Switch's local router is running if using router/aggregator mode.
- **Model list outdated**: recreate the Bridge container after updating `AVAILABLE_MODELS`, then fetch models again and save.
- **Reasoning effort ignored**: check the model capability toggles and upstream parameter support.
- **`GCP search supports live web access only`**: switch Codex web search from cached to Live.
