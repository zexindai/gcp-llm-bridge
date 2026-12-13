# GCP LLM Bridge for Codex

[English](README.md) | 简体中文

轻量的 Google Cloud Agent Platform（原 Vertex AI）认证代理，基于 Node.js 24。
提供 Chat Completions 原始转发（适配CC Switch），以及兼容 Responses API 的协议转换入口（替换Codex配置文件）。
支持以下三种路由：
```text
Codex → Bridge /v1/responses（协议转换、认证转接）→ Google Cloud
Codex → CC Switch（协议转换）→ Bridge /v1/chat/completions（认证转接）→ Google Cloud
Codex → CC Switch（聚合转发）→ Bridge /v1/responses（协议转换、认证转接）→ Google Cloud
```

当前使用的 CC Switch Codex Chat Completions 路由默认通过 `Authorization: Bearer <API Key>` 发送密钥，但本项目使用的 Google 静态 Key 需要放在 `x-goog-api-key` 中。CC Switch 将这些认证头列为受保护字段，自定义配置无法覆盖，因此需要 Bridge 完成认证头适配。

Bridge 校验客户端的 `BRIDGE_API_KEY`，移除客户端认证，使用该客户端上游的 `GOOGLE_API_KEY_<编号>` 设置 `x-goog-api-key`，再向 Google 转发请求。`/v1/chat/completions` 按原始字节转发正文，`/v1/responses` 在 Bridge 内转换请求、响应和 SSE 事件。使用 CC Switch 的 Chat Completions 路由时，仍由 CC Switch 转换协议。

## 快速开始

需要 Docker Compose 2.30.0 或更新版本。预构建镜像的部署方式见 [部署说明](docs/zh-CN/operations.md#使用预构建镜像)。

Windows 用户建议使用 Docker Desktop，启用 WSL 2 引擎并使用 Linux 容器模式。

1. 复制 `.env.example` 为 `.env`，将文件权限设为 `600`。按默认 Vertex 示例填写 `GOOGLE_PROJECT_ID_1`、`GOOGLE_API_KEY_1` 和独立的 `BRIDGE_API_KEY`。Bridge 自动生成上游地址。默认仅发布在回环地址，局域网访问需将 `BIND_IP` 调整为宿主机的局域网 IP。
2. 拉取镜像并启动：

   ```bash
   docker compose up -d
   ```

3. 检查服务状态；修改过 `BIND_IP` 时替换下方地址：

   ```bash
   curl --fail http://127.0.0.1:4000/healthz
   ```

4. 根据使用方式，参考 [Codex / Codex CLI 直接接入](docs/zh-CN/codex_config.md) 或 [CC Switch 接入](docs/zh-CN/cc-switch.md) 完成配置。
5. 配置 [Nginx 反向代理](docs/zh-CN/operations.md#nginx-域名配置)（可选）。

默认拉取 `ghcr.io/zexindai/gcp-llm-bridge:latest`，可在 `.env` 中通过 `BRIDGE_IMAGE` 指定版本或其他镜像。需要从源码构建时，见 [本地构建](docs/zh-CN/operations.md#本地构建)。

## 接口与密钥

| 接口 | 认证 | 行为 |
| --- | --- | --- |
| `GET /healthz` | 无 | 本地健康检查 |
| `GET /v1/models` | Bridge Bearer Key | 返回配置的模型目录 |
| `GET /v1/usage` | Bridge Bearer Key | 返回当前 Key 的请求、token 和每日／模型／入口用量统计 |
| `GET /v1/codex/models` | Bridge Bearer Key | 返回配置的 Codex 能力目录（当前包含 6 款模型，按 Key 权限过滤），供 model_catalog_url 使用 |
| `POST /v1/chat/completions` | Bridge Bearer Key | 向固定 Google 上游转发 |
| `POST /v1/responses` | Bridge Bearer Key | 转换为 Chat Completions 请求，返回 Responses JSON 或 SSE |
| `POST /v1/alpha/search` | Bridge Bearer Key | Codex 独立搜索，使用 GCP Google Search，返回摘要和来源 |
| `POST /v1/embeddings` | Bridge Bearer Key | OpenAI 格式文本向量，支持批量、维度设置和 Base64；兼容 `/v1/embedding` |

- 客户端填写服务端配置的一把 Bridge Key，至少 24 个字符。支持原来的 `BRIDGE_API_KEY`，也支持每行一把的 `BRIDGE_API_KEY_1`、`BRIDGE_API_KEY_2` 等编号配置，见 [多 Key 配置](docs/zh-CN/configuration.md#每行一把客户端-key)。
- 可用 `BRIDGE_API_KEY_1_MODELS` 等配置每把 Key 的模型白名单；越权请求返回 403，模型目录也按权限过滤，见 [按 Key 限制模型](docs/zh-CN/configuration.md#按-key-限制模型)。
- 每把 Key 可通过 `/v1/usage` 查询自己的用量；统计默认保存在 Docker 持久卷中（也可通过 `USAGE_DATA_DIR` 绑定挂载到宿主机目录），服务器可汇总查看所有 Key，见 [用量统计](docs/zh-CN/configuration.md#用量统计)。
- 宿主机运行 `python3 -B script/query_usage_cost.py`，可按 Key、模型查询三项 token 及对应估算费用，支持日期、月份、小时（`--hour 2026-11-24T16`）筛选和 JSON 导出。
- 默认使用上游 1。可[按 Bridge Key 分配 Google 上游](docs/zh-CN/configuration.md#按-bridge-key-分配-google-上游)，为不同客户端指定 Vertex 项目或 AI Studio Key；Google Key 仅供服务端使用，须与所有 Bridge Key 不同。
- 支持使用 AI Studio Key（`GOOGLE_API_TYPE_<编号>=ai-studio`，无需项目 ID）：可作为 [Vertex 对话与独立搜索的备用上游](docs/zh-CN/configuration.md#为-vertex-对话配置-ai-studio-备用上游)（`_FALLBACK_UPSTREAM`，主上游输出前返回 401/403/429 时对 `gemini-4-hydrogen` / `neon` / `carbon` 及独立搜索重试一次），或作为[向量客户端的主/备上游](docs/zh-CN/configuration.md#为向量客户端指定-ai-studio-上游)（仅开放 `google/gemini-embedding-001` 与 `google/gemini-embedding-2`，不作为对话主上游；Vertex 保留两款 Text Embedding 模型，见[向量接口](docs/zh-CN/configuration.md#向量接口)）。
- Responses 入口支持文本、图片、函数工具、`apply_patch`、推理文本及流式事件，采用完整历史回传的无状态方式；`/v1/responses`（含流式）与 `/v1/alpha/search` 单次响应的 `usage.output_tokens` 按 OpenAI Responses 口径合并了单列上报的思考 token，并与 `/v1/usage` 汇总统计一致；Codex 和 Codex CLI 的配置见 [直接接入指南](docs/zh-CN/codex_config.md)。

## 模型目录

当前示例目录包含以下 20 个模型，实际可用性取决于 Google 项目权限和上游支持：

```text
google/gemini-4-argon
google/gemini-4-hydrogen
google/gemini-4-carbon
google/gemini-4-neon
google/gemini-3.8-flash
google/gemini-3.7-flash
google/gemini-3.6-flash
google/gemini-3.5-flash
google/gemini-3.5-flash-lite
google/gemini-3.1-pro-preview
google/gemini-3.1-pro-preview-customtools
google/gemini-3.1-flash-lite
google/gemini-3-flash-preview
google/gemini-2.5-flash
xai/grok-4.20-reasoning
xai/grok-4.20-non-reasoning
deepseek-ai/deepseek-v4.1-flash-1017-maas
zai-org/glm-5.2-maas
openai/gpt-oss-120b-maas
google/gemma-4-26b-a4b-it-maas
```

## 文档

- [配置说明](docs/zh-CN/configuration.md) · [部署与 Nginx](docs/zh-CN/operations.md) · [CC Switch 接入](docs/zh-CN/cc-switch.md) · [Codex / Codex CLI 直接接入](docs/zh-CN/codex_config.md)

## 许可证

[MIT](LICENSE)
