# LLM Bridge

[English](README.md) | 简体中文

面向个人与小范围自托管的多厂商 LLM API 网关与凭据服务，基于 Node.js 24 与 Go 1.24 标准库实现，由两个容器协同运行：

- **`gateway`（Node.js 24）**：负责客户端 Bearer Key 鉴权、`(client_id, model)` 路由与备选切换、Google（AI Platform / AI Studio）及 OpenAI ChatGPT OAuth（`/v1/responses`）协议转换与转发，并将请求用量写入 SQLite 进行统计与费用估算。`gateway` 不保存上游密钥，通过 Unix Socket 向 `auth` 发起上游请求。
- **`auth`（Go 1.24）**：统一保存静态上游 API Key（`auth.env`）与 OAuth 会话凭据（`auth-credentials` 卷），通过 `app.sock` 为 `gateway` 提供上游代理，并通过 `admin.sock` 和临时 `authorize` 容器支持命令行管理与局域网 HTTPS 浏览器配对。

## 快速开始

需要 Docker Compose 2.30.0 或更新版本。预构建镜像、本地构建与 OAuth 配对细则见 [部署与运维](docs/zh-CN/operations.md)。

1. 在仓库根目录准备 3 份本地配置文件：

   ```bash
   cp .env.example .env && chmod 600 .env
   cp auth.env.example auth.env && chmod 600 auth.env
   cp config.example.json config.json
   ```

   分别填写宿主机端口与客户端密钥（`.env` 中的 `BIND_IP`/`PORT`/`USAGE_DATA_DIR` 与长度不少于 24 字符的 `CLIENT_KEY_*`）、上游 Google API Key（`auth.env` 中的 `UPSTREAM_*`）及路由配置（`config.json`）。客户端密钥放在 `.env`，上游密钥放在 `auth.env`。

2. 启动前检查 `config.json` 配置：

   ```bash
   # 本地源码构建场景可加 -f compose.build.yaml
   docker compose run --rm --no-deps --entrypoint node gateway src/policy-cli.mjs
   ```

3. 启动容器并确认健康状态（本地源码构建请执行 `docker compose -f compose.build.yaml up -d --build`）：

   ```bash
   docker compose up -d
   curl --fail http://127.0.0.1:4000/healthz
   ```

4. *（可选）* 为个人 ChatGPT 订阅槽位 `chatgpt-personal` 执行局域网 HTTPS 配对，详情见 [OAuth 配对与管理](docs/zh-CN/operations.md#3-oauth-配对与管理)。

5. 客户端接入参考 [Codex / Codex CLI 接入](docs/zh-CN/codex_config.md) 或 [CC Switch 接入](docs/zh-CN/cc-switch.md)，域名反代参考 [Nginx 反向代理](docs/zh-CN/operations.md#4-nginx-反向代理)。

## 接口概览

| 接口 | 类型 | 认证 | 说明 |
| --- | --- | --- | --- |
| `GET /healthz` | 服务内置 | 无 | 本地健康检查（检查 SQLite 可读性） |
| `GET /v1/models` | OpenAI 兼容 | Bearer Client Key | 返回当前客户端允许访问的静态模型与在线 OAuth 模型 |
| `POST /v1/chat/completions` | OpenAI 兼容 | Bearer Client Key | Google Chat Completions 透传与备选重试（`siwc-responses` 上游返回 400） |
| `POST /v1/responses` | OpenAI 兼容 | Bearer Client Key | Google 走 Responses↔Chat 转换，OpenAI SIWC 走原生 `/v1/responses` 透传 |
| `POST /v1/embeddings` | OpenAI 兼容 | Bearer Client Key | OpenAI 文本向量接口（支持 AI Platform 与 AI Studio，兼容 `/v1/embedding`） |
| `GET /v1/codex/models` | 非标准（Codex） | Bearer Client Key | 专为 Codex / Codex CLI 提供的模型能力目录，按客户端权限过滤 `config/codex/models.json` |
| `POST /v1/alpha/search` | 非标准（Codex） | Bearer Client Key | 专为 Codex / Codex CLI 提供的 Google 独立网络搜索（支持 `search_model` 覆盖与 AI Studio 备选切换） |
| `GET /v1/usage` | 非标准（网关扩展） | Bearer Client Key | 查询当前 `client_id` 的累计/按日/按月/按小时用量（不暴露内部 `upstream` 名称） |

- 在宿主机查看按客户端、模型和上游汇总的用量与费用：
  ```bash
  docker compose exec -T gateway node src/usage-cli.mjs --cost
  ```
- 关于价格快照文件（`gcp-global-standard.json`、`google-ai-studio-paid.json`）、计费模式（`payg`、`subscription`、`free`）及旧版 `gcp-llm-bridge` 数据导入（`migrate-usage-cli.mjs`），见 [用量统计与费用估算](docs/zh-CN/configuration.md#4-用量统计与费用估算)。

## 文档导航

- [配置与路由](docs/zh-CN/configuration.md) · [部署与运维](docs/zh-CN/operations.md) · [Codex / Codex CLI 接入](docs/zh-CN/codex_config.md) · [CC Switch 接入](docs/zh-CN/cc-switch.md) · [English](README.md)

## 许可证

[MIT](LICENSE)
