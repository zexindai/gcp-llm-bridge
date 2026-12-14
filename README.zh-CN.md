# LLM Bridge

[English](README.md) | 简体中文

面向个人与小范围自托管的多厂商 LLM API 桥接器与凭据隔离守护服务，基于 **Node.js 24 + Go 1.24** 零第三方依赖双容器架构：

- **`gateway`（Node.js 24，0 第三方 npm 依赖）**：负责客户端 Bearer Key 鉴权、声明式三元路由（`(client_id, model) → (upstream, fallback, upstream_model)`）、多厂商协议转发/转换（Google AI Platform 与 Google AI Studio Chat/Responses/Search/Embeddings，以及 OpenAI SIWC `/v1/responses`）与基于 `node:sqlite` 的 Usage v2 记账与 BigInt 定点费用估算。**`gateway` 容器彻底不持有任何上游密钥。**
- **`auth`（Go 1.24 无 shell `distroless/static` 静态二进制，0 第三方 Go 依赖）**：统一托管静态上游 API Key（`auth.env`）与私有 OAuth 凭据卷（`auth-credentials`，`0700`/`0600`），通过 `app.sock`（业务出口）与 `admin.sock`（`SO_PEERCRED` 管理）双 Unix Socket 隔离服务，并提供按需局域网 HTTPS 浏览器配对（`authorize`）。

## 快速开始

需要 Docker Compose 2.30.0 或更新版本。预构建镜像、源码构建及 OAuth 浏览器配对细则见 [运维指南](docs/zh-CN/operations.md)。

1. 在仓库根目录准备 3 份私有配置文件（`.env`、`auth.env`、`config.json`）：

   ```bash
   cp .env.example .env && chmod 600 .env
   cp auth.env.example auth.env && chmod 600 auth.env
   cp config.example.json config.json
   ```

   分别填入宿主机与客户端配置（`.env` 中的 `BIND_IP`/`PORT`/`USAGE_DATA_DIR` 与 `CLIENT_KEY_*` 长度 `>= 24`）、上游 Google API Key（`auth.env` 中的 `UPSTREAM_*`）及 `config.json` 中的 GCP `project_id` 与路由规则；客户端密钥与上游密钥必须严格分离。

2. 启动前离线核对策略边界（检查 `allow_personal` 与主备映射，不读取任何上游密钥）：

   ```bash
   # 本地源码构建场景可加 -f compose.build.yaml
   docker compose run --rm --no-deps --entrypoint node gateway src/policy-cli.mjs
   ```

3. 启动双常驻容器并检查健康状态（本地源码构建请执行 `docker compose -f compose.build.yaml up -d --build`）：

   ```bash
   docker compose up -d
   curl --fail http://127.0.0.1:4000/healthz
   ```

4. *（可选）* 为个人 ChatGPT 订阅槽位 `chatgpt-personal` 执行一次性局域网配对授权，详情见 [OAuth 配对与管理](docs/zh-CN/operations.md#3-oauth-浏览器配对与管理auth)。
5. 客户端接入参考 [Codex / Codex CLI](docs/zh-CN/codex_config.md)、[CC Switch](docs/zh-CN/cc-switch.md)，公网域名部署参考 [Nginx 配置](docs/zh-CN/operations.md#4-nginx-反向代理)。

## 对外接口概览

| 接口 | 认证 | 行为 |
| --- | --- | --- |
| `GET /healthz` | 无 | 本地健康检查（校验 SQLite 可读，不请求上游） |
| `GET /v1/models` | Bearer Client Key | 合并该 Key 权限内的静态模型与 OAuth 动态可见模型 |
| `GET /v1/codex/models` | Bearer Client Key | 按客户端策略过滤 `config/codex/models.json` |
| `GET /v1/usage` | Bearer Client Key | 查询当前 `client_id` 的累计/按日/按月/按小时用量（不暴露内部 `upstream` 名称） |
| `POST /v1/chat/completions` | Bearer Client Key | Google Chat Completions 原样透传与 fallback（`siwc-responses` 上游拒绝并返回 400） |
| `POST /v1/responses` | Bearer Client Key | Google 走 Responses↔Chat 翻译，OpenAI SIWC 走原生 `/v1/responses` 流式/非流式直通 |
| `POST /v1/alpha/search` | Bearer Client Key | Google 独立网络搜索（支持 `search_model` 覆盖与 AI Studio fallback） |
| `POST /v1/embeddings` | Bearer Client Key | OpenAI 文本向量（AI Platform `:predict` 与 AI Studio `:countTokens`/`:embedContent`，兼容 `/v1/embedding`） |

- 宿主机查看多维用量与费用（按 `client × model × upstream` 分组并严格隔离按量 `payg` 与订阅 `subscription`）：
  ```bash
  docker compose exec -T gateway node src/usage-cli.mjs --cost
  ```
- 详见 [Usage v2、费用估算与历史迁移](docs/zh-CN/configuration.md#4-usage-v2费用估算与历史迁移)（含内置 `gcp-global-standard.json`、`google-ai-studio-paid.json` 价格快照说明及旧版 `gcp-llm-bridge` 数据导入工具 `migrate-usage-cli.mjs`）。

## 文档导航

- [配置与三元路由规则](docs/zh-CN/configuration.md) · [双容器部署、OAuth 运维与 Nginx](docs/zh-CN/operations.md) · [Codex / Codex CLI 接入](docs/zh-CN/codex_config.md) · [CC Switch 接入](docs/zh-CN/cc-switch.md) · [English](README.md)

## 许可证

[MIT](LICENSE)
