# 部署与运维

[English](../en/operations.md) | 简体中文

## 1. 容器组成

| 服务 | 基础镜像 | 运行用户 / 网络 | 主要挂载 |
| --- | --- | --- | --- |
| `auth` | `gcr.io/distroless/static-debian12:nonroot` | UID `10001`，不暴露 TCP 端口 | `auth.env`、`auth-credentials`、`auth-app-socket`、`auth-admin-socket`、`config.json:ro` |
| `gateway` | `node:24.22.3-bookworm-slim` | UID `1000`，发布 `${PORT:-4000}` | `.env`、`bridge-usage`、`auth-app-socket:ro`、`config.json:ro`、`codex/models.json:ro`、`pricing:ro` |
| `authorize`（`--profile authorize`） | 同 `auth` | `network_mode: host` | `tmpfs /run/llm-bridge-auth-op`、`auth-credentials`、`config.json:ro` |
| `manager`（`--profile manager`） | 同 `auth` | 默认桥接网络 | `auth-credentials`、`auth-admin-socket`、`config.json:ro` |

`auth` 不暴露任何 TCP 端口，并设置 `logging: driver: none`。默认容器名为 `llm-bridge-auth` 与 `llm-bridge-gateway`，可通过 `COMPOSE_PROJECT_NAME` 自定义前缀。

## 2. 日常启停与维护

```bash
# 使用 GHCR 预构建镜像启动（compose.yaml）
docker compose up -d

# 或从本地源码构建启动（compose.build.yaml）
docker compose -f compose.build.yaml up -d --build

# 修改 .env、auth.env 或 config.json 后重建容器使配置生效
# （仅调整 config/pricing/*.json 时，usage-cli.mjs --cost 会立即读取新价格，无需重建容器）
docker compose up -d --force-recreate

# 检查状态、日志与健康检查
docker compose ps
docker compose logs --tail=50 gateway
curl --fail http://127.0.0.1:4000/healthz

# 运行策略检查与费用查询 CLI
docker compose exec -T gateway node src/policy-cli.mjs
docker compose exec -T gateway node src/usage-cli.mjs --cost
```

`gateway` 在容器内监听 `0.0.0.0:${PORT:-4000}`，并通过 `BIND_IP`（默认 `127.0.0.1`）发布到宿主机。生产环境请勿执行 `docker compose down -v`，以免删除持久化卷 `bridge-usage` 与 `auth-credentials`。

## 3. OAuth 配对与管理

为 ChatGPT 订阅槽位（如 `chatgpt-personal`）执行局域网 HTTPS 配对：

1. **终端 1** — 启动绑定到宿主机内网 IP 的临时 `authorize` 容器（默认端口 `18769`；刷新同账号注册时可附加 `--reauthorize`）：

   ```bash
   docker compose --profile authorize run --rm --name llm-bridge-authorize authorize \
     --slot chatgpt-personal --ip 192.168.1.10
   ```

   等待标准输出打印 `{"authorize":"waiting","url":"https://192.168.1.10:18769/..."}`，在同一 `/24` 网段的浏览器中打开该地址，点击 **Start pairing** 获取 16 位十六进制配对码。

2. **终端 2** — 先查看并核对证书 SHA-256 指纹与浏览器提示一致，再批准配对码：

   ```bash
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth authorize-status
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth approve <PUBLIC_LABEL>
   ```

3. 在浏览器完成 OpenAI 登录授权；会话凭据写入 `auth-credentials` 后，终端 1 会自动退出。

### 槽位管理（`--profile manager`）

`auth` 运行期间，附加 `--via-admin` 管理在线状态：

```bash
docker compose --profile manager run --rm -T manager status --slot chatgpt-personal --via-admin
docker compose --profile manager run --rm -T manager refresh --slot chatgpt-personal --via-admin
docker compose --profile manager run --rm -T manager revoke --slot chatgpt-personal --via-admin
```

查询可用模型列表或执行测试探针（`<MODEL_SLUG>` 从 `models` 输出中选取）：

```bash
docker compose --profile manager run --rm -T manager models --slot chatgpt-personal
docker compose --profile manager run --rm -T manager probe --slot chatgpt-personal <MODEL_SLUG>
```

## 4. Nginx 反向代理

1. 复制 [llm-bridge.conf.example](../../config/nginx/llm-bridge.conf.example) 为 `/etc/nginx/conf.d/llm-bridge.conf`。
2. 替换域名 `api.example.com`、TLS 证书路径及后端地址（`127.0.0.1:4000` 或自定义的 `BIND_IP:PORT`）。
3. 保留 `proxy_buffering off`、`proxy_request_buffering off`、`proxy_http_version 1.1`、`Connection ""` 与 600 秒超时设置，确保 SSE 流实时转发。
4. 校验并重载配置：

```bash
sudo nginx -t && sudo systemctl reload nginx
```

## 5. 日志与诊断

- `auth`、`authorize` 与 `manager` 均设置 `logging: driver: none`。
- `gateway` 输出结构化 JSON 请求日志（包含 `request_id`、`route`、`model`、`client_id`、`upstream`、`upstream_request_id`、`status`、`timings_ms` 等元数据），不记录请求或响应正文。
- 发送 `SIGUSR2` 可在不重启容器的情况下开启 10 分钟临时推理诊断日志：
  ```bash
  docker compose kill -s SIGUSR2 gateway
  ```
