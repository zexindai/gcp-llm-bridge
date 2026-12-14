# 双容器部署、OAuth 运维与 Nginx 配置

[English](../en/operations.md) | 简体中文

## 1. 双容器职责与权限边界

| 容器 | 镜像与身份 | 挂载与隔离边界 |
| --- | --- | --- |
| `auth` | `gcr.io/distroless/static-debian12:nonroot`（无 shell，UID `10001`） | 挂载 `auth.env`、`auth-credentials`、`auth-app-socket`、`auth-admin-socket`、`config.json:ro`；`logging: driver: none`，无端口 |
| `gateway` | `node:24.22.3-bookworm-slim`（UID `1000`，`group_add: [10001]`） | 挂载 `.env`、`bridge-usage`、`auth-app-socket:ro`、`config.json:ro`、`codex/models.json:ro`、`pricing:ro` |
| `authorize`（`--profile authorize`） | 同 `auth` 镜像 | `network_mode: host`、`tmpfs /run/llm-bridge-auth-op`、`auth-credentials`、`config.json:ro`（**不挂载 `auth.env`**） |
| `manager`（`--profile manager`） | 同 `auth` 镜像 | 挂载 `auth-credentials`、`auth-admin-socket`、`config.json:ro`（**不挂载 `auth.env`**） |

全部容器均启用 `read_only: true`、`cap_drop: [ALL]` 与 `no-new-privileges:true`，并采用动态容器命名（`container_name: "${COMPOSE_PROJECT_NAME:-llm-bridge}-auth"` / `"-gateway"`），默认呈现干净的 `llm-bridge-auth` 与 `llm-bridge-gateway`（无 `-1` 后缀），同时在使用 `-p` 隔离测试项目时不产生全局命名冲突。

## 2. 日常启停与运维命令

```bash
# 使用 GHCR 预构建镜像启动（compose.yaml）
docker compose up -d

# 或从本地源码构建启动（compose.build.yaml）
docker compose -f compose.build.yaml up -d --build

# 修改 .env、auth.env 或 config.json 后需重建容器生效
# （仅调整 config/pricing/*.json 价格快照时，usage-cli.mjs --cost 会实时读取挂载文件，无需重建容器）
docker compose up -d --force-recreate

# 检查健康状态与脱敏网关日志
docker compose ps
docker compose logs --tail=50 gateway
curl --fail http://127.0.0.1:4000/healthz

# 策略核对与费用查询 CLI（运行期直接 exec）
docker compose exec -T gateway node src/policy-cli.mjs
docker compose exec -T gateway node src/usage-cli.mjs --cost
```

Docker Compose 使用 `format: raw` 读取 `.env` 与 `auth.env` 时会自动跳过 `#` 开头的注释行（可用于在 `auth.env` 中备注各 Key 的项目编号）。生产环境切勿使用 `docker compose down -v`，否则会销毁 `bridge-usage` 与 `auth-credentials` 持久化卷。

## 3. OAuth 浏览器配对与管理（`auth`）

为 ChatGPT 订阅槽位（如 `chatgpt-personal`）执行按需局域网 HTTPS 配对授权：

1. **终端 1** — 启动绑定到宿主机内网 IP 的临时 `authorize` 容器（默认端口 `18769`；同账号重连刷新注册时附加 `--reauthorize`）：

   ```bash
   docker compose --profile authorize run --rm --name llm-bridge-authorize authorize \
     --slot chatgpt-personal --ip 192.168.1.10
   ```

   等待终端打印 `{"authorize":"waiting","url":"https://192.168.1.10:18769/..."}`，在同一 `/24` 网段浏览器打开链接并点击 **Start pairing** 获取 16 位十六进制配对编号。

2. **终端 2** — 通过容器私有操作员 Unix Socket（`SO_PEERCRED` 同 UID 校验）核对叶证书 SHA-256 指纹与浏览器一致后，批准该编号：

   ```bash
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth authorize-status
   docker exec llm-bridge-authorize /usr/local/bin/llm-bridge-auth approve <PUBLIC_LABEL>
   ```

3. 在浏览器完成 OpenAI 登录授权，终端 1 原子写入凭据（`fsync` + `0600`）后自动退出。

### 常驻管理与离线槽位操作（`--profile manager`）

`auth` 运行期间，附加 `--via-admin` 通过 `admin.sock` 执行热管理：

```bash
docker compose --profile manager run --rm -T manager status --slot chatgpt-personal --via-admin
docker compose --profile manager run --rm -T manager refresh --slot chatgpt-personal --via-admin
docker compose --profile manager run --rm -T manager revoke --slot chatgpt-personal --via-admin
```

查询模型目录或执行合成探针（`<MODEL_SLUG>` 从 `models` 输出中选取）：

```bash
docker compose --profile manager run --rm -T manager models --slot chatgpt-personal
docker compose --profile manager run --rm -T manager probe --slot chatgpt-personal <MODEL_SLUG>
```

## 4. Nginx 反向代理

1. 复制 [llm-bridge.conf.example](../../config/nginx/llm-bridge.conf.example) 为 `/etc/nginx/conf.d/llm-bridge.conf`。
2. 替换域名 `api.example.com`、TLS 证书路径及后端地址 `127.0.0.1:4000`（或自定义 `BIND_IP:PORT`）。
3. 保留 `proxy_buffering off`、`proxy_request_buffering off`、`proxy_http_version 1.1`、`Connection ""` 及 600 秒超时以确保 SSE 流实时输出。
4. 校验并重载：

```bash
sudo nginx -t && sudo systemctl reload nginx
```

## 5. 日志与运行时诊断

- `auth` 与 `authorize` / `manager` 固定使用 `logging: driver: none`，不向宿主机日志系统落盘上游密钥或 OAuth 令牌。
- `gateway` 仅输出脱敏 JSON 元数据（`request_id`、`route`、`model`、`client_id`、`upstream`、`upstream_request_id`、`fallback_*`、`status`、累计毫秒 `timings_ms` 与固定 `fault` 码），绝不记录提示词、回复或密钥。
- 如需在不重启情况下开启 10 分钟推理字段诊断开关，可发送 `SIGUSR2`：
  ```bash
  docker compose kill -s SIGUSR2 gateway
  ```
