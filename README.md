# GiteeAI2API

[![Go](https://img.shields.io/badge/Go-1.24+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Docker](https://img.shields.io/badge/Docker-Ready-2496ED?logo=docker&logoColor=white)](./Dockerfile)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](./LICENSE)

将 **Gitee AI（模力方舟）** 图像生成接口适配为兼容 **OpenAI Images API（适配 `gpt-image-2` 协议规范）** 的轻量级高并发 API 网关，面向个人与团队管理自有访问令牌、统一鉴权、故障转移与用量统计。

> 架构与接口调用参考：[wu529778790/freeimg.shenzjd.com](https://github.com/wu529778790/freeimg.shenzjd.com)

---

## 界面预览

### 概览大盘（实时统计 + 24 小时 / 14 天趋势）

![概览大盘](./docs/screenshots/overview.png)

### 令牌池管理（批量导入、额度监控、状态检测）

![令牌池管理](./docs/screenshots/tokens.png)

<details>
<summary>查看更多页面截图（API 密钥管理 / 请求日志）</summary>

#### API 密钥管理

![API 密钥管理](./docs/screenshots/keys.png)

#### 请求日志

![请求日志](./docs/screenshots/logs.png)

</details>

---

## 核心特性

- **OpenAI Images API 深度兼容（模拟 `gpt-image-2`）**
  - `POST /v1/images/generations`：模型名默认原样透传给 Gitee AI（省略时用 `DEFAULT_MODEL`，默认 `z-image-turbo`）；默认不做别名映射，如需兼容 `gpt-image-2` / `dall-e-3` 等 OpenAI 模型名，在 `MODEL_MAP` 中显式配置，如 `gpt-image-2=z-image-turbo`。
  - 支持 `n`（1~10 并发生成）、`size`（`auto` 或 `WxH`，最大 **`2048×2048`**，超出报错拦截，自动 16 对齐）、`quality`（六档 `auto`/`low`/`medium`/`high`/`xhigh`/`max` → 推理步数 9/6/9/12/16/20）、`output_format`（`png`/`jpeg` 转码）、`output_compression`、`response_format`（`b64_json` / `url` 本地临时直链）、`stream=true`（OpenAI SSE 事件流）与 `usage` Token 估算。
  - 兼容扩展参数：`negative_prompt`、`num_inference_steps`、`guidance_scale`、`seed`。
  - `GET /v1/models`：返回可用模型列表，开箱接入各类 OpenAI 客户端与 SDK。
  - 图像编辑 `POST /v1/images/edits`（multipart）：`ASYNC_EDIT_MODELS` 中的 Qwen 等改图模型仍走上游异步任务接口（提交 → 轮询 → 取回图片），对下游返回同步响应。
  - **Real-ESRGAN 固定 4× 同步超分**：独立 `POST /v1/images/upscaling`，也兼容 `/v1/images/edits` 显式指定超分模型；单张文件或 URL，PNG/JPEG/WebP 输入，输出两边最大 `4096×4096`（输入两边最大 `1024×1024`），超限拒绝且不自动缩放，支持 `url` / `b64_json`，不伪造 `usage`。
  - 文生图、异步改图、同步超分模型按真实 target 分别路由；`MODEL_MAP` 中指向 `Real-ESRGAN` 的别名也识别为超分，不会误送文生图或 Qwen 异步入口。能力不匹配直接 `400 model_not_supported` / `model_capability_mismatch`（不消耗上游令牌）。
- **高并发令牌池与智能故障转移**
  - 最小在途数优先 + 轮询调度，支持单令牌并发上限与排队超时控制。
  - 一 token 对应一个账号，不新增账号聚合层。每日额度统计（默认 100 张/天，北京时间 0 点自动清零并恢复 `exhausted` 状态令牌）；上游受理即消费额度，令牌池“成功”计数表示上游接受，不等于最终图片结果成功。
  - 精细化错误分类：
    - `401` → 标记 `invalid`（失效），自动切换下一令牌；
    - 额度耗尽 → 标记 `exhausted`（次日自动恢复），自动切换下一令牌；
    - 上游受理前的 `429` 限流 / `5xx` / 网络抖动 → 短暂冷却（5~15s）并换令牌重试；受理后的轮询、下载、解码和转码失败不重新提交推理；
    - `400` / `422` 等参数或审核错误 → 直接返回，不浪费其他令牌额度。
- **内嵌单页管理后台（`/admin`）**
  - **概览大盘**：今日请求/成功率/平均耗时、令牌池健康度与剩余额度、在途并发、近 24 小时与近 14 天趋势图、模型/密钥/错误分布。
  - **令牌池管理**：批量导入（自动去重）、状态筛选、启用/禁用/改额度/重置/删除、单条与一键全量有效性检测（调用 `/models`，不消耗生图额度）。
  - **API 密钥管理**：创建/禁用/删除下游调用密钥（`sk-xxx`），同时兼容环境变量 `API_KEYS` 静态密钥。
  - **请求日志 / 在线测试 / 接口文档**：按状态分页查日志，文生图测试与独立「图像超分」页签互不混用模型和参数；超分支持单文件 / URL 互斥输入，展示真实输入 / 输出尺寸、预览及下载。
- **轻量高性能架构**
  - 纯 Go 单二进制部署（前端页面 `go:embed` 内嵌），零外部中间件依赖。
  - SQLite WAL 读写分离；令牌、密钥、启停等控制状态写入在数据库事务 commit 后才返回成功，失败显式反馈；遥测日志继续使用有界异步批量落盘，允许丢弃但提供丢弃/写入失败指标。

---

## 快速开始

### 方式一：Docker Compose（推荐）

```bash
git clone https://github.com/caiyaonan/giteeai2api.git
cd giteeai2api
cp .env.example .env
# 务必修改 .env 中的 ADMIN_PASSWORD
docker compose up -d --build
```

### 方式二：源码编译运行

需要 Go 1.24+：

```bash
cp .env.example .env
# 务必修改 .env 中的 ADMIN_PASSWORD
go build -trimpath -ldflags="-s -w" -o giteeai2api ./cmd/giteeai2api
./giteeai2api
```

---

## 首次使用

1. 浏览器访问管理后台：`http://localhost:8080/admin`（使用 `.env` 中设置的 `ADMIN_PASSWORD` 登录）。
2. 准备您本人合法持有的 Gitee AI（模力方舟）访问令牌：
   - **步骤 1**：登录 [Gitee AI（模力方舟）](https://ai.gitee.com/serverless-api)，进入顶部「**模型广场**」→ 左侧「**图像生成与处理**」→ 找到并点击 `z-image-turbo`。

     ![步骤1：进入模型广场选择 z-image-turbo](./docs/screenshots/token-step-1.jpg)

   - **步骤 2**：在右侧弹出的模型详情页中，点击「**在线体验**」。

     ![步骤2：点击在线体验](./docs/screenshots/token-step-2.jpg)

   - **步骤 3**：切换到「**API**」标签页，即可在右侧代码示例中看到并复制你的访问令牌（`api_key`）。令牌可用额度与计费策略以平台实时规则为准。

     ![步骤3：切换到 API 标签复制访问令牌](./docs/screenshots/token-step-3.jpg)
3. 在后台「**令牌池**」批量粘贴导入令牌，可点击「全部检测」确认有效。
4. 在后台「**API 密钥**」创建一个 `sk-xxx` 密钥，即可在任意支持 OpenAI Images API 的客户端中使用。

---

## API 接口文档

- **Base URL**：`http://localhost:8080/v1`
- **鉴权方式**：`Authorization: Bearer sk-your-key`（或 `x-api-key: sk-your-key`）
- **尺寸限制**：最大 **`2048×2048`**（由 `MAX_SIDE` 控制，单边最小 `256`，宽高任一超过 `2048` 直接返回 `400 invalid_value` 提示不支持超过；合法范围内宽高自动对齐 16 的倍数，宽高比不超过 `3:1`）

### 端点一览

| 方法与路径 | 状态 | 说明 |
| --- | --- | --- |
| `POST /v1/images/generations` | 支持 | 文生图（兼容 OpenAI `gpt-image-2` / `dall-e-3` 规范，支持 SSE 流式） |
| `GET /v1/models` | 支持 | 返回可用模型列表 |
| `POST /v1/images/edits` | 支持 | 图像编辑（`multipart/form-data`）：`image`（1~16 张）+ `prompt` + 可选 `mask`/`size`/`n`/`quality`；仅限 `ASYNC_EDIT_MODELS` 中的模型 |
| `GET /healthz` | 支持 | 健康检查，返回 `{"status":"ok","version":"...","commit":"..."}` |

### 文生图参数说明（`POST /v1/images/generations`）

| 参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `prompt` | string | **必填** | 画面描述提示词，支持中英文，最长 32000 字符 |
| `model` | string | `z-image-turbo` | 上游模型名，原样透传；省略时取 `DEFAULT_MODEL`。默认无别名映射，如需 OpenAI 风格模型名请在 `MODEL_MAP` 配置 |
| `size` | string | `1024x1024` | `auto` 或 `WxH`，最大 **`2048x2048`**。常用 2K 推荐：`2048x2048`、`2048x1536`、`1536x2048`、`2048x1360`、`1360x2048`、`2048x1152`、`1152x2048`；OpenAI 常用：`1024x1024`、`1536x1024`、`1024x1536` |
| `quality` | string | `medium` | `auto`/`standard` → `medium`（9 步）；`low`（6 步）；`high`/`hd`（12 步）；`xhigh`（16 步）；`max`（20 步） |
| `n` | int | `1` | 并发生成张数，范围 `1`~`10` |
| `response_format` | string | `b64_json` | `b64_json`（Base64 编码）或 `url`（本服务临时图片直链，按 `IMAGE_TTL_HOURS` 过期清理） |
| `output_format` | string | `png` | `png` 或 `jpeg`（支持自动转码）；`webp` 保留上游原格式 |
| `output_compression` | int | `90` | JPEG 压缩质量（`1`~`100`），仅 `output_format=jpeg` 生效 |
| `stream` | bool | `false` | 设为 `true` 时启用 SSE 流式返回，每完成一张立即推送 |
| `negative_prompt` | string | *(可选)* | 扩展参数：负面提示词 |
| `num_inference_steps` | int | *(可选)* | 扩展参数：显式指定推理步数（覆盖 `quality` 映射） |
| `guidance_scale` | float | *(可选)* | 扩展参数：引导系数（CFG） |
| `seed` | int64 | *(可选)* | 扩展参数：随机种子 |

### cURL 调用示例

```bash
curl http://localhost:8080/v1/images/generations \
  -H "Authorization: Bearer sk-your-key" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-image-2",
    "prompt": "一只戴着宇航员头盔的橘猫漂浮在太空中，电影级光影，超高清",
    "size": "2048x1536",
    "quality": "high",
    "output_format": "png",
    "n": 1
  }'
```

### 响应示例（JSON）

```json
{
  "created": 1763960000,
  "data": [
    {
      "b64_json": "iVBORw0KGgoAAAANSUhEUgAA...",
      "size": "2048x1536",
      "output_format": "png"
    }
  ],
  "background": "opaque",
  "output_format": "png",
  "quality": "high",
  "size": "2048x1536",
  "usage": {
    "input_tokens": 24,
    "input_tokens_details": {
      "text_tokens": 24,
      "image_tokens": 0
    },
    "output_tokens": 12480,
    "total_tokens": 12504
  }
}
```

响应顶层 `size` 从真实输出图片读取，不再回显请求尺寸；每个 `data` item 也携带真实 `size` 与实际 `output_format`，多张结果应优先读取 item 字段。

### Python（OpenAI SDK）

```python
import base64
from openai import OpenAI

client = OpenAI(
    base_url="http://localhost:8080/v1",
    api_key="sk-your-key",
)

resp = client.images.generate(
    model="gpt-image-2",
    prompt="赛博朋克雨夜街头，霓虹倒影，8K 写实",
    size="2048x2048",
    quality="medium",
    n=1,
)

with open("output.png", "wb") as f:
    f.write(base64.b64decode(resp.data[0].b64_json))
```

### Node.js（OpenAI SDK）

```js
import fs from "node:fs";
import OpenAI from "openai";

const client = new OpenAI({
  baseURL: "http://localhost:8080/v1",
  apiKey: "sk-your-key",
});

const resp = await client.images.generate({
  model: "gpt-image-2",
  prompt: "水彩风格的中国江南古镇清晨",
  size: "1536x2048",
  quality: "high",
});

fs.writeFileSync("output.png", Buffer.from(resp.data[0].b64_json, "base64"));
```

### 流式输出（`stream: true`）

传入 `"stream": true` 时以 SSE 返回，每生成完一张图立即推送事件（同时每 15 秒发送 `: ping` 保活）：

```text
event: image_generation.completed
data: {"type":"image_generation.completed","b64_json":"...","size":"1024x1024","quality":"medium","output_format":"png","usage":{...}}
```

### 同步图像超分（Real-ESRGAN，双入口）

原生入口为 `POST /v1/images/upscaling`，使用 `multipart/form-data`。这是固定 **4×** 的单图同步超分，不是文生图，不需要 prompt，也不提交 `n`、`stream`、`size`、`quality` 等生成参数。不要全局切换下游 Base URL 或 `UPSTREAM_BASE`：文生图、Qwen 异步改图、超分分别按端点与模型能力路由。

| 原生字段 | 类型 / 默认值 | 说明 |
| --- | --- | --- |
| `model` | string，**必填** | 显式 `Real-ESRGAN`，或 `MODEL_MAP` 映射到已启用超分模型的别名；不取 `DEFAULT_MODEL` / `EDIT_MODEL` |
| `image` | file 或 URL，**必填** | 单张 PNG/JPEG/WebP；文件与 HTTP(S) URL 二选一，不允许多图或二者混传 |
| `response_format` | `b64_json` | `b64_json`（默认，便于预览）或 `url`（本服务临时图片直链，按 `IMAGE_TTL_HOURS` 清理） |

两个入口共用网关本地转码扩展：`output_format` 可省略（保留上游实际格式），或 `png` / `jpeg`（`jpg` 别名）；`output_compression` 仅限显式 `output_format=jpeg` 时使用，为 `1`~`100` 的整数。这是本地转换，不表示上游支持生成参数；后台超分页不发送这些字段。

**尺寸与资源边界：**

- 用户提供的上游最大输出限制为 `4096×4096`；本服务按宽、高分别执行 4096 硬上限。`UPSCALE_MAX_SIDE` 可进一步调小，不能放宽；输入任一边上限为 `floor(UPSCALE_MAX_SIDE/4)`，默认 `1024×1024`。超限直接拒绝，不自动缩放或对齐。
- 输入图片（上传文件与 URL 下载均适用）最多 **20 MiB**；输出图片最多 **80 MiB**；上游 JSON 响应最多 **112 MiB**。URL 仅允许安全的 HTTP(S) 公网下载，校验重定向与目标地址，不允许本机 / 内网等受限地址。
- 原生 multipart 请求体最多 **21 MiB**（20 MiB 图片 + 1 MiB metadata/封装预算）；超分全局并发上限仍为 **1**，并受全局图像 HTTP 请求及执行预算约束。
- 尺寸会从真实图片读取；响应 `input_size` 是真实输入尺寸、`size` 是真实输出尺寸，固定 `scale=4`，`output_format` 为实际格式。响应不返回 `usage`，调用方不要按文生图读取 token 用量。

原生文件上传示例（使用 `-F` 自动生成 multipart boundary，不要手写 Content-Type）：

```bash
curl http://localhost:8080/v1/images/upscaling \
  -H "Authorization: Bearer sk-your-key" \
  -F "model=Real-ESRGAN" \
  -F "image=@input.png;type=image/png" \
  -F "response_format=b64_json"
```

URL 输入与 URL 返回示例：

```bash
curl http://localhost:8080/v1/images/upscaling \
  -H "Authorization: Bearer sk-your-key" \
  -F "model=Real-ESRGAN" \
  -F "image=https://example.com/input.webp" \
  -F "response_format=url"
```

**兼容 edits 入口：**`POST /v1/images/edits` 必须**显式**传 `model=Real-ESRGAN` 或指向该真实 target 的别名，才按同步超分处理；省略 model 仍按原有默认改图逻辑处理，Qwen 不受影响。兼容请求仍为单图，`n` 只能省略或为 `1`，`size` 只能为空 / 省略、`auto` 或真实输入尺寸的精确 4×；不允许 mask 或 stream。可携带 `prompt`，但超分不使用它。

```bash
curl http://localhost:8080/v1/images/edits \
  -H "Authorization: Bearer sk-your-key" \
  -F "model=Real-ESRGAN" \
  -F "image=@input.jpg;type=image/jpeg" \
  -F "response_format=b64_json"
```

同步超分 JSON 响应示例（`url` 模式下 `data[0]` 改为 `{"url":"https://your-host/images/..."}`，无 `usage`）：

```json
{
  "created": 1796731200,
  "data": [{"b64_json": "iVBORw0KGgo..."}],
  "input_size": "320x240",
  "size": "1280x960",
  "scale": 4,
  "output_format": "png"
}
```

**2026-12-08 已验证样本（共 4 次真实调用）：**

| 输入 | 真实输出 | 结果 |
| --- | --- | --- |
| `256×256` | `1024×1024` | HTTP 200，精确 4× |
| `320×240` | `1280×960` | HTTP 200，精确 4× |
| `321×241` | `1284×964` | HTTP 200，精确 4× |
| `512×256` | `2048×1024` | HTTP 200，精确 4× |

这些样本说明已测尺寸不要求 2 的幂、偶数或 16 对齐，**不代表所有尺寸均可用**；`4096×4096` 上游极限未在本轮真实调用中测试，本地硬边界由 mock 测试覆盖。原始证据见 [超分探针结果](./docs/upscaling-probe-results.json)。

后台独立「图像超分」页签默认 `b64_json`，可切换 `url`；单文件 / URL 互斥，显示真实输入尺寸、浏览器核对的真实输出尺寸及下载链接。后台配置接口 `GET /admin/api/config`（需登录）保留 `upscale_models`、`upscale_max_side`、`upscale_max_input_side`，并新增统一 `model_catalog`（见下节），与文生图配置分开。

### 统一模型能力目录与阶段执行

登录后 `GET /admin/api/config` 的 `model_catalog` 是后端由配置和一层 `MODEL_MAP` 映射生成的统一能力目录；不递归追踪别名。每项包含：

| 字段 | 含义 |
| --- | --- |
| `id` | 下游请求使用的模型名（含别名） |
| `upstream_model` | 一层映射后的真实上游目标 |
| `capabilities` | 文生图为 `["generation"]`；异步改图为 `["edits"]`；超分为 `["edits","upscaling"]` |
| `enabled` | 该模型当前是否启用 |
| `max_output_side` | 当前能力的最大输出单边 |

后台在线测试仅选择 `enabled=true` 且具备 `generation` / `upscaling` 能力的目录项，不根据新模型名字猜能力；显式空目录不会回退。仅旧版后端不提供目录时保留原有选择逻辑。目录是配置能力描述，不表示已经进行真实上游探测。

文生图原始 submit 与结果下载、解码、转码 postprocess 分离；Qwen 异步任务一旦受理，后续只轮询/下载**同一 task**，不因后处理失败重新提交。额度在上游受理时即消费；因此令牌成功计数与最终 HTTP 结果成功数可能不同。沿用现有临时图片缓存，不新增图片存储体系或持久化任务调度器。

### 上传与执行硬预算

- `POST /v1/images/edits` 总请求体最多 **65 MiB**：所有图片（含 mask）合计最多 **64 MiB**，metadata/封装预算 **1 MiB**；最多 16 张 image，单张最多 50 MiB、mask 最多 4 MiB，但总图片预算优先，不能按“16×50 MiB”上传。
- 原生超分请求体最多 **21 MiB**，图片最多 **20 MiB**。兼容 edits 在识别超分 model 后适用 20 MiB 图片边界；若 model 字段较晚，解析器可能先读取单图最多 50 MiB，再校验超分 20 MiB 上限，不能绕过最终校验。
- 每请求累计结果字节最多 **128 MiB**（不是超分单张输出图片的80 MiB边界）；超出累计预算终止该请求的后续结果处理。
- 全局活跃图像 HTTP 请求最多 **2**，从解析前持续占用到响应结束；运行中的图片解码/转码执行最多 **2**；同步超分仍最多 **1**。这些是有界同步请求准入与执行约束，**不是后台任务队列**，也不新增可配置预算字段。

### 错误响应格式与常见错误码

所有错误均遵循 OpenAI 标准格式：

```json
{
  "error": {
    "message": "Model \"z-image-turbo\" is not enabled for image edits. Enabled models: Qwen-Image-Edit-2511",
    "type": "invalid_request_error",
    "param": null,
    "code": "model_not_supported"
  }
}
```

| HTTP 状态 | `error.code` | 说明 |
| --- | --- | --- |
| `400` | `invalid_json` / `invalid_value` | 请求体格式错误或参数超出范围（如 `n` 不在 1~10、宽高比超 3:1） |
| `400` | `model_not_supported` / `model_capability_mismatch` | 模型不在对应端点能力范围内（文生图模型不能改图，反之亦然） |
| `401` | `invalid_api_key` | 客户端 API Key 缺失、错误或已禁用 |
| `429` | `rate_limit_exceeded` | 令牌池全忙且排队超时（`QUEUE_TIMEOUT_SEC`） |
| `502` | `upstream_error` | 上游调用重试后仍然失败 |
| `503` | `no_available_token` | 令牌池中没有可用令牌（均已用尽、失效或被禁用） |

---

## 环境变量配置

完整模板见 [.env.example](./.env.example)，本地运行与 Docker 部署均自动加载 `.env`（系统环境变量优先级高于 `.env`）：

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `PORT` | `8080` | Docker Compose 宿主机映射端口（Docker 部署改此项即可） |
| `ADDR` | `:8080` | 本地直接运行二进制时的监听地址（Docker 内固定 `:8080`） |
| `DATA_DIR` | `./data` | SQLite 数据库与临时图片存储目录 |
| `ADMIN_PASSWORD` | `admin123` | 管理后台登录密码（**部署前务必修改**） |
| `API_KEYS` | *(空)* | 静态客户端密钥，逗号分隔（也可在后台动态管理） |
| `UPSTREAM_BASE` | `https://ai.gitee.com/v1` | Gitee AI 上游 API 地址 |
| `DEFAULT_MODEL` | `z-image-turbo` | 文生图默认上游模型 |
| `EDIT_MODEL` | `Qwen-Image-Edit-2511` | 改图默认模型，必须出现在 `ASYNC_EDIT_MODELS` 中 |
| `ASYNC_EDIT_MODELS` | `Qwen-Image-Edit-2511` | 允许异步改图的模型，逗号分隔；Qwen 仍走上游异步任务接口，与同步超分分开 |
| `UPSCALE_MODELS` | `Real-ESRGAN` | 启用的同步超分模型，逗号分隔；仅用于 `/v1/images/upscaling` 或显式超分模型的 `/v1/images/edits` |
| `UPSCALE_MAX_SIDE` | `4096` | 超分输出单边上限，硬上限 4096；可配置更小但不能更大，输入单边上限 `floor(UPSCALE_MAX_SIDE/4)`，不自动缩放 |
| `ASYNC_POLL_INTERVAL_SEC` | `5` | 异步任务轮询间隔（秒） |
| `ASYNC_TASK_TIMEOUT_SEC` | `300` | 单个异步改图任务的最长等待时间（秒） |
| `MODEL_MAP` | *(空)* | 自定义模型映射，逗号分隔，如 `my-img=z-image-turbo,my-upscale=Real-ESRGAN`；按映射后的真实 target 识别能力 |
| `TOKEN_DAILY_LIMIT` | `100` | 单令牌每日默认额度（`0` 为不限） |
| `TOKEN_CONCURRENCY` | `2` | 单令牌最大并发请求数 |
| `MAX_RETRIES` | `3` | 上游受理前失败的换令牌重试次数；受理后不重提推理 |
| `QUEUE_TIMEOUT_SEC` | `60` | 令牌全忙时的最大排队等待时间（秒） |
| `UPSTREAM_TIMEOUT_SEC` | `180` | 单次上游请求超时时间（秒） |
| `DEFAULT_SIZE` | `1024x1024` | `size=auto` 或省略时的默认尺寸 |
| `MAX_SIDE` | `2048` | 最大边长限制（宽高任一超过该值将返回 `400` 报错） |
| `QUALITY_STEPS` | `low=6,medium=9,high=12,xhigh=16,max=20` | 质量档位与推理步数映射 |
| `DEFAULT_NEGATIVE_PROMPT` | *(空)* | 默认负面提示词 |
| `PUBLIC_BASE_URL` | *(空)* | 对外 URL；同时用于可信管理 Origin 和 HTTPS Secure cookie。经 HTTPS 反代部署务必设为 `https://公开域名`（含实际端口，如有） |
| `IMAGE_TTL_HOURS` | `24` | 临时缓存图片自动清理周期（小时） |
| `LOG_RETENTION_DAYS` | `30` | 请求日志保留天数 |

---

## 兼容边界说明

- **异步图像编辑（`/v1/images/edits`，Qwen 等）**：`ASYNC_EDIT_MODELS` 中的模型通过上游异步任务接口实现（提交任务 → 轮询 → 下载 `file_url`），单次通常 20~40 秒；`n>1` 会逐张提交，`stream` 与 `background=transparent` 暂不支持。
- **同步超分（双入口）**：显式 `Real-ESRGAN` 或其别名的 `/v1/images/edits` 与原生 `/v1/images/upscaling` 使用相同同步 4× 路径，不改动 Qwen 异步行为，不支持生成、mask、stream 或多图；不返回 `usage`。
- **最大分辨率按能力独立限制**：文生图使用 `MAX_SIDE`（默认 `2048×2048`）；超分使用 `UPSCALE_MAX_SIDE`（最大 `4096×4096`、默认输入最大 `1024×1024`），不复用文生图 16 对齐规则，也不自动缩放。超分并非文生图模式。
- **透明背景**：文生图侧上游不支持透明通道，`background=transparent` 会回退为 `opaque` 并在响应中如实返回；改图端点则直接返回 `400`（`'background': 'transparent' is not supported`）。
- **WebP 编码**：`output_format=png` / `jpeg` 支持自动转码与压缩；`webp` 暂不重新编码，会保留上游原格式并在响应 `output_format` 中如实标明。

---

## 安全建议与免责声明

### 安全建议
- **严禁提交敏感文件**：请勿将 `.env`、`data/` 或任何 `*.db` 文件提交至公开仓库（已在 `.gitignore` 与 `.dockerignore` 中默认排除）。
- **生产部署加固**：部署前务必修改默认 `ADMIN_PASSWORD`，并通过 Nginx / Caddy 等反向代理启用 HTTPS。TLS 在代理终止、后端走 HTTP 时，务必配置 `PUBLIC_BASE_URL=https://实际公开域名`（含实际端口，如有），用于允许可信 Origin 并设置 Secure 登录 cookie；不信任客户端可伪造的 `Forwarded` / `X-Forwarded-*`。未配置时仅允许与请求实际 scheme + Host 一致的 Origin，HTTPS 浏览器到 HTTP 后端即使同 Host 也会被拒绝。
- **管理接口保护**：登录请求体最多8 KiB；普通管理 JSON 最多64 KiB，令牌导入/批量操作最多1 MiB。非空管理请求体必须为 `application/json`（否则415）；跨源且不在可信公开 Origin 中的管理写请求返回403。浏览器自动附带 Origin，原生后台 fetch 已发送 JSON，无需新增 CSRF token；登录另有有界并发与失败频率限制。
- **持久化与遥测**：控制状态数据库 commit 后才返回成功；日志是有界异步遥测，可能丢弃，应关注丢弃/写入失败指标，不能把日志队列当作可靠任务存储。

### 免责声明（Disclaimer）
1. **非官方声明**：本项目为独立的第三方开源协议适配工具，与 **OpenAI**、**Gitee / Gitee AI（模力方舟）** 均无任何官方关联、授权或背书关系。文中提及的 `gpt-image-2`、`dall-e-3` 等名称仅用于说明 OpenAI API 接口参数兼容性，相关商标归其各自所有者所有。
2. **合规使用**：本项目仅用于技术学习、协议适配与个人/团队管理**自身合法持有的官方访问令牌**。使用者应严格遵守所在国家/地区法律法规及上游平台的服务条款（ToS），不得将本项目用于绕过平台风控、违规批量注册、恶意刷量或任何侵权违法用途。
3. **内容与责任豁免**：本项目仅作为本地自托管的 API 转发网关，不提供、不内置、不代理任何第三方账号或令牌，也不对用户输入提示词及上游模型生成的内容承担审查或法律责任。因违规使用、凭证保管不当或上游接口变更导致的任何直接或间接损失，均由使用者自行承担。
4. **权利人通知**：如上游平台或相关权利人认为本项目存在任何不妥之处，请通过 Issue 联系，我们将在核实后第一时间配合处理或下架。

## License

本项目基于 [MIT License](./LICENSE) 开源。

---

## 致谢与社区

感谢 [LINUX DO](https://linux.do/) 社区（真诚、友善、团结、专业，共建你我引以为荣之社区）的开源氛围与技术交流支持。


