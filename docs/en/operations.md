# Deployment & Operations

English | [简体中文](../zh-CN/operations.md)

## 1. Containers

| Service | Base Image | User / Network | Key Mounts |
| --- | --- | --- | --- |
| `auth` | `gcr.io/distroless/static-debian12:nonroot` | UID `10001`, no TCP ports | `auth.env`, `auth-credentials`, `auth-app-socket`, `auth-admin-socket`, `config.json:ro` |
| `gateway` | `node:24.22.3-bookworm-slim` | UID `1000`, host port `${PORT:-4000}` | `.env`, `bridge-usage`, `auth-app-socket:ro`, `config.json:ro`, `codex/models.json:ro`, `pricing:ro` |
| `authorize` (`--profile authorize`) | Same as `auth` | `network_mode: host` | `tmpfs /run/llm-bridge-auth-op`, `auth-credentials`, `config.json:ro` |
| `manager` (`--profile manager`) | Same as `auth` | Default bridge | `auth-credentials`, `auth-admin-socket`, `config.json:ro` |

`auth` exposes no TCP ports and sets `logging: driver: none`. Default container names are `llm-bridge-auth` and `llm-bridge-gateway` (customizable via `COMPOSE_PROJECT_NAME`).

## 2. Deployment & Operations

```bash
# Start with prebuilt GHCR images (compose.yaml)
docker compose up -d

# Or build locally from source (compose.build.yaml)
docker compose -f compose.build.yaml up -d --build

# Recreate containers after editing .env, auth.env, or config.json
# (Edits to config/pricing/*.json take effect immediately on usage-cli.mjs --cost)
docker compose up -d --force-recreate

# Check status, logs, and health
docker compose ps
docker compose logs --tail=50 gateway
curl --fail http://127.0.0.1:4000/healthz

# Policy & cost CLIs (while running)
docker compose exec -T gateway node src/policy-cli.mjs
docker compose exec -T gateway node src/usage-cli.mjs --cost
```

`gateway` binds `0.0.0.0:${PORT:-4000}` inside the container and publishes on `BIND_IP` (`127.0.0.1` by default). Avoid `docker compose down -v` in production so persistent volumes (`bridge-usage`, `auth-credentials`) are preserved.

## 3. OAuth Pairing & Management

To pair a ChatGPT subscription slot (`chatgpt-personal`) over an on-demand LAN HTTPS portal:

1. **Terminal 1** — Start `authorize` bound to your host's RFC1918 LAN IP (default port `18769`; add `--reauthorize` when refreshing the same account's registration):

   ```bash
   docker compose --profile authorize run --rm --name llm-bridge-authorize authorize \
     --slot chatgpt-personal --ip 192.168.1.10
   ```

   Wait for `{"authorize":"waiting","url":"https://192.168.1.10:18769/..."}` on stdout, open the URL in a browser on the same `/24` LAN, and click **Start pairing** to display the 16-hex pairing code.

2. **Terminal 2** — Compare the certificate SHA-256 fingerprint with your browser warning screen before approving the pairing code:

   ```bash
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth authorize-status
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth approve <PUBLIC_LABEL>
   ```

3. Complete OpenAI sign-in in the browser. Terminal 1 exits automatically once the session is saved to `auth-credentials`.

### Slot Management (`--profile manager`)

While `auth` is running, use `--via-admin`:

```bash
docker compose --profile manager run --rm -T manager status --slot chatgpt-personal --via-admin
docker compose --profile manager run --rm -T manager refresh --slot chatgpt-personal --via-admin
docker compose --profile manager run --rm -T manager revoke --slot chatgpt-personal --via-admin
```

Query available models or run a test probe (pick `<MODEL_SLUG>` from `models` output):

```bash
docker compose --profile manager run --rm -T manager models --slot chatgpt-personal
docker compose --profile manager run --rm -T manager probe --slot chatgpt-personal <MODEL_SLUG>
```

## 4. Nginx Setup

1. Copy [llm-bridge.conf.example](../../config/nginx/llm-bridge.conf.example) to `/etc/nginx/conf.d/llm-bridge.conf`.
2. Replace `api.example.com`, TLS certificate paths, and the backend address (`127.0.0.1:4000` or your `BIND_IP:PORT`).
3. Keep `proxy_buffering off`, `proxy_request_buffering off`, `proxy_http_version 1.1`, `Connection ""`, and 600s timeouts so SSE streams flow without buffering.
4. Validate and reload:

```bash
sudo nginx -t && sudo systemctl reload nginx
```

## 5. Logging & Diagnostics

- `auth` (along with `authorize` and `manager`) uses `logging: driver: none`.
- `gateway` logs structured JSON request metadata (`request_id`, `route`, `model`, `client_id`, `upstream`, `upstream_request_id`, `status`, `timings_ms`, etc.) without request or response bodies.
- Sending `SIGUSR2` enables temporary reasoning diagnostics for 10 minutes without restarting:
  ```bash
  docker compose kill -s SIGUSR2 gateway
  ```
