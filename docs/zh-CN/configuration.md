# 配置与路由

[English](../en/configuration.md) | 简体中文

配置由仓库根目录的 3 份本地配置文件和 `config/` 下的 2 份静态目录组成：

| 文件 | 用途 | 挂载范围 | Git 管理 |
| --- | --- | --- | --- |
| `.env` | 宿主机 Compose 参数（`BIND_IP`、`PORT`、`USAGE_DATA_DIR`）、网关运行参数与客户端 `CLIENT_KEY_*` | 宿主机 Compose 与 `gateway` | `0600`，`.gitignore` 排除（模板：`.env.example`） |
| `auth.env` | 上游静态 `UPSTREAM_*` API Key | `auth` | `0600`，`.gitignore` 排除（模板：`auth.env.example`） |
| `config.json` | 上游槽位（`upstreams`）与客户端路由规则（`clients`） | `gateway` 与 `auth`（只读） | `.gitignore` 排除（模板：`config.example.json`） |
| `config/codex/models.json` | 供 `GET /v1/codex/models` 使用的 Codex 模型目录 | `gateway`（只读） | 随仓库维护 |
| `config/pricing/*.json` | 美元 Token 价格快照（`gcp-global-standard.json`、`google-ai-studio-paid.json`） | `gateway`（只读） | 随仓库维护 |

## 1. 环境变量文件

### .env

```bash
cp .env.example .env && chmod 600 .env
```

- `PORT`（`4000`）、`BIND_IP`（`127.0.0.1`）与 `USAGE_DATA_DIR`（默认使用 `bridge-usage` 命名卷，也可指定宿主机目录）用于端口绑定与数据存储。容器内部固定路径（如 `/app/config.json`、`/run/llm-bridge-auth/app.sock`、`/app/data/usage.sqlite`）已在 `compose*.yaml` 中配置。
- `USAGE_TIMEZONE`（`UTC`）、`CONNECT_TIMEOUT_MS`（`10000`）、`IDLE_TIMEOUT_MS`（`600000`）。
- `CLIENT_KEY_*`：由 `config.json` 引用的客户端 Bearer Key，长度不少于 24 字符且各客户端互不相同。上游 API Key 应放在 `auth.env`，不要写入 `.env`。

### auth.env

```bash
cp auth.env.example auth.env && chmod 600 auth.env
```

- 存放 `config.json` 中 `upstreams.<slot>.auth.secret_env` 引用的静态上游密钥（如 `UPSTREAM_GOOGLE_AI_PLATFORM_KEY`、`UPSTREAM_GOOGLE_AI_STUDIO_KEY_1`、`UPSTREAM_GOOGLE_AI_STUDIO_KEY_2`）。`.env` 与 `auth.env` 均支持以 `#` 开头的注释行。
- OAuth 会话凭据保存在 `auth-credentials` 卷的 `slots/<slot>/session.json` 中（目录 `0700`、文件 `0600`）。

## 2. 路由配置（config.json）

`config.json` 在启动时进行校验；存在结构错误、未知字段或重复 JSON 键时会报错退出。

- **`upstreams` 段**（`auth` 与 `gateway` 共用）：
  - `ai-platform`（`vendor: "google"`, `auth.type: "api_key"`）：需配置 GCP `project_id` 与 `embedding_location`（默认 `us-central1`）。
  - `ai-studio`（`vendor: "google"`, `auth.type: "api_key"`）：Gemini Developer API 槽位，无需 `project_id`。
  - `siwc-responses`（`vendor: "openai"`, `auth.type: "oauth"`, `provider: "openai-siwc"`）：支持 `max_concurrency`（`1..16`）、`max_body_bytes` 与 `max_text_chars`。
  - `visibility`：`"shared"` 或 `"personal"`。
  - `billing`：`{ "mode": "payg" | "subscription" | "free", "pricing"?: "<profile>" }`；当 `mode` 为 `"payg"` 时，`pricing` 对应加载 `config/pricing/<profile>.json`。

- **`clients` 段**（由 `gateway` 读取）：
  - 将每个 `client_id`（对应 `.env` 中的 `key_env`）映射到有序路由规则，支持精确 `models`（`publisher/model`）或 `model_prefix`（如 `"chatgpt/"` 配合 `strip_prefix: true`）；精确 `models` 优先于前缀规则。
  - **个人上游**：仅当客户端设置 `allow_personal: true` 时，才可引用 `visibility: "personal"` 的上游（含 `fallback`）。
  - **Fallback**：`ai-platform` 与 `ai-studio` 规则可配置另一个 `ai-studio` 槽位作为 `fallback`（针对支持的 Gemini 模型、AI Studio 向量及独立搜索，在输出开始前遇到 HTTP `401`/`403`/`429` 时重试一次）；`siwc-responses` 不支持 `fallback`。
  - **`search_model`**：可选的客户端独立搜索模型覆盖（用于 `POST /v1/alpha/search`），须落在该客户端允许的 Google 路由上。

可随时运行策略检查 CLI 校验 `config.json`（本地源码构建可加 `-f compose.build.yaml`，容器运行中可执行 `docker compose exec -T gateway node src/policy-cli.mjs`）：

```bash
docker compose run --rm --no-deps --entrypoint node gateway src/policy-cli.mjs
```

## 3. 协议与模型支持

- **Chat Completions（`POST /v1/chat/completions`）**：支持 `ai-platform`（保留原始请求体及 `gzip`/`deflate`/`br` 压缩，上限 64 MiB）与 `ai-studio`；`siwc-responses` 返回 `400 unsupported_protocol`。
- **Responses（`POST /v1/responses`）**：
  - Google 上游：无状态 Responses ↔ Chat Completions 转换，支持 `apply_patch` 工具调用与实时网络搜索。
  - `siwc-responses`：原生 `/v1/responses` 流式与非流式透传，自动剥离 `chatgpt/` 前缀（如 `chatgpt/gpt-5.2-codex` → `gpt-5.2-codex`）。
- **Embeddings（`POST /v1/embeddings`，兼容 `/v1/embedding`）**：支持 `1–32` 条文本、`dimensions` 与 `float`/`base64` 返回格式；AI Platform 支持 `google/gemini-embedding-001`、`text-embedding-005`、`text-multilingual-embedding-002`，AI Studio 支持 `google/gemini-embedding-001` 与 `google/gemini-embedding-2`。

## 4. 用量统计与费用估算

- **SQLite 统计**：`gateway` 按 `(client_id, hour_utc, upstream, route, model)` 将每小时用量聚合写入 `usage_buckets`。更换客户端 `CLIENT_KEY_*` 后，历史记录仍连续保留在同一 `client_id` 下。
- **客户端查询接口（`GET /v1/usage`）**：返回当前客户端的 `totals`、`daily`、`hourly`、`models` 与 `routes`（支持 `?date=YYYY-MM-DD`、`?month=YYYY-MM`、`?hour=YYYY-MM-DDTHH`），不对外返回内部 `upstream` 名称。
- **价格快照**：
  - `config/pricing/gcp-global-standard.json`：Google AI Platform Global Standard 按量付费费率（覆盖 Gemini 4、DeepSeek、GLM 与 Gemini 向量模型）。
  - `config/pricing/google-ai-studio-paid.json`：Google AI Studio 付费层级费率（覆盖 Gemini 4 与 Gemini 向量模型）；若某把 Key 为免费层级，请在 `config.json` 对应上游槽位设置 `"billing": { "mode": "free" }`。
  - 两份文件均以只读方式挂载进容器，直接修改即可在后续统计中生效，无需重建容器。
- **费用查询 CLI（`gateway/src/usage-cli.mjs`）**：分别统计 `payg`、`subscription` 与 `free` 用量，仅将 `payg` 计入美元金额汇总：

```bash
docker compose exec -T gateway node src/usage-cli.mjs --cost
docker compose exec -T gateway node src/usage-cli.mjs --cost --month 2026-12 --client selfuse --nonzero
docker compose exec -T gateway node src/usage-cli.mjs --cost --upstream legacy-gcp --json
```

- **旧版数据迁移（`migrate-usage-cli.mjs`）**：导入旧版 `gcp-llm-bridge` SQLite 历史用量数据（归入 `upstream = "legacy-gcp"`）：

```bash
node gateway/src/migrate-usage-cli.mjs \
  --from /path/to/old-usage.sqlite \
  --to /path/to/new-usage.sqlite \
  --map /path/to/client-map.json \
  --legacy-env /path/to/old.env
```
