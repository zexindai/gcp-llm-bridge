# Deployment, OAuth Pairing & Operations

English | [简体中文](../zh-CN/operations.md)

## 1. Dual-Container Architecture

| Service | Image | Privileges & Mounts |
| --- | --- | --- |
| `auth` | `gcr.io/distroless/static-debian12:nonroot` (no shell, UID `10001`) | `auth.env`, `auth-credentials`, `auth-app-socket`, `auth-admin-socket`, `config.json:ro`, `logging: driver: none`, no TCP ports |
| `gateway` | `node:24.22.3-bookworm-slim` (UID `1000`, `group_add: [10001]`) | `.env`, `bridge-usage`, `auth-app-socket:ro`, `config.json:ro`, `codex/models.json:ro`, `pricing:ro` |
| `authorize` (`--profile authorize`) | Same `auth` image | `network_mode: host`, `tmpfs /run/llm-bridge-auth-op`, `auth-credentials`, `config.json:ro` (no `auth.env`) |
| `manager` (`--profile manager`) | Same `auth` image | `auth-credentials`, `auth-admin-socket`, `config.json:ro` (no `auth.env`) |

Both `auth` and `gateway` run with `read_only: true`, `cap_drop: [ALL]`, and `no-new-privileges:true`, and set dynamic explicit container names (`container_name: "${COMPOSE_PROJECT_NAME:-llm-bridge}-auth"` / `"-gateway"`), keeping default names clean (`llm-bridge-auth`, `llm-bridge-gateway`) while preventing collisions on `-p` isolated runs.

## 2. Deployment & Lifecycle Commands

```bash
# Start with prebuilt GHCR images (compose.yaml)
docker compose up -d

# Or build locally from source (compose.build.yaml)
docker compose -f compose.build.yaml up -d --build

# Recreate containers after editing .env, auth.env, or config.json
# (Bind-mounted config/pricing/*.json changes take effect immediately on usage-cli.mjs --cost without recreating)
docker compose up -d --force-recreate

# Check health, status, and sanitized gateway logs
docker compose ps
docker compose logs --tail=50 gateway
curl --fail http://127.0.0.1:4000/healthz

# Policy & cost CLIs (while running)
docker compose exec -T gateway node src/policy-cli.mjs
docker compose exec -T gateway node src/usage-cli.mjs --cost
```

Inside the container `gateway` listens on `0.0.0.0:${PORT:-4000}`; Compose `BIND_IP` controls host exposure (`127.0.0.1` by default). Docker Compose `format: raw` skips leading `#` comment lines in `.env` and `auth.env`. Do not pass `-v` to `docker compose down` in production or named volumes (`bridge-usage`, `auth-credentials`) will be removed.

## 3. OAuth Pairing & Credential Lifecycle (`auth`)

To pair a ChatGPT subscription slot (`chatgpt-personal`) over an on-demand LAN HTTPS portal:

1. **Terminal 1** — Start `authorize` bound to your host's RFC1918 LAN IP (default port `18769`; add `--reauthorize` only to refresh the exact same account's registration):

   ```bash
   docker compose --profile authorize run --rm --name llm-bridge-authorize authorize \
     --slot chatgpt-personal --ip 192.168.1.10
   ```

   Wait for `{"authorize":"waiting","url":"https://192.168.1.10:18769/..."}` on stdout and open it in a browser on the same `/24` LAN. Click **Start pairing** in the browser to display the 16-hex pairing code.

2. **Terminal 2** — Inspect the ephemeral leaf certificate SHA-256 fingerprint via the private operator socket (`SO_PEERCRED`), verify it matches your browser warning screen, and approve the exact 16-hex label:

   ```bash
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth authorize-status
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth approve <PUBLIC_LABEL>
   ```

3. Complete OpenAI sign-in in the browser. Terminal 1 exits automatically once tokens are atomically written (`fsync` + `0600`) to `auth-credentials`.

### Live & Offline Slot Management (`--profile manager`)

When `auth` is running, use `--via-admin` (calls `admin.sock` over `SO_PEERCRED`):

```bash
docker compose --profile manager run --rm -T manager status --slot chatgpt-personal --via-admin
docker compose --profile manager run --rm -T manager refresh --slot chatgpt-personal --via-admin
docker compose --profile manager run --rm -T manager revoke --slot chatgpt-personal --via-admin
```

Offline commands (or read-only model/probe checks; pick `<MODEL_SLUG>` from `models` output):

```bash
docker compose --profile manager run --rm -T manager models --slot chatgpt-personal
docker compose --profile manager run --rm -T manager probe --slot chatgpt-personal <MODEL_SLUG>
```

## 4. Nginx Domain Setup

1. Copy [llm-bridge.conf.example](../../config/nginx/llm-bridge.conf.example) to `/etc/nginx/conf.d/llm-bridge.conf`.
2. Replace `api.example.com`, TLS certificate paths, and backend IP/port (`127.0.0.1:4000` or your `BIND_IP:PORT`).
3. Keep `proxy_buffering off`, `proxy_request_buffering off`, `proxy_http_version 1.1`, `Connection ""`, and 600s timeouts so SSE streams flow immediately without buffering.
4. Validate and reload:

```bash
sudo nginx -t && sudo systemctl reload nginx
```

## 5. Logging & Runtime Diagnostics

- `auth` sets `logging: driver: none` so upstream credentials and OAuth tokens are never written to Docker log drivers.
- `gateway` logs only sanitized JSON metadata (`request_id`, `route`, `model`, `client_id`, `upstream`, `upstream_request_id`, `fallback_*`, `status`, cumulative `timings_ms`, and fixed fault codes)—never prompts, replies, or keys.
- To enable bounded reasoning-header diagnostics on `gateway` for 10 minutes without restart, send `SIGUSR2`:
  ```bash
  docker compose kill -s SIGUSR2 gateway
  ```
