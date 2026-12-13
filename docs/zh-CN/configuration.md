# 配置说明

[English](../en/configuration.md) | 简体中文

在项目根目录创建并编辑 `.env`。Docker Compose 以 raw 格式将配置注入容器。

下文命令使用默认的镜像拉取配置；使用 `compose.build.yaml` 本地构建时，在 `docker compose` 后加上 `-f compose.build.yaml`。

## 创建配置

首次配置时，复制示例并设置文件权限；已有 `.env` 时直接编辑现有文件：

```bash
cp .env.example .env
chmod 600 .env
```

默认示例使用 Vertex。填写 `BRIDGE_API_KEY`、`GOOGLE_API_KEY_1` 和 `GOOGLE_PROJECT_ID_1` 后，Bridge 会生成上游地址。可按需调整端口、发布地址和模型目录。

## 两把密钥

| 变量 | 用途 |
| --- | --- |
| `BRIDGE_API_KEY` | 客户端发给 Bridge 的 Bearer Key，至少 24 字符，与服务端完全一致（可自定义） |
| `BRIDGE_API_KEY_<数字>` | 多客户端可按编号逐行配置，例如 `BRIDGE_API_KEY_1`、`BRIDGE_API_KEY_2`；校验规则与 `BRIDGE_API_KEY` 相同 |
| `GOOGLE_API_KEY_<编号>` | 对应 Google 上游的服务端凭据，仅放入 `x-goog-api-key` |

将 `BRIDGE_API_KEY` 设置为独立的随机字符串，并在客户端填写相同值。两把密钥必须不同。Bridge 校验客户端认证后，仅向 Google 发送服务端配置的 Key。

### 每行一把客户端 Key

需要给多个客户端分配独立 Key 时，可在 `.env` 中配置：

```dotenv
BRIDGE_API_KEY_1=replace-me-with-first-independent-random-key
BRIDGE_API_KEY_2=replace-me-with-second-independent-random-key
BRIDGE_API_KEY_3=replace-me-with-third-independent-random-key
```

将示例值替换为真实随机 Key，每把至少 24 字符，且均不能等于任何上游的 Google Key。客户端填写分配给自己的那一把 Key。编号允许跳号，重复的 Key 自动去重。

原来的 `BRIDGE_API_KEY` 继续有效，也可与编号 Key 同时配置；至少需要配置一把。只使用编号 Key 时，删除或注释原来的 `BRIDGE_API_KEY` 行；不要保留空值或占位值，任何已配置的无效 Key 都会导致启动失败。

默认所有 Key 共用第一个 Google 上游，也可以按 Key 分配其他上游。Responses 工具调用状态使用请求所匹配的 Key 加密，同一会话应持续使用同一把 Key。切换 Key 后需要新建会话。新增、修改或移除 Key 后，重新创建容器使配置生效。

```bash
docker compose up -d --force-recreate
```

移除某把 Key 后，该 Key 的后续请求返回 401，其他 Key 仍可使用。

### 按 Key 限制模型

在对应 Key 后增加 `_MODELS`，用逗号分隔允许访问的完整模型 ID：

```dotenv
BRIDGE_API_KEY_1=replace-me-with-first-independent-random-key
BRIDGE_API_KEY_1_MODELS=google/gemini-4-argon,google/gemini-3.8-flash
BRIDGE_API_KEY_2=replace-me-with-second-independent-random-key
BRIDGE_API_KEY_2_MODELS=google/gemini-4-hydrogen
```

原来的单 Key 配置使用 `BRIDGE_API_KEY_MODELS`。未设置 `_MODELS` 时，该 Key 保持原有的模型访问权限；设置后只允许列表中的模型，精确匹配 ID，不支持通配符。空列表、非法模型 ID、没有对应 Key 的模型配置，以及同一把 Key 配置不同权限，都会导致启动失败。

`/v1/chat/completions`、`/v1/responses`（包括流式请求）、`/v1/alpha/search`、`/v1/embeddings`（兼容 `/v1/embedding`）均检查权限。越权请求在访问 Google 之前返回 HTTP 403，错误码为 `model_not_allowed`，`param` 为 `model`。`/v1/models` 和 `/v1/codex/models` 按该 Key 的权限过滤目录。

`AVAILABLE_MODELS` 仍只控制展示目录；受限 Key 看到的目录是展示列表与其白名单的交集。白名单中的模型即使不在展示列表中，也可通过完整 ID 调用，实际可用性取决于 Google 权限。

受限 Key 的 Chat Completions 请求先读取并检查正文，再将原始字节转发。支持 JSON 以及 gzip、deflate、Brotli 压缩，原始正文和解压后的正文各限制为 64 MiB；响应仍按流式转发。未配置模型限制的 Key 保持原来的请求转发方式。修改权限后需重新创建容器。

## 按 Bridge Key 分配 Google 上游

每把 Bridge Key 通过 `_UPSTREAM` 选择主上游，未指定时使用上游 1。所有上游使用同一套编号变量。下面的示例将默认客户端分配给 Vertex，并预留上游 3。

```dotenv
GOOGLE_API_TYPE_1=vertex
GOOGLE_PROJECT_ID_1=YOUR_PROJECT_ID
GOOGLE_API_KEY_1=<第一把 Google API Key>
BRIDGE_API_KEY_UPSTREAM=1

# GOOGLE_API_TYPE_3=vertex
# GOOGLE_PROJECT_ID_3=
# GOOGLE_API_KEY_3=
```

必须配置上游 1，后续编号可以跳号。启用上游 3 时，取消所需行的注释并填写实际值。Vertex 需要项目 ID 和密钥，AI Studio 则设置 `GOOGLE_API_TYPE_3=ai-studio`、填写 `GOOGLE_API_KEY_3`，项目 ID 行可继续保留注释。将目标客户端的 `_UPSTREAM` 或 `_FALLBACK_UPSTREAM` 设为 `3` 并重新创建容器。新增上游不会自动分配流量。

主客户端使用 `BRIDGE_API_KEY_UPSTREAM`，其他客户端使用 `BRIDGE_API_KEY_<编号>_UPSTREAM`。客户端编号和上游编号相互独立。配置不完整、引用不存在的上游、同一把 Bridge Key 绑定不同上游均会导致启动失败。

Vertex 支持聊天、Responses、独立搜索和向量请求。Bridge 根据项目 ID 生成 Google 地址，Vertex 向量请求使用 `EMBEDDING_LOCATION`。默认不切换上游。白名单和用量统计仍按原 Bridge Key 生效，切换项目后沿用历史用量。

### 为 Vertex 对话配置 AI Studio 备用上游

将上游 3 配置为 AI Studio，保留三个客户端的主上游 1 和各自的模型白名单。

```dotenv
GOOGLE_API_TYPE_3=ai-studio
GOOGLE_API_KEY_3=<AI Studio Key>
BRIDGE_API_KEY_FALLBACK_UPSTREAM=3
BRIDGE_API_KEY_1_FALLBACK_UPSTREAM=3
BRIDGE_API_KEY_2_FALLBACK_UPSTREAM=3
```

只有主上游在输出前返回 HTTP 401、403 或 429 时，Bridge 才用备用上游重试一次。每个新请求仍从主上游开始。Bridge 本地拒绝、超时、网络错误、其他状态码和已开始的流式响应均不触发切换。

- Chat 和 Responses 仅对 `google/gemini-4-hydrogen`、`google/gemini-4-neon`、`google/gemini-4-carbon` 重试原模型。调用 [AI Studio 兼容接口](https://ai.google.dev/gemini-api/docs/openai)时去掉模型的 `google/` 前缀。DeepSeek、GLM 及其他模型保留主上游错误。
- 独立搜索按实际执行的搜索模型判断。设置 `SEARCH_MODEL=google/gemini-4-hydrogen` 后，即使由 DeepSeek 发起，也会用 Hydrogen 在备用上游执行 [Google Search](https://ai.google.dev/gemini-api/docs/google-search) 并校验搜索依据。
- 对话内嵌的 `web_search_options` 无法直接转发到备用聊天接口，这类请求保留主上游错误。Codex 请使用独立搜索。

### 为向量客户端指定 AI Studio 上游

下面的配置只为 `literature-lab` 开放两款 Gemini 向量模型，每个新请求优先使用上游 3，访问受限时使用上游 2。AI Studio 使用 Key 关联的项目，`GOOGLE_PROJECT_ID_2` 可留作备注，不能用它改变实际计费项目。其他客户端需要单独配置才会使用 AI Studio。

```dotenv
GOOGLE_API_TYPE_2=ai-studio
GOOGLE_API_KEY_2=<备用 AI Studio Key>
GOOGLE_API_TYPE_3=ai-studio
GOOGLE_API_KEY_3=<主 AI Studio Key>
BRIDGE_API_KEY_3=<单独生成的至少24字符密钥>
BRIDGE_API_KEY_3_NAME=literature-lab
BRIDGE_API_KEY_3_UPSTREAM=3
BRIDGE_API_KEY_3_FALLBACK_UPSTREAM=2
BRIDGE_API_KEY_3_MODELS=google/gemini-embedding-001,google/gemini-embedding-2
```

将这两个完整模型 ID 追加到原有的 `AVAILABLE_MODELS` 后，客户端就可以在目录中看到它们。当 AI Studio 是主上游时，Bridge 仅开放这两款 Gemini 向量模型，其他模型及聊天、Responses、独立搜索请求会在本地返回 403。升级时需将旧的 `_GEMINI_EMBEDDING_UPSTREAM` 替换为 `_UPSTREAM`，保留旧变量会导致启动失败。

向量请求的备用上游可选，主备必须配置不同的 AI Studio Key。仅当主上游在 `countTokens` 或 `embedContent` 返回 HTTP 401、403 或 429 时，Bridge 才用备用上游重试被拒绝的那一步。当前批次剩余文本继续走备用上游，已经完成的向量和计数不会重发。每个新请求重新优先使用主上游。备用上游失败时直接返回错误。Bridge 本地拒绝、其他 HTTP 状态、网络故障和超时都不会触发切换。

日志中的 `upstream_id` 表示最后使用的上游。切换时还会记录原上游 `fallback_from`、触发状态码 `fallback_status` 和操作 `fallback_action`。用量仍按客户端 Key 和模型汇总。

## 向量接口

`POST /v1/embeddings` 返回 OpenAI Embeddings 格式，`POST /v1/embedding` 是相同行为的兼容路径。Vertex 使用区域 `:predict` 接口，默认区域为 `us-central1`。AI Studio 使用 `generativelanguage.googleapis.com` 的 `:embedContent` 接口。

| 模型 ID | 默认／最大维度 |
| --- | --- |
| `google/gemini-embedding-001` | 3072 |
| `google/gemini-embedding-2`（仅 AI Studio） | 3072 |
| `google/text-multilingual-embedding-002` | 768 |
| `google/text-embedding-005` | 768 |

上表列出接口支持的模型，实际权限由每把 Key 的 `_MODELS` 白名单决定。请求可以省略 `google/` 前缀，权限校验、响应模型 ID 和统计均使用完整 ID。加入 `AVAILABLE_MODELS` 的向量模型会按权限显示在 `/v1/models` 中，不会加入 Codex 对话模型目录。

```bash
curl http://BRIDGE_HOST:4000/v1/embeddings \
  -H "Authorization: Bearer $LITERATURE_LAB_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"google/gemini-embedding-001","input":["第一篇文献摘要","第二篇文献摘要"],"dimensions":768,"encoding_format":"float"}'
```

`input` 支持单条非空文本或 1–32 条非空文本数组，不接受预分词 Token 数组。`dimensions` 为 1 到模型最大维度的整数；省略时使用默认维度。`encoding_format` 默认为 `float`，也支持 `base64`（float32、小端编码）；可接受字符串 `user`，不转发给 Google。暂不提供额外任务类型参数，使用上游默认值。

Bridge 按文本顺序逐条请求 Google，返回 `object: "list"`、`model`、有序 `data` 和汇总的 `usage.prompt_tokens`／`usage.total_tokens`。仅在满足上述备用上游条件时重试一次。任一条最终失败则返回错误并停止后续调用，已报告的 Token 仍计入该 Key 的用量。输入超过上游长度限制时返回错误，不自动截断。请求和上游响应的正文限制均为 64 MiB，仅接受未压缩 JSON。统计查询与现有日期／月份／小时筛选通用。

当前费用表尚未配置这些向量模型的价格，费用脚本会保留 Token 并将其标记为未定价，不会按零费用处理。

AI Studio 每条文本先用 `:countTokens` 校验长度，001 限 2048 Token，第二代限 8192 Token。向量响应优先采用 `usageMetadata.promptTokenCount`，缺失时使用 Google 返回的预检计数。仅预检成功不会计入向量 Token。文本按原样发送，第二代的检索指令由客户端放进输入文本。切换模型版本时应分别建立索引。参考 [Google 向量接口文档](https://ai.google.dev/gemini-api/docs/embeddings)。

## 环境变量

| 变量 | 默认值或含义 |
| --- | --- |
| `BRIDGE_IMAGE` | 默认 `ghcr.io/zexindai/gcp-llm-bridge:latest`，可指定发布版本；仅用于默认 Compose 的镜像选择 |
| `PORT` | `4000`，容器和宿主机使用相同端口 |
| `BIND_IP` | Compose 默认为 `127.0.0.1`；仅控制宿主机端口发布地址 |
| `GOOGLE_API_TYPE_<编号>` | `vertex`（默认）或 `ai-studio` |
| `GOOGLE_PROJECT_ID_<编号>` | Vertex 必填，AI Studio 忽略 |
| `GOOGLE_API_KEY_<编号>` | 每个已启用上游的 Google API Key |
| `BRIDGE_API_KEY[_<编号>]_UPSTREAM` | 客户端选择的主上游编号，默认 `1` |
| `BRIDGE_API_KEY[_<编号>]_FALLBACK_UPSTREAM` | 访问受限时使用的备用 AI Studio 上游编号，默认不启用 |
| `EMBEDDING_LOCATION` | `us-central1`，向量 `:predict` 接口的 Google Cloud 区域，项目和凭据由当前 Bridge Key 对应的上游决定 |
| `CODEX_MODELS_FILE` | `./config/codex/models.json`；Compose 只读挂载的宿主机 Codex 模型目录，相对于项目根目录 |
| `AVAILABLE_MODELS` | 逗号分隔的 `publisher/model` 展示列表；未设置时只展示 Argon |
| `SEARCH_MODEL` | 可选，`/v1/alpha/search` 专用模型，例如 `google/gemini-4-hydrogen`；未设置时使用请求中的模型 |
| `BRIDGE_API_KEY_NAME`、`BRIDGE_API_KEY_<数字>_NAME` | 可选，统计及日志中的显示名称，1–64 字符；未设置时使用变量名 |
| `USAGE_DB` | `data/usage.sqlite`；SQLite 用量数据库路径，Docker 中默认位于 `/app/data` 持久卷 |
| `USAGE_DATA_DIR` | 默认使用 Docker 命名卷 `bridge-usage`；设为宿主机目录路径时改为绑定挂载到容器 `/app/data`（仅用于 Compose） |
| `USAGE_TIMEZONE` | `UTC`；每日统计的时区，例如 `Europe/Paris`，已有数据库的时区须保持一致 |
| `CONNECT_TIMEOUT_MS` | `10000`，包含 DNS 和 TLS 连接建立 |
| `IDLE_TIMEOUT_MS` | `600000`，上游空闲时限，不是整次生成的总时限 |

容器内监听 `0.0.0.0`。`BIND_IP` 仅控制 Compose 向宿主机发布端口的地址：本机访问使用 `127.0.0.1`，局域网访问填写宿主机的局域网 IP。

## 用量统计

统计从启用功能时开始，不回填此前历史。每把 Key 可设置独立显示名称：

```dotenv
BRIDGE_API_KEY_NAME=selfuse
BRIDGE_API_KEY_1_NAME=xbw
BRIDGE_API_KEY_2_NAME=ssy
USAGE_DB=data/usage.sqlite
USAGE_TIMEZONE=Europe/Paris
```

客户端使用自己的 Bearer Key 请求以下接口，只能看到该 Key 的统计：

| 请求 | 范围 |
| --- | --- |
| `GET /v1/usage` | 全部累计 |
| `GET /v1/usage?date=2026-11-24` | 指定日期，按 `USAGE_TIMEZONE` 划分 |
| `GET /v1/usage?month=2026-11` | 指定月份 |
| `GET /v1/usage?hour=2026-11-24T16` | 指定本地小时，16:00–17:00；使用 `USAGE_TIMEZONE` |

返回 `totals`、`daily`、`models`、`routes`，均包含 `token_breakdown` 三项分组：

| 分组字段 | 展示 | 含义 |
| --- | --- | --- |
| `token_breakdown.input_tokens` | 输入 | 上游输入总量扣除缓存命中 |
| `token_breakdown.cached_input_tokens` | 缓存命中 | 上游报告的缓存输入 token |
| `token_breakdown.output_tokens` | 输出 | 回复及思考 token，已包含的思考不重复计算 |

原始 `input_tokens`、`output_tokens`、`total_tokens`、`cached_input_tokens`、`reasoning_output_tokens` 仍保留，用于核对上游报告；`output_tokens_with_reasoning` 是合并思考后的输出量。Gemini 可能单列思考 token，查询使用总量差额和已报告的思考量判断需要补入的部分；不会将其他未知差额当成输出。参见 [Google 用量字段说明](https://docs.cloud.google.com/gemini-enterprise-agent-platform/reference/rest/v1/GenerateContentResponse)。历史数据自动按同一规则展示，无需重置数据库。独立搜索按实际执行的 `SEARCH_MODEL` 计入模型统计。

另外保留请求数、成功／失败／中断数、上游请求次数及 usage 报告次数。

仅统计已认证的生成、搜索和向量入口。健康检查、模型目录、统计查询和无法归属 Key 的认证失败不计入。403 等本地拒绝计为失败请求，上游请求数为零。HTTP 200 的流式响应若发生已检测到的故障或取消，也计为失败。已经收到的 usage 即使随后搜索校验失败，也会累计。Vertex 向量使用 `statistics.token_count`，AI Studio 计数见[向量接口](#向量接口)。向量的缓存命中与输出均为零。批量调用在请求数和上游请求数中各计一次，Token 汇总各条文本，失败或取消保留此前已经报告的用量。

token 只使用上游实际返回的 usage，不按字数估算。没有 usage 的上游请求体现在 `requests_without_usage` 中，token 合计仅覆盖已报告的用量。原始 Chat Completions 流式客户端需请求 `stream_options.include_usage=true` 才能获得上游报告；原始响应的 usage 检查有内存上限（单个 JSON／SSE 事件 4 MiB，解压后累计 64 MiB），超限或不支持的编码会跳过检查并保留原样转发。Responses 转换入口会主动请求流式 usage。

服务器端可查看全部当前 Key，无需在网络接口开放管理员权限：

```bash
docker compose exec gcp-llm-bridge node src/usage-cli.mjs
docker compose exec gcp-llm-bridge node src/usage-cli.mjs --month 2026-11
docker compose exec gcp-llm-bridge node src/usage-cli.mjs --date 2026-11-24
docker compose exec gcp-llm-bridge node src/usage-cli.mjs --hour 2026-11-24T16
docker compose exec gcp-llm-bridge node src/usage-cli.mjs --json
```

默认以“输入、缓存命中、输出”三列展示每把 Key 的 token；`--json` 返回含原始字段、三项分组及详细分类的 JSON，可与 `--date` 或 `--month` 同用。本地源码模式也可执行 `node --env-file=.env src/usage-cli.mjs`。查询不会增加用量计数。

小时统计从 `hourly_coverage.started_at` 开始单独记录，不能从之前的日汇总还原。按小时查询若覆盖启用前时段，`hourly_coverage.complete` 为 `false`，命令行会提示“该小时历史不完整”；返回零只表示没有该小时的已记录部分，不能据此认定历史没有消耗。默认日／月／累计仍包含全部旧数据，`hourly_legacy_requests` 表示其中未分配到小时的历史请求数。

请求整体归属到结束时刻所在的本地小时，日和小时计数在同一事务中写入。JSON 的 `hourly` 数组提供 UTC 起点 `hour`、含偏移的 `local_hour` 以及各项计数。夏令时回拨产生两个相同本地小时：不带偏移的 `2026-10-25T02` 查询两个小时的合计，`2026-10-25T02+02:00` 和 `2026-10-25T02+01:00` 可分别查询。URL 中的 `+` 需编码为 `%2B`。日期、月份、小时筛选不能同时使用。

### 按 Key 和模型查询 token 及费用

在宿主机项目根目录执行，无需安装 Python 第三方库或重启服务：

```bash
python3 -B script/query_usage_cost.py
python3 -B script/query_usage_cost.py --month 2026-11
python3 -B script/query_usage_cost.py --date 2026-11-24 --key selfuse
python3 -B script/query_usage_cost.py --hour 2026-11-24T16 --key selfuse
python3 -B script/query_usage_cost.py --model google/gemini-4-hydrogen --nonzero
python3 -B script/query_usage_cost.py --json
```

脚本通过 Docker 在现有容器中以只读事务查询统计数据库，默认容器名为 `gcp-llm-bridge`；可用 `--container NAME` 或 `BRIDGE_CONTAINER` 指定其他容器。需要宿主机具有 Docker 访问权限。查询不发送模型请求，也不计入用量。

每行展示 Key、模型、输入／缓存命中／输出 token、三项费用及合计，并提供每把 Key 和全部 Key 的费用汇总。默认包括当前白名单中的零用量模型及历史模型；`--nonzero` 只隐藏零 token 行，不改变汇总。`--key` 接受显示名称或环境变量名。JSON 金额为精确十进制字符串，便于其他程序读取。`--hour` 使用数据库时区，可附加 UTC 偏移；历史不完整时，费用也仅覆盖启用小时统计后的已记录部分。

费用公式为 `(输入 × 输入单价 + 缓存命中 × 缓存单价 + 输出 × 输出单价) / 1,000,000`。内置价格文件为 [gcp-global-standard.json](../../config/pricing/gcp-global-standard.json)，按 2026-11-24 核对的 GCP Global Standard 美元价格估算，覆盖 Neon、Hydrogen、Carbon、Argon、DeepSeek v4.1 Flash 和 GLM 5.2；Google 模型和合作模型的来源链接均保存在文件中。按数据库统计日匹配价格区间，再汇总，包含 Carbon／Argon 已公布的 2026-12-01 调价。促销价按公开优惠计算，实际返还资格以账户账单为准。

可通过 `--prices /path/to/prices.json` 替换价格表；价格不会自动联网更新。文件中的 `from` 为生效日（含），`until` 为失效日（不含），各模型价格区间不得重叠。单价字段 `input`、`cache_hit`、`output` 使用每百万 token 的美元价格。未知模型或日期缺少单价时显示“未定价”，JSON 的 `estimated_cost_usd` 为 `null`，同时保留 `known_cost_usd` 已知部分，不把未知费用按零元处理。未报告 token 的请求会另外提示；估算不含税费、额外搜索／工具费用、缓存写入／存储及账户专属抵扣，不等同于最终账单。

统计默认保存在名为 `bridge-usage` 的 Compose 卷，重启和重新创建容器均保留；不要执行 `down -v` 或删除此卷。如需直接保存在宿主机目录，可在 `.env` 中设置 `USAGE_DATA_DIR=/path/to/data`（容器内运行用户 `node` 的 UID/GID 为 `1000:1000`，目录建议设为 `700` 权限）。数据库只保存 Key 的稳定摘要与计数，不保存真实密钥、消息或回复内容。互换 Key 的变量名、修改显示名称后，历史统计仍跟随密钥本身；更换为全新密钥则从零开始。统计是 Bridge 观察到的实际报告，不等同于 Google 账单。

## 独立搜索模型

对话模型与搜索执行模型可以分开配置。在 `.env` 中设置：

```dotenv
SEARCH_MODEL=google/gemini-4-hydrogen
```

此配置只替换 `/v1/alpha/search` 的上游模型。客户端可以继续使用 DeepSeek 等模型对话，搜索由 Hydrogen 执行，搜索结果由 Codex 交回对话模型。请求中的原模型和实际搜索模型都必须在该 Key 的白名单内，否则在访问 Google 前返回 403。普通 `/v1/responses` 和 `/v1/chat/completions` 的模型不受此配置影响，包括其中内嵌的搜索工具。

未设置 `SEARCH_MODEL` 时保留原有行为，独立搜索使用请求中的模型；空值或非法模型 ID 会导致启动失败。日志的 `model` 记录请求模型，`search_model` 记录替换后的搜索模型。修改配置后需重新创建容器。

## 自定义端口

修改 `.env` 中的 `PORT`，例如将默认的 `4000` 改为 `5000`：

```dotenv
PORT=5000
```

重新创建容器使配置生效：

```bash
docker compose up -d --force-recreate
```

当前 Compose 会同时将宿主机端口和容器端口改为 `5000`，无需编辑 `compose.yaml`。健康检查地址也改为 `http://BRIDGE_HOST:5000/healthz`，其中 `BRIDGE_HOST` 为客户端可访问的宿主机地址。

- **CC Switch 直连 Bridge**：将完整请求地址改为 `http://BRIDGE_HOST:5000/v1/chat/completions`。
- **Responses 客户端**：将 base URL 改为 `http://BRIDGE_HOST:5000/v1`；完整接口地址为 `http://BRIDGE_HOST:5000/v1/responses`。
- **通过 Nginx 域名连接**：将 Nginx 配置中的 `proxy_pass` 端口改为 `5000`，按 [部署与 Nginx](operations.md#nginx-域名配置) 安装更新后的配置、检查并重新加载；CC Switch 的域名请求地址保持不变。

## 上游地址

Bridge 自动生成 Google HTTPS 地址。Vertex 聊天使用 `aiplatform.googleapis.com` 下的 `/v1/projects/<项目 ID>/locations/global/endpoints/openapi/chat/completions`，向量请求按类型使用[向量接口](#向量接口)中的地址。

原有的 `GOOGLE_API_KEY` 和 `UPSTREAM_URL` 组合仍可作为 Vertex 上游 1 使用。迁移时将密钥改名为 `GOOGLE_API_KEY_1`，把旧 URL 中的项目 ID 填入 `GOOGLE_PROJECT_ID_1`，设置 `GOOGLE_API_TYPE_1=vertex` 并删除旧 URL。新旧上游 1 配置同时存在会导致启动失败。

## 模型目录

[docs/models.txt](../models.txt) 和 `.env.example` 提供模型目录示例。实际展示列表由 `.env` 中的 `AVAILABLE_MODELS` 决定，多个模型 ID 用逗号分隔，例如：

```dotenv
AVAILABLE_MODELS=google/gemini-4-argon,google/gemini-3.8-flash
```

修改 `docs/models.txt` 不会自动更新运行配置。

`GET /v1/models` 从 `AVAILABLE_MODELS` 生成 OpenAI models 格式，`owned_by` 使用 publisher 前缀。这个目录：

- 不实时查询 Google 权限。
- 目录本身不限制正文使用其他模型 ID；按 Key 配置的 `_MODELS` 白名单会在请求入口强制检查。

`GET /v1/codex/models` 是额外的 Codex 能力目录接口，返回模型 JSON 中的定义与 `AVAILABLE_MODELS` 的交集。项目提供 Argon、Hydrogen、Carbon、DeepSeek v4.1 Flash、GLM 5.2、Gemini 4 Neon 的定义。它与 `/v1/models` 的格式和用途不同，客户端配置参考 [config.toml.example](../../config/codex/config.toml.example)。

Compose 从 `.env` 的 `CODEX_MODELS_FILE` 读取模型目录文件路径，并只读挂载到容器的 `/app/config/codex/models.json`：

```dotenv
CODEX_MODELS_FILE=./config/codex/models.json
```

修改 JSON 内容后重启 Bridge 即可；修改文件路径后需重新创建容器以更新挂载。直接运行 `npm start` 时读取项目的 `config/codex/models.json`，这个变量仅供 Compose 使用。

## 应用修改

修改 `.env` 后，需重新创建容器；普通 restart 不会重新注入环境变量：

```bash
docker compose up -d --force-recreate
```

修改 Bridge Key 后，还需同步客户端保存的 Key。
