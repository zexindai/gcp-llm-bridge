# 配置体系与三元路由规则

[English](../en/configuration.md) | 简体中文

`llm-bridge` 采用 **“密钥按容器分家，配置收敛于根目录 3 个私有文件”** 的极简结构（外加 `config/` 下 2 份随仓库维护的静态能力/价格目录）：

| 文件 | 内容 | 挂载/注入范围 | 权限与 Git 管理 |
| --- | --- | --- | --- |
| `.env` | 宿主机 Compose 插值（`BIND_IP`/`PORT`/`USAGE_DATA_DIR`）、网关运行参数、下游 `CLIENT_KEY_*` | 宿主机 Compose 与 **仅 `gateway`** | `0600`，`.gitignore` 排除（`!.env.example`） |
| `auth.env` | 上游静态 `UPSTREAM_*` API Key | **仅 `auth`** | `0600`，`.gitignore` 排除（`!auth.env.example`） |
| `config.json` | 统一非密钥拓扑：`upstreams`（上游槽位）+ `clients`（客户端与路由策略） | `gateway` 与 `auth` 只读挂载 | 示例见 `config.example.json` |
| `config/codex/models.json` | Codex 能力目录（供 `GET /v1/codex/models` 按权限过滤） | `gateway` 只读挂载 | 随仓库维护 |
| `config/pricing/*.json` | 人工核对后的 USD 价格快照（`gcp-global-standard.json`、`google-ai-studio-paid.json`） | `gateway` 只读挂载 | 随仓库维护 |

## 1. 环境变量文件

### `.env`

```bash
cp .env.example .env && chmod 600 .env
```

- `PORT`（`4000`）、`BIND_IP`（`127.0.0.1`）与 `USAGE_DATA_DIR`（默认 `bridge-usage` 命名卷，可设为宿主机目录）：供宿主机 Docker Compose 插值发布端口与挂载数据目录。容器内部固定路径（`CONFIG_FILE=/app/config.json`、`AUTH_SOCKET`、`USAGE_DB`、`PRICING_DIR` 等）已在 `compose*.yaml` 声明，**切勿在 `.env` 中覆盖为 `/app/...` 容器内路径**。
- `USAGE_TIMEZONE`（`UTC`）、`CONNECT_TIMEOUT_MS`（`10000`）、`IDLE_TIMEOUT_MS`（`600000`）。
- `CLIENT_KEY_*`：下游 Bearer Key，必须至少 24 个字符、互不重复、非占位符且为合法 HTTP 头值。**禁止在 `.env` 写入任何上游密钥。**

### `auth.env`

```bash
cp auth.env.example auth.env && chmod 600 auth.env
```

- 仅存放 `config.json` 中 `upstreams.<slot>.auth.secret_env` 引用的静态上游密钥（如 `UPSTREAM_GOOGLE_AI_PLATFORM_KEY`、`UPSTREAM_GOOGLE_AI_STUDIO_KEY_1`、`UPSTREAM_GOOGLE_AI_STUDIO_KEY_2`）；可安全写 `#` 注释（例如区分 Google AI Studio Key 的项目编号），Docker Compose `format: raw` 会自动忽略注释行。
- OAuth 的 `access_token`、`refresh_token`、`id_token`、`nonce` 仅保存在 `auth-credentials` 卷 `slots/<slot>/session.json` 中（目录 `0700`、文件 `0600`）。

## 2. 声明式统一拓扑（`config.json`）

`config.json` 在启动期全量严格校验（拒绝任意层级的重复 JSON 键与未知字段，违反立即退出）：

- **`upstreams` 段**（`auth` 与 `gateway` 共读）：
  - `ai-platform`（`vendor: "google"`, `auth.type: "api_key"`）：必填 GCP `project_id` 与区域 `embedding_location`（默认 `us-central1`）。
  - `ai-studio`（`vendor: "google"`, `auth.type: "api_key"`）：调用 Gemini Developer API（无需 `project_id`）。
  - `siwc-responses`（`vendor: "openai"`, `auth.type: "oauth"`, `provider: "openai-siwc"`）：支持 `max_concurrency`（`1..16`）、`max_body_bytes`、`max_text_chars`。
  - `visibility`：`"shared"` 或 `"personal"`。
  - `billing`：`{ "mode": "payg" | "subscription" | "free", "pricing"?: "<profile>" }`；仅 `payg` 允许绑定 `config/pricing/<profile>.json`。

- **`clients` 段**（仅 `gateway` 读取；`auth` 仅作整文件重复键扫描并忽略内容）：
  - 每个 `client_id` 关联 `.env` 中的一把 `key_env`，按规则声明精确 `models` 或 `model_prefix`（如 `chatgpt/` 配合 `strip_prefix: true`）；精确 `models` 优先于前缀规则。
  - **个人订阅防误配硬校验**：凡 `allow_personal !== true` 的客户端，若直接或通过 `fallback` 引用 `visibility === "personal"` 上游，**启动直接报错拒绝**。
  - **Fallback 规则**：`ai-platform` 或 `ai-studio` 规则可绑定另一 `ai-studio` 槽位作 `fallback`（输出前遇到 HTTP `401`/`403`/`429` 重试一次，适用于 `gemini-4-hydrogen`/`neon`/`carbon`、AI Studio 向量及独立搜索）；`siwc-responses` 不允许配置 `fallback`。
  - **`search_model`**：可选的客户端独立搜索模型覆盖（用于 `/v1/alpha/search`），须落在该客户端已允许的 Google 路由上。

修改配置后，可离线运行只读策略核对 CLI（不读任何上游或客户端密钥；本地源码构建可加 `-f compose.build.yaml`，常驻运行中也可用 `docker compose exec -T gateway node src/policy-cli.mjs`）：

```bash
docker compose run --rm --no-deps --entrypoint node gateway src/policy-cli.mjs
```

## 3. 多协议与模型支持

- **Chat Completions（`POST /v1/chat/completions`）**：支持 `ai-platform`（64 MiB 原样字节及 `gzip`/`deflate`/`br` 压缩体透传）与 `ai-studio`；对 `siwc-responses` 上游返回 `400 unsupported_protocol`。
- **Responses（`POST /v1/responses`）**：
  - Google 上游：无状态 Responses ↔ Chat Completions 翻译（`apply_patch`、AES-256-GCM 密封 thought signature、网络搜索引用）。
  - `siwc-responses` 上游：原生 `/v1/responses` 流式/非流式直通（剥离 `chatgpt/` 前缀、显式 `Content-Length`、透传 `X-Upstream-Request-Id`、`auth` 侧并发与终态校验）。
- **Embeddings（`POST /v1/embeddings`，兼容 `/v1/embedding`）**：支持 1–32 条文本、`dimensions` 与 `float`/`base64`；AI Platform 走 `:predict`（支持 `gemini-embedding-001`、`text-embedding-005`、`text-multilingual-embedding-002`），AI Studio 走 `:countTokens` + `:embedContent`（支持 `gemini-embedding-001`、`gemini-embedding-2`）。

## 4. Usage v2、费用估算与历史迁移

- **单表小时桶**：`gateway` 使用 `node:sqlite` 按 `(client_id, hour_utc, upstream, route, model)` 写入 `usage_buckets`（预留 `cache_write_input_tokens` 列）；轮换 `CLIENT_KEY_*` 后历史连续保存在同一 `client_id` 下。
- **隔离的 `GET /v1/usage`**：客户端仅查询自身统计（支持 `date` / `month` / `hour`），按 `model`/`route` 汇总，不对外暴露内部 `upstream` 槽位名。
- **内置官方价格快照（核对日 `2026-12-14`）**：
  - `config/pricing/gcp-global-standard.json`：Google AI Platform Global Standard 官方 PAYG 费率，覆盖 `google/gemini-4-neon`、`google/gemini-4-hydrogen`、`google/gemini-4-carbon`、`google/gemini-4-argon`（含 `2027-01-12` 起生效的 `cache_write`；`argon` 将于 `2026-12-15` 弃用并路由至 `carbon`）、`deepseek-ai/deepseek-v4.1-flash-1017-maas`（缓存命中 `$0.006/1M`）、`zai-org/glm-5.2-maas` 及文本向量（`google/gemini-embedding-001`、纯文本 `google/gemini-embedding-2`）。早期历史按每 1,000 字符计费的 `text-embedding-005` 与 `text-multilingual-embedding-002`（`$0.000025/1K chars`）故意保留为未定价，避免按 token 误算。
  - `config/pricing/google-ai-studio-paid.json`：Google AI Studio Paid Tier（付费层级）费率，覆盖 Gemini 4 与 Gemini Embedding `001`/`2`（纯文本输入）。若某把 AI Studio Key 为免费层级，应在 `config.json` 中将其 `billing` 设为 `{ "mode": "free" }`。
- **纯 Node.js 费用估算 CLI（`gateway/src/usage-cli.mjs`）**：基于 `BigInt` 定点运算严格隔离 `payg`、`subscription` 与 `free`，订阅消耗不触发缺价告警也不污染 `payg` 合计：

```bash
docker compose exec -T gateway node src/usage-cli.mjs --cost
docker compose exec -T gateway node src/usage-cli.mjs --cost --month 2026-12 --client selfuse --nonzero
docker compose exec -T gateway node src/usage-cli.mjs --cost --upstream legacy-gcp --json
```

- **旧版 `gcp-llm-bridge` 数据迁移（`migrate-usage-cli.mjs`）**：P5 切换前只读导入旧库，将小时桶写入 `usage_buckets`（`upstream = "legacy-gcp"`）、早期无小时明细的日差额行写入只读 `legacy_daily_usage`，并执行全量计数器对账：

```bash
node gateway/src/migrate-usage-cli.mjs \
  --from /path/to/old-usage.sqlite \
  --to /path/to/new-usage.sqlite \
  --map /path/to/client-map.json \
  --legacy-env /path/to/old.env
```
