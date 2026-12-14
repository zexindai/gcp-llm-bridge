# Codex / Codex CLI 直接接入指南

[English](../en/codex_config.md) | 简体中文

Codex 桌面端与 Codex CLI 可通过 `gateway` 的 `/v1/responses` 接口直接接入（支持 Google 模型无状态翻译，也支持经过授权的 `chatgpt/*` 个人订阅模型原生直通）。

## 准备配置文件

将以下两个仓库文件放入 Codex 配置目录（Linux/macOS 为 `~/.codex/`，Windows 为 `%USERPROFILE%\.codex\`）：

- [config.toml.example](../../config/codex/config.toml.example) → 重命名为 `config.toml`
- [models.json](../../config/codex/models.json) → 保持文件名 `models.json`

如已有 `config.toml`，请先备份后合并以下顶层键与 `[model_providers.llm_bridge]` 段（顶层键须位于第一个 `[table]` 之前）：

```toml
model = "google/gemini-4-hydrogen"
model_provider = "llm_bridge"
model_reasoning_effort = "low"
model_reasoning_summary = "none"
model_catalog_json = "models.json"
web_search = "live"

[features]
standalone_web_search = true

[model_providers.llm_bridge]
name = "LLM Bridge"
base_url = "https://api.example.com/v1"
experimental_bearer_token = "REPLACE_WITH_CLIENT_KEY"
wire_api = "responses"
requires_openai_auth = false
supports_websockets = false
supports_standalone_web_search = true
stream_idle_timeout_ms = 630000

[model_providers.llm_bridge.capabilities]
remote_compaction = "unsupported"
external_web_access = true
```

将 `base_url` 改为你的 `https://你的域名/v1` 或 `http://BRIDGE_HOST:4000/v1`，将 `experimental_bearer_token` 替换为 `.env` 中对应的 `CLIENT_KEY_*`（**切勿填入 Google 上游 Key**）。注：`google/gemini-4-argon` 将于 `2026-12-15` 起停用并路由至 `google/gemini-4-carbon`，建议改选 `google/gemini-4-hydrogen`、`google/gemini-4-neon` 或 `google/gemini-4-carbon`。

## 搜索与多上游模型使用

- 使用 Google 模型且开启 `web_search = "live"` 时，独立联网搜索走 `POST /v1/alpha/search`。可在 `config.json` 的对应 `clients` 条目中配置 `"search_model": "google/gemini-4-hydrogen"`，使 DeepSeek / GLM 对话也能由 Hydrogen 代理搜索。
- 若该客户端在 `config.json` 中配置了 `allow_personal: true` 与 `model_prefix: "chatgpt/"`，通过 `GET /v1/models` 可查看已同步的 `chatgpt/<slug>` 模型并在 `/v1/responses` 直接调用。

## 启动核验

1. 确认 `curl --fail http://BRIDGE_HOST:4000/healthz` 返回 `{"status":"ok"}`。
2. 重启 Codex（以及后台残留的 `codex app-server` 守护进程）。
3. 新建对话测试短文本、只读文件工具（`apply_patch`）与实时搜索。

如更换了客户端 `CLIENT_KEY_*`，请在客户端开启新会话（`encrypted_content` 思考签名使用原客户端 Key 做 AES-256-GCM 绑定）。
