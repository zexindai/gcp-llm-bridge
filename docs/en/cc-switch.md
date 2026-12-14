# CC Switch Setup

English | [简体中文](../zh-CN/cc-switch.md)

CC Switch can connect to `gateway` via either **Chat Completions** (`/v1/chat/completions`, Google models) or **Responses (native)** (`/v1`, both Google and `chatgpt/*` SIWC models).

## 1. OpenAI Chat Completions Mode (Google Models)

Use when CC Switch translates Codex Responses calls into OpenAI Chat Completions:

| CC Switch Field | Setting |
| --- | --- |
| Name | `LLM Bridge` |
| API Key | Client `CLIENT_KEY_*` from `.env` |
| API Request URL | `https://api.example.com/v1/chat/completions` (or `http://BRIDGE_HOST:4000/v1/chat/completions`) |
| Actual Request Model | e.g. `google/gemini-4-hydrogen` (or `google/gemini-4-carbon`) |
| Upstream Format | `OpenAI Chat Completions` |
| Full URL | Enabled |

> Note: `siwc-responses` upstreams (`chatgpt/*`) do not support `/v1/chat/completions` and return HTTP `400 unsupported_protocol`; use Responses (native) mode below for ChatGPT OAuth slots.

## 2. Responses (native) Mode (Google & ChatGPT OAuth)

Use when CC Switch forwards Responses payloads natively to `gateway`:

| CC Switch Field | Setting |
| --- | --- |
| Name | `LLM Bridge` |
| API Key | Client `CLIENT_KEY_*` from `.env` |
| API Request URL | `https://api.example.com/v1` (or `http://BRIDGE_HOST:4000/v1`) |
| Actual Request Model | e.g. `google/gemini-4-hydrogen` (or `chatgpt/<slug>` from `GET /v1/models`) |
| Upstream Format | `Responses (native)` |
| Keep official Fast tier | Disabled |
| Full URL | Disabled |

With the URL ending in `/v1`, the client automatically posts to `/v1/responses`. Use exact model IDs permitted in your client's `config.json` (`clients`) rules; unauthorized models return HTTP `403 model_not_allowed` before reaching any upstream.
