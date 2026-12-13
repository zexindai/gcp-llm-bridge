# Deployment & Operations

English | [简体中文](../zh-CN/operations.md)

## Docker

```bash
# Initial deployment or update to a newer image
docker compose up -d

# Check status and recent logs
docker compose ps
docker compose logs --tail=50

# Restart without re-reading .env
docker compose restart

# Recreate after modifying environment variables
docker compose up -d --force-recreate

# Stop and remove the container and Compose network while preserving local files
docker compose down
```

The image is based on `node:24.22.3-bookworm-slim` and runs as a non-root user with a read-only root filesystem, all capabilities dropped, and `no-new-privileges` enabled. Docker logs rotate across 3 files of up to 10 MB each.

Inside the container, the service listens on `0.0.0.0`; the host publish address is controlled by `BIND_IP`. When running `npm start` directly on the host, `BIND_IP` does not restrict the Node.js listening interface.

`restart: unless-stopped` controls automatic container restarts. Whether the Docker daemon itself starts at boot must be configured separately on the host; a manually stopped container will not restart automatically when the host reboots.

## Using Prebuilt Images

By default, `compose.yaml` pulls the image from GHCR with no local build required. First populate `.env` according to [Configuration](configuration.md). The default image is `ghcr.io/zexindai/gcp-llm-bridge:latest`; to pin a specific release, set:

```dotenv
BRIDGE_IMAGE=ghcr.io/zexindai/gcp-llm-bridge:0.3.0
```

Pull and start:

```bash
docker compose up -d
```

The service uses `pull_policy: always`, so every `up` pulls the configured tag. To upgrade, update the image tag in `.env` and run `docker compose up -d`. If publishing your own image, replace `BRIDGE_IMAGE` with your lowercase GHCR image path.

## Local Build

When running from local source or before a prebuilt image tag is published, use `compose.build.yaml`:

```bash
docker compose -f compose.build.yaml up -d --build
```

In local build mode, include `-f compose.build.yaml` on subsequent log, recreate, or stop commands. After changing configuration, run:

```bash
docker compose -f compose.build.yaml up -d --force-recreate
```

## Nginx Domain Setup

`config/nginx/` provides a reusable Nginx configuration template:

- [gcp-llm-bridge.conf.example](../../config/nginx/gcp-llm-bridge.conf.example): reusable template with placeholder domain, TLS certificate paths, and upstream IP.

For initial setup, run `cp config/nginx/gcp-llm-bridge.conf.example gcp-llm-bridge.conf` in the project root and replace `api.example.com`, certificate paths, and upstream IP with your values; if that file already exists, review and update it directly.

In the template, `upstream gcp_bridge_backend` defaults to port `4000`. If you changed the Bridge port to `5000` per [Custom Port](configuration.md#custom-port), update the upstream port to `5000` as well while keeping the external HTTPS port and CC Switch domain URL unchanged. The template defines `log_format` and `upstream`, which must be loaded from Nginx's `http` context; Ubuntu's default `/etc/nginx/conf.d/*.conf` satisfies this.

The template enables HTTPS, HTTP-to-HTTPS redirection, SSE buffering disabled (`proxy_buffering off`), and a 600-second read idle timeout. `Authorization` passes the client-supplied value to Bridge for validation. `proxy_pass` omits any URI suffix so `/v1/...` paths are preserved verbatim.

`keepalive 16` caches up to 16 idle connections to Bridge per Nginx worker without capping active concurrency. The idle cache timeout is 4 seconds to match Node HTTP server's default 5-second keep-alive idle timeout.

Dedicated JSON access logs for HTTPS requests are written to `/var/log/nginx/gcp-bridge-access.log`, recording total duration, Nginx-to-Bridge connect/header/response timings, and the `x-request-id` returned by Bridge. These upstream timings measure Nginx-to-Bridge latency rather than GCP latency directly; use `bridge_request_id` to correlate with Bridge stage logs. The log records `$uri` and omits query parameters, authorization headers, and bodies.

After editing, an administrator can install and validate the file from the project root:

```bash
sudo install -m 644 gcp-llm-bridge.conf /etc/nginx/conf.d/gcp-llm-bridge.conf
sudo nginx -t
```

Once validation succeeds, reload Nginx:

```bash
sudo systemctl reload nginx
```

## Logging and Transport Behavior

Standard logs record the request ID, known route, configured model name (Responses/Search), status code, total duration, fixed fault codes, and bounded invalid parameter paths—never request/response bodies or credentials. Interrupted requests log after cancellation cleanup and retain the original fault reason.

When `SEARCH_MODEL` is set, standalone search logs keep the client's requested model in `model` and record the actual search model in `search_model`.

Authenticated requests also log `key_name` and `key_label` for attribution without logging secret values. Usage counters are written to `/app/data/usage.sqlite`, persisted by default in Compose's `bridge-usage` volume or bind-mounted to a host directory via `USAGE_DATA_DIR`. Runtime write errors emit `usage_write_failed`—check disk space and directory/volume permissions; startup fails immediately if the usage database cannot be initialized so missing metrics never go unnoticed.

Each value in `timings_ms` is cumulative milliseconds since Bridge received the request headers (not per-stage deltas); stages that did not occur are omitted:

| Field | Recorded When |
| --- | --- |
| `request_body` | Client request body finished uploading |
| `upstream_request` | Before opening the upstream request (Responses parsing, validation, and conversion completed) |
| `upstream_connected` | Upstream socket ready (new TCP/TLS handshake or pooled connection reuse) |
| `upstream_sent` | Upstream request written out (does not guarantee GCP acknowledgment) |
| `upstream_headers` | Upstream response headers received |
| `upstream_first_chunk` | First upstream body chunk received |
| `first_text` | First output text parsed by Responses (non-streaming waits for complete body) |

For example, `upstream_request - request_body` shows local Responses preparation overhead, while time to response headers includes network latency and upstream queueing. HTTP 200 streaming responses can still fail mid-stream; inspect `fault`, `interrupted`, and terminal SSE events together.

Diagnostic mode emits per-stage `stage_timing` events correlated by `request_id` so progress can be observed before a request finishes. It is off by default; send `SIGUSR2` to the server process to toggle it on for 10 minutes (auto-expires, reset on restart). Diagnostics also omit bodies and secrets.

`/v1/chat/completions` reads and inspects the request body when a model allowlist or fallback upstream is enabled, forwards raw bytes to the primary upstream, and streams responses back with backpressure. `/v1/responses` parses JSON, translates protocol/SSE events, and accepts uncompressed JSON requests only; see [Direct Codex / Codex CLI Setup](codex_config.md). Neither endpoint follows redirects, and both cancel upstream requests when the client disconnects. Requests retry once only when [AI Studio fallback conditions](configuration.md#configure-ai-studio-fallback-for-vertex-chat) are met; streams that have already started sending output never retry.

Upstream error statuses and `Retry-After` headers are preserved. Connect/idle timeouts before upstream headers return 504; other network/protocol errors return 502. Failures after a Responses stream starts terminate with a `response.failed` SSE event.

## Upstream Network

This service connects directly to Google over Node.js HTTPS. If your environment requires an outbound HTTP/HTTPS proxy, you must implement and verify proxy support separately.
