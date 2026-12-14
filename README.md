# LLM Bridge

English | [简体中文](README.zh-CN.md)

A self-hosted LLM API gateway and credential service built with Node.js 24 and Go 1.24 using standard libraries only, running as two containers:

- **`gateway` (Node.js 24)**: Authenticates client Bearer keys, routes `(client_id, model)` requests to configured upstreams with optional fallback, translates and forwards Google (AI Platform & AI Studio) and OpenAI ChatGPT OAuth (`/v1/responses`) APIs, and records SQLite usage and cost estimates.
- **`auth` (Go 1.24)**: Holds upstream API keys (`auth.env`) and OAuth sessions (`auth-credentials` volume), serves `gateway` over a Unix socket (`app.sock`), and provides CLI slot management (`admin.sock`) and on-demand LAN HTTPS browser OAuth pairing (`authorize` profile).

## Quick Start

Requires Docker Compose 2.30.0 or newer. See [Deployment & Operations](docs/en/operations.md) for prebuilt vs. local-build workflows and OAuth pairing details.

1. Prepare the 3 configuration files in the repository root:

   ```bash
   cp .env.example .env && chmod 600 .env
   cp auth.env.example auth.env && chmod 600 auth.env
   cp config.example.json config.json
   ```

   Edit `.env` (`BIND_IP`, `PORT`, `USAGE_DATA_DIR`, and `CLIENT_KEY_*` >= 24 chars), `auth.env` (Google `UPSTREAM_*` keys), and `config.json` (GCP `project_id`, `upstreams`, and `clients` routes). Keep client keys in `.env` and upstream keys in `auth.env`.

2. Validate `config.json` before starting:

   ```bash
   # Add -f compose.build.yaml when running from a local source build
   docker compose run --rm --no-deps --entrypoint node gateway src/policy-cli.mjs
   ```

3. Start the containers (use `docker compose -f compose.build.yaml up -d --build` for local builds):

   ```bash
   docker compose up -d
   curl --fail http://127.0.0.1:4000/healthz
   ```

4. *(Optional)* Pair a personal ChatGPT OAuth slot (`chatgpt-personal`) over LAN HTTPS:

   ```bash
   docker compose --profile authorize run --rm --name llm-bridge-authorize authorize \
     --slot chatgpt-personal --ip 192.168.1.10
   # In a second terminal on the host: inspect the certificate SHA-256 fingerprint and approve the pairing code
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth authorize-status
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth approve <PUBLIC_LABEL>
   ```

5. Configure clients via [Codex / Codex CLI](docs/en/codex_config.md) or [CC Switch](docs/en/cc-switch.md), or put [Nginx](docs/en/operations.md#4-nginx-setup) in front.

## API Endpoints

| Endpoint | Type | Auth | Behavior |
| --- | --- | --- | --- |
| `GET /healthz` | Service | None | Local health check (verifies SQLite readability) |
| `GET /v1/models` | OpenAI-compatible | Bearer Client Key | Lists permitted static models and active OAuth models |
| `POST /v1/chat/completions` | OpenAI-compatible | Bearer Client Key | Google Chat Completions passthrough and fallback (`siwc-responses` returns 400) |
| `POST /v1/responses` | OpenAI-compatible | Bearer Client Key | Google Responses↔Chat translation or OpenAI SIWC `/v1/responses` passthrough |
| `POST /v1/embeddings` | OpenAI-compatible | Bearer Client Key | OpenAI Embeddings via AI Platform or AI Studio (alias `/v1/embedding`) |
| `GET /v1/codex/models` | Non-standard (Codex) | Bearer Client Key | Model capability catalog for Codex / Codex CLI, filtered from `config/codex/models.json` |
| `POST /v1/alpha/search` | Non-standard (Codex) | Bearer Client Key | Standalone web search for Codex / Codex CLI via Google (`search_model` override and AI Studio fallback) |
| `GET /v1/usage` | Non-standard (Bridge) | Bearer Client Key | Per-client totals/daily/monthly/hourly usage (omits internal `upstream` names) |

- View usage and cost breakdowns on the host:
  ```bash
  docker compose exec -T gateway node src/usage-cli.mjs --cost
  ```
- See [Usage and Pricing](docs/en/configuration.md#4-usage-and-pricing) for pricing snapshots (`gcp-global-standard.json`, `google-ai-studio-paid.json`), billing modes (`payg`, `subscription`, `free`), and legacy `gcp-llm-bridge` SQLite import (`migrate-usage-cli.mjs`).

## Documentation

- [Configuration & Routing](docs/en/configuration.md) · [Deployment & Operations](docs/en/operations.md) · [Codex / Codex CLI](docs/en/codex_config.md) · [CC Switch](docs/en/cc-switch.md) · [简体中文](README.zh-CN.md)

## License

[MIT](LICENSE)
