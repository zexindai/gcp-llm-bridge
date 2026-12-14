# CC Switch 接入指南

[English](../en/cc-switch.md) | 简体中文

CC Switch 可按两种模式接入 `gateway`：使用 **Chat Completions** 模式接入 Google 模型（`/v1/chat/completions`），或使用 **Responses (native)** 模式同时接入 Google 与 `chatgpt/*` 订阅模型（`/v1`）。

## 1. OpenAI Chat Completions 模式（Google 模型）

适用于由 CC Switch 在客户端侧完成 Responses → Chat Completions 转换后交给 `gateway` 透传给 Google：

| CC Switch 字段 | 配置值 |
| --- | --- |
| 名称 | `LLM Bridge` |
| API Key | `.env` 中的客户端 `CLIENT_KEY_*` |
| API 请求地址 | `https://api.example.com/v1/chat/completions`（或 `http://BRIDGE_HOST:4000/v1/chat/completions`） |
| 实际请求模型 | 例如 `google/gemini-4-hydrogen`（或 `google/gemini-4-carbon`） |
| 上游格式 | `OpenAI Chat Completions` |
| 完整 URL | 开启 |

> 注：`siwc-responses`（`chatgpt/*`）上游不支持 `/v1/chat/completions`（会返回 `400 unsupported_protocol`），使用 ChatGPT 订阅模型请采用下方的 **Responses (native)** 模式。

## 2. Responses (native) 模式（Google + ChatGPT 订阅）

由 `gateway` 直接处理 Responses 请求：

| CC Switch 字段 | 配置值 |
| --- | --- |
| 名称 | `LLM Bridge` |
| API Key | `.env` 中的客户端 `CLIENT_KEY_*` |
| API 请求地址 | `https://api.example.com/v1`（或 `http://BRIDGE_HOST:4000/v1`） |
| 实际请求模型 | 例如 `google/gemini-4-hydrogen`，或 `GET /v1/models` 中的 `chatgpt/<slug>` |
| 上游格式 | `Responses (native)` |
| 保持官方 Fast 档位 | 关闭 |
| 完整 URL | 关闭 |

地址以 `/v1` 结尾时，客户端会自动拼接 `/responses`。所有模型均受 `config.json`（`clients` 段）对应 `client_id` 策略约束，越权模型将在访问上游前被本地拦截并返回 `403 model_not_allowed`。
