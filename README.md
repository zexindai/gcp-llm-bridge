# LLM Bridge

English | [简体中文](README.zh-CN.md)

A self-hosted, zero-third-party-dependency dual-container LLM API bridge and isolated credential daemon for personal and small-group use.

- **`gateway` (Node.js 24, 0 npm dependencies)**: Authenticates downstream client Bearer keys, enforces declarative ternary routing (`(client_id, model) -> (upstream, fallback, upstream_model)`), translates/forwards provider protocols (Google AI Platform & Google AI Studio Chat/Responses/Search/Embeddings + OpenAI SIWC `/v1/responses`), and tracks SQLite Usage v2 (`client_id × upstream × route × model`) with BigInt cost estimation. **Holds zero upstream secrets.**
- **`auth` (Go 1.24 static binary in `distroless/static`, 0 Go dependencies)**: Exclusively holds upstream static API keys (`auth.env`) and private OAuth credentials (`auth-credentials` volume, `0700`/`0600`), serving isolated dual Unix Domain Sockets (`app.sock` for `gateway`, `admin.sock` with `SO_PEERCRED` for CLI management) plus on-demand LAN HTTPS browser pairing (`authorize` profile).

## Quick Start

Requires Docker Compose 2.30.0 or newer. See [Deployment & Operations](docs/en/operations.md) for prebuilt vs local-build workflows and LAN OAuth pairing.

1. Prepare the 3 configuration files in the repository root:

   ```bash
   cp .env.example .env && chmod 600 .env
   cp auth.env.example auth.env && chmod 600 auth.env
   cp config.example.json config.json
   ```

   Edit `.env` (`BIND_IP`, `PORT`, `USAGE_DATA_DIR`, and `CLIENT_KEY_*` >= 24 chars), `auth.env` (Google `UPSTREAM_*` keys), and `config.json` (GCP `project_id`, `upstreams`, and `clients` routes). Never share keys between `.env` and `auth.env`.

2. Validate routing boundaries offline before starting:

   ```bash
   # Use -f compose.build.yaml when running from a local source build
   docker compose run --rm --no-deps --entrypoint node gateway src/policy-cli.mjs
   ```

3. Start the dual-container stack (use `-f compose.build.yaml up -d --build` when building from local source):

   ```bash
   docker compose up -d
   curl --fail http://127.0.0.1:4000/healthz
   ```

4. *(Optional)* Pair a personal ChatGPT OAuth slot (`chatgpt-personal`) on demand via LAN HTTPS + operator socket approval:

   ```bash
   docker compose --profile authorize run --rm --name llm-bridge-authorize authorize \
     --slot chatgpt-personal --ip 192.168.1.10
   # In a second terminal on the host: inspect SHA-256 fingerprint & approve the 16-hex pairing label
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth authorize-status
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth approve <PUBLIC_LABEL>
   ```

5. Configure clients via [Codex / Codex CLI](docs/en/codex_config.md) or [CC Switch](docs/en/cc-switch.md), or put [Nginx](docs/en/operations.md#4-nginx-domain-setup) in front.

## Gateway API Contract

| Endpoint | Auth | Behavior |
| --- | --- | --- |
| `GET /healthz` | None | Local health check (SQLite readability, no upstream calls) |
| `GET /v1/models` | Bearer Client Key | Merges permitted static models and live OAuth models |
| `GET /v1/codex/models` | Bearer Client Key | Filters `config/codex/models.json` by key permissions |
| `GET /v1/usage` | Bearer Client Key | Per-client totals/daily/monthly/hourly stats (hides internal `upstream` names) |
| `POST /v1/chat/completions` | Bearer Client Key | Google Chat Completions passthrough + fallback (rejects `siwc-responses`) |
| `POST /v1/responses` | Bearer Client Key | Google Responses↔Chat translation or OpenAI SIWC native `/v1/responses` passthrough |
| `POST /v1/alpha/search` | Bearer Client Key | Standalone web search via Google (`search_model` override + AI Studio fallback) |
| `POST /v1/embeddings` | Bearer Client Key | OpenAI Embeddings via AI Platform `:predict` or AI Studio `:countTokens`/`:embedContent` (`/v1/embedding` alias) |

- Run operator cost/usage breakdowns directly via pure Node.js inside `gateway`:
  ```bash
  docker compose exec -T gateway node src/usage-cli.mjs --cost
  ```
- See [Usage v2, Pricing, and Migration](docs/en/configuration.md#4-usage-v2-pricing-and-migration) for the built-in pricing snapshots (`gcp-global-standard.json`, `google-ai-studio-paid.json`), `payg` vs `subscription` vs `free` isolation, and one-time legacy `gcp-llm-bridge` migration (`migrate-usage-cli.mjs`).

## Documentation

- [Configuration & Routing Policy](docs/en/configuration.md) · [Operations, OAuth Pairing & Nginx](docs/en/operations.md) · [Codex / Codex CLI](docs/en/codex_config.md) · [CC Switch](docs/en/cc-switch.md) · [简体中文](README.zh-CN.md)

## License

[MIT](LICENSE)
