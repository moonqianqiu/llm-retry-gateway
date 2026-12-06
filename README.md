# llm-retry-gateway

[![CI](https://github.com/moonqianqiu/llm-retry-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/moonqianqiu/llm-retry-gateway/actions/workflows/ci.yml)
[![Release](https://github.com/moonqianqiu/llm-retry-gateway/actions/workflows/release.yml/badge.svg)](https://github.com/moonqianqiu/llm-retry-gateway/actions/workflows/release.yml)
[![Version](https://img.shields.io/github/v/release/moonqianqiu/llm-retry-gateway?sort=semver&label=release)](https://github.com/moonqianqiu/llm-retry-gateway/releases/latest)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

本地单文件 Go HTTP 代理网关。把 OpenAI 兼容客户端的 base URL 指向网关，网关从请求路径里剥出真实上游地址并转发；**对 `/chat/completions`（主）、`/responses`、`/messages` 三个端点的 HTTP 429 做无限自动重试**；另可按 `requestRules` 改写命中请求的 JSON 请求体顶层字段与请求头；开启 `controlEnabled` 后还提供一个只监听回环的 `/__control/` 本地控制台（状态 / 最近日志 / 优雅停止）。

```text
Agent 的 base_url = http://127.0.0.1:18888/https://api.openai.com/v1
                     └─ 网关监听 ─┘ └──── 真实上游 ────┘
实际请求路径       = /https://api.openai.com/v1/chat/completions
```

Go 标准库 only，单文件 `main.go`，无第三方依赖，不管理任何 API Key。

开启 `controlEnabled` 后，浏览器打开 `http://127.0.0.1:18888/__control/` 即可查看运行状态、请求数与最近 100 行日志，停止按钮走 `srv.Shutdown` 优雅关停：

<img src="docs/control-console.png" width="860" alt="本地控制台：运行时长、请求数、监听地址、PID 与最近 100 行重试日志">

---

## 特性

- **429 无限重试，5xx 与网络错误共用有限预算**：429 无限次、无 `maxRetries`；502/503/504 及 Cloudflare 52x（520–526，含 524）与网络层错误（连接重置/拒绝、DNS 解析失败、HTTP2 流错误、EOF、响应头超时）共用 `max5xxRetries`（代码默认 `0` 不重试，shipped `config.json` 为 `5`，`-1` = 无限重试直到客户端断开），单个请求总尝试次数上限 `1 + max5xxRetries`（`-1` 时无上限）；5xx 耗尽后 HTML 错误页包装为 OpenAI 兼容 JSON，防 Agent SDK 解析崩溃；网络错误重放对 agent 不可见（响应头未到、未收到任何字节），耗尽回 502。
- **重试权归网关，SDK 不再叠加重试**：网关判定「重试无意义」的最终响应（配额耗尽 429、5xx 额度用尽）带 `x-should-retry: false`，openai / anthropic SDK 见此头不再重发，避免把网关刚花完的等待时间再乘几倍。
- **流式 / 非流式分开超时**：按请求体 `"stream": true` 选 client——流式响应头秒回，用短的 `responseHeaderTimeoutSec` 兜底；非流式要等整段回答生成完才出响应头，用 `nonStreamResponseHeaderTimeoutSec`，长回答不会被误杀成 502。
- **首字节前可重试，首字节后不回头**：`WriteHeader` 之后只做流式透传，绝不重试。
- **分类驱动退避**：明确配额耗尽 / 明确瞬时限流 / 模糊配额 / 未分类，四类走不同 ramp。
- **`Retry-After` 是延迟下限**（不是「优先使用」，`smallRetryAfterFixed: false` 时）：`delay = max(封顶后的 Retry-After, 缓坡延迟)`，缓坡保证退避不会永远卡在 1 秒。
- **API Key 纯透传**：`Authorization` 原样转发，不注入、不兜底、不读环境变量。
- **请求体默认原样透传，可按规则改写**：不解析模型参数；重试路径（chat / responses / messages）读入内存以支持重放（只读 `"stream"` 字段选超时），其余路径直接流式转发。命中 `requestRules` 的请求会在转发前改写 JSON 请求体顶层字段 / 请求头（例如 SenseNova 图片接口注入 `"watermark": false`），未命中的请求保持原样。
- **默认只放行 `https://` 上游 + 只监听回环地址**，避免 Key 明文出网。
- **Host 头校验防 DNS rebinding**：非回环 Host（恶意域名解析到 127.0.0.1 后的请求特征）直接 421 拒收——浏览器禁止 JS 伪造 Host 头，一验便知。与白名单互补：白名单挡「借手敲门」，Host 校验挡「rebinding 听回话」。
- **本地控制台（可选）**：`controlEnabled: true` 时，浏览器打开 `http://127.0.0.1:18888/__control/` 可看运行时长 / 请求数 / PID、最近 100 行日志，点按钮优雅停止。页面与 API 只走回环监听；API 必须带 `X-Control: 1`——跨站请求带自定义头会先触发预检，网关不回 CORS 头，真实请求发不出去（CSRF 防护）。
- **日志可落盘，单文件只留最近 N 行**：`logFile` 非空时日志同时写文件；超过 `logMaxLines`（默认 100）时丢弃最旧的行，只有一个 `gateway.log`，不会生成 `.1`/`.2`，也不会无限增长。

---

## 快速开始

### 获取代码或二进制

```bash
git clone https://github.com/moonqianqiu/llm-retry-gateway.git
cd llm-retry-gateway
```

也可以直接从 [Releases](https://github.com/moonqianqiu/llm-retry-gateway/releases) 下载预编译的 `llm-retry-gateway.exe`（附 `SHA256SUMS.txt` 校验），跳过构建步骤。Release 产物由 GitHub Actions 用

```bash
go build -trimpath -ldflags "-s -w" -o llm-retry-gateway.exe
```

构建。

### 构建与运行

```bash
go build -o llm-retry-gateway.exe .
./llm-retry-gateway -config config.json
```

查看版本（同时会出现在启动日志与 `/__control/status` 里）：

```bash
./llm-retry-gateway.exe -version
# llm-retry-gateway 0.4.0
```

发版时版本号由 `release.yml` 按 tag 通过 `-ldflags "-X main.version=<tag>"` 注入；本地 `go build` 取 `main.go` 中 `version` 的默认值。完整版本历史见 [CHANGELOG.md](CHANGELOG.md)。

Windows 下也可直接运行 `build.bat`（先 `go vet ./...`，再带 `-trimpath -ldflags "-s -w"` 构建）。

`-config` 默认 `config.json`，**相对进程工作目录 CWD**；文件不存在或无法解析会打印错误并退出，**不会静默回退默认值**。

### 开机自启与本地控制台（Windows）

`controlEnabled: true` 时，浏览器打开 `http://127.0.0.1:18888/__control/` 即可管理网关（状态、最近日志、停止按钮）。停止走 `srv.Shutdown`，最多等 5 秒让在途请求收尾。

不想看到控制台窗口时，把 `start-hidden.vbs` 的快捷方式放进启动文件夹（`Win+R` → `shell:startup`）：VBS 以隐藏窗口启动 `llm-retry-gateway.exe`；日志由程序写入 `gateway.log`（只保留最近 `logMaxLines` 行，默认 100）。配套脚本：

| 脚本 | 作用 |
| :--- | :--- |
| `start-hidden.vbs` | 隐藏窗口启动（登录自启用） |
| `stop.bat` | `taskkill` 兜底停止（页面打不开时用） |

> 隐藏进程收不到 Ctrl+C，`stop.bat` 是硬杀；日常停止优先用控制台页面的按钮。

### 配置 Agent

以官方 SDK 为例（把 `base_url` / `baseURL` 指向网关，上游地址写在路径里）：

```python
# openai-python
from openai import OpenAI
client = OpenAI(
    base_url="http://127.0.0.1:18888/https://api.openai.com/v1",
    api_key="sk-...",          # 原样透传给上游
)
```

```javascript
// openai-node
import OpenAI from "openai";
const client = new OpenAI({
  baseURL: "http://127.0.0.1:18888/https://api.openai.com/v1",
  apiKey: "sk-...",
});
```

> **已实测（2026-11-05）**：`openai-python 3.46.0`（自带 vendored `httpx2 2.16.0`，独立 `httpx 0.28.1` 结果一致）与 `openai-node 7.51.0` 均发送 `/https://api.openai.com/v1/chat/completions`——`//` 未合并、`:` 是字面 `0x3A` 而非 `%3A`。原因：两者都走原始字符串 / raw bytes 拼接（`BaseClient._prepare_url` 的 `raw_path` 拼接、`buildURL` 的 `new URL(baseURL + path)`），不使用 `urljoin` 或绝对路径解析。更换 Agent/SDK 后请复验，不要改用 `urllib.parse.urljoin` / `httpx.URL.join()` / `new URL(path, base)` 来拼测试 URL（它们会折叠 `//` 或丢弃前缀）。

---

## 工作原理

### 1. URL 提取

网关用裸 `http.Server` + `http.HandlerFunc`（**禁止 `http.ServeMux`**，它的路径清理会合并 `//` 并 301）。优先取 `r.RequestURI` 保留原始路径，HTTP/2 下 `EscapedPath()` 作为防御性回退。

路径必须以 `/https://`（或显式开启后 `/http://`）开头；剥掉首个 `/` 得到上游 URL，再校验 scheme、host 白名单。白名单比较两侧都做归一化（去端口、方括号、尾点、大小写），所以 `api.example.com:443`、`[::1]`、`API.Example.COM.` 都能匹配。

### 2. 两阶段处理

| 路径 | 阶段一 | 阶段二 |
| :--- | :--- | :--- |
| 以 `/chat/completions`、`/responses`、`/messages` 结尾（尾部斜杠忽略，转发路径不变） | 请求体读入内存 → 429 / 5xx / 网络错误重试循环 | 流式透传 |
| 其他 | 直接流式转发 `r.Body`（不缓冲、不重试、不包装）；命中 `requestRules` 且需改请求体时先缓冲 | 流式透传 |

重试路径请求体上限 `maxBodyBytes`（默认 16MB），超出返回 413。重试需要把请求体留在内存，**内存放大 ≈ 并发数 × (`maxBodyBytes` + 64KB)**。透传路径显式设置 `req.ContentLength = r.ContentLength`，避免请求体退化成 chunked。

**请求改写例外**：透传路径默认零缓冲；只有命中 `requestRules` 且规则要改请求体时才缓冲（上限同样为 `maxBodyBytes`，超限则放弃注入、原样转发并打 Warn）。只注入请求头的规则不缓冲。

### 3. 429 分类器

从 429 响应体提取 `error.type` / `error.code` / `error.message` / 顶层 `message` / `detail` / `code` 拼成 haystack（JSON 解析失败则用整个 body），大小写不敏感子串匹配。**禁止匹配裸数字 `429`**。

严格优先级：

```text
quotaExhaustedPatterns（明确配额耗尽）
  → rateLimitPatterns（明确瞬时限流）
  → "insufficient_quota"（模糊配额，语义信号）
  → Retry-After（时序信号）
  → 未分类
```

语义信号优先于时序信号：所以 `insufficient_quota` + `Retry-After` 判为**模糊配额**（走 `ambiguousRamp`），而不是瞬时限流。明确配额耗尽立即透传上游 429，不重试。

### 4. 退避

```text
retryAfterCapped = min(parseRetryAfter(Retry-After), 所选 ramp 的 max(delaysMs) × retryAfterCapRatio)
rampDelay        = computeRampDelay(ramp, rampIndex)
delay            = max(retryAfterCapped, rampDelay)      # Retry-After 是下限
rampIndex++                                             # 恒递增

# 实际生效（decideDelay）：
delay = decideDelay(retryAfterCapped, rampDelay, min(delaysMs), jitterRatio, smallRetryAfterFixed)
      ├─ smallRetryAfterFixed && 0 < retryAfterCapped <= min(delaysMs) → min(delaysMs) × 抖动
      └─ 否则                                                          → max(retryAfterCapped, rampDelay)
```

- 正常 ramp 封顶 `10000 × 4 = 40s`；模糊 ramp 封顶 `30000 × 4 = 120s`。
- 缓坡在**单个 ramp 周期内递增、到顶后按取模回绕循环**（非全局单调）。
- 两种典型行为：
  - 持续 `Retry-After: 60s`（normalRamp）→ `min(60s,40s)=40s`，缓坡恒 ≤10s，`delay` **恒为 40s**，表现为「被 Retry-After 压住」。
  - 持续 `Retry-After: 1` → `delay` 为 `2,2,3,3,3,4.5,4.5,6.75,10,2,...`，锯齿生效。
- 退出条件：客户端断开（静默返回、不写响应）、拿到非 429 响应、明确配额耗尽；网络错误走与 5xx 共用的有限重试（见下；`max5xxRetries: -1` 时无限），耗尽回 502。

**`smallRetryAfterFixed: true` 的额外分支**：当上游 `Retry-After` 解析成功、值 `> 0`、且 **`<=`** 所选 ramp 的 `min(delaysMs)` 时，延迟直接取 `min(delaysMs) × 抖动`，**不与 `rampDelay` 取 `max`**，即跳过爬坡序列。适用于「按秒补充令牌桶」型上游（如持续 `Retry-After: 1` 或 `2`），避免被 ramp 的 2s/3s/4.5s 拖慢。`rampIndex` 仍恒递增，因此 fixed 结束后不会从 ramp 头部重新开始。

**5xx（502/503/504 + Cloudflare 52x）的处理**：走 `max5xxRetries` 有限重试（代码默认 `0` 即不重试，shipped `config.json` 为 `5`，`-1` = 无限），延迟复用与 429 相同的 `max(capped, rampDelay)`（含 `Retry-After` 封顶），退避 ramp 用 `normalRamp`，`rampIndex` 与 429 共享递增。52x 家族（520–526，判定见 `isGatewayFailure`）非 RFC 标准码（Go 标准库无常量），按「哪一环怎么掉链子」区分：520 源站回了无法解析的响应、521 源站拒连、522 建连超时、523 源站不可达、524 源站响应超时、525/526 TLS 握手/证书失败。共同语义：链路层故障、响应未消费任何字节（重放 POST 安全）、错误页必为 HTML（拦截包装正是为此）；除 524 外均为秒级快速失败，整段并入重试代价可控（持久性故障如 526 多花的重试时间仅 ~20s）。524 的触发时间：标准版文档默认 ~100s，实测部分公益站 20–30s 即回（可能套了 CF 系国内 CDN，或聚合站网关自身超时后合成 524 页），以实测为准。应用层故障（500 等）仍原样透传、不重试。重试耗尽后，若响应体含 `<html` / `<!doctype html`（大小写不敏感），拦截并包装为 OpenAI 兼容 JSON：`{"error":{"message":"Upstream returned <code> with an HTML error page; intercepted and wrapped by llm-retry-gateway.","type":"upstream_error"}}`，`Content-Type` 覆写为 `application/json; charset=utf-8`，同时摘掉 `Content-Encoding`（新 body 是明文）；非 HTML 响应体以 `max429BodyBytes`（64KB）截断副本透传——超长错误体极罕见，但截断的 JSON 可能不再是合法 JSON。**该逻辑仅覆盖 chat 路径**；passthrough 路径的 5xx 仍原样透传、不重试。

**网络层错误（连接重置/拒绝、DNS 解析失败、HTTP2 流错误、EOF、响应头超时）的处理**：`client.Do` 返回错误即响应头从未到达，agent 尚未收到任何字节，重放对 agent 不可见。与 5xx 共用同一份 `max5xxRetries` 预算和 `rampIndex` 曲线（`retryNetworkFailure`），没有 `Retry-After` 可参考，退避完全由 `normalRamp` 决定；预算耗尽后回 502（不带 `x-should-retry: false`，SDK 自己的重试是最后的兜底）。唯一代价：上游可能已执行过一次却没能送出响应，重放会让它多生成一次（免费站可接受；OpenAI SDK 对连接错误同样重试）。agent 已断开（ctx 取消）时不重试、不写响应。

### 5. 阶段二透传

删除逐跳头后 `copyHeader` + `WriteHeader`，随后用 32KB buffer 循环读写并 `Flusher.Flush()`，保证 SSE 逐块到达。

**逐跳头**（请求侧 + 响应侧都删，且先用 `Values` 展开 `Connection` / `Proxy-Connection` 的 token 再删固定项）：

```text
Connection, Keep-Alive, Proxy-Authenticate, Proxy-Authorization,
Te, Trailer, Transfer-Encoding, Upgrade, Proxy-Connection
```

**端到端头必须原样保留**：`Content-Encoding`、`Content-Type`、`Retry-After`。上游 gzip 压缩的响应要靠 `Content-Encoding` 才能被客户端正确解压。`Content-Length` 在响应侧不删，只在配额耗尽合成响应时按截断后长度 `Set` **覆盖**（覆盖 ≠ 删除）。例外见下文「压缩响应体」：chat 路径由网关接管 `Accept-Encoding`，gzip 会被 Go Transport 透明解压。

### 6. 请求改写规则

`requestRules` 在转发前生效，重试路径与透传路径都覆盖：

1. 用上游 `host`（`normalizeHost` 归一）+ `path` + `method` 匹配规则；`match` 里没写的字段不限制。
2. 命中后按数组顺序应用：`setBody` 覆盖 JSON 请求体顶层键，`setHeaders` 用 `Set` 覆盖同名请求头（不会追加出重复行）。
3. 改写只做一次：重试循环复用同一份已改写 body，429 重试 N 次也不会重复注入。
4. 透传路径只有「命中且要改 body」才缓冲（上限 `maxBodyBytes`）；超限或 body 不是 JSON 对象时放弃注入、原样转发并打 Warn。只注入请求头的规则不缓冲。
5. header 注入放在 `prepareUpstreamHeader` 之后，避免逐跳头清理把规则头删掉。

安全边界：规则只作用于**已通过白名单校验**的上游请求；不能注入 `Host` / `Content-Length` / `Transfer-Encoding` / `Connection` / `Proxy-Connection` / `Expect` / `Accept-Encoding`（启动校验拒绝）。规则配置不接触 API Key。

### 7. 本地控制台（/__control/）

`controlEnabled: true` 时启用（默认 `false`，关闭时访问返回 404）。页面与接口都在网关同一回环监听上：

| 路由 | 方法 | 说明 |
| :--- | :--- | :--- |
| `/__control/` | GET | 内嵌 HTML 页面（浅色）：运行时长 / 请求数 / PID、最近 100 行日志（每 2 秒刷新）、停止按钮 |
| `/__control/status` | GET | JSON：`version` / `pid` / `uptimeSeconds` / `listen` / `configPath` / `logLevel` / `requests` |
| `/__control/logs?tail=N` | GET | JSON：最近 N 行日志（内存环形缓冲，最多 100 行；`tail` 缺省 100） |
| `/__control/shutdown` | POST | 优雅停止：返回 202 后走 `srv.Shutdown`（最多等 5 秒） |

**安全边界**：控制接口复用同一回环监听与 Host 校验；所有有副作用的 API 必须带 `X-Control: 1`。浏览器跨站请求带自定义头会先发预检（OPTIONS），网关不回 CORS 头，真实请求发不出去——挡住「恶意网页偷偷停网关」的 CSRF。页面本身不需要该头（地址栏导航带不了自定义头，且无副作用）。不引入 token：`config.json` 是入库文件，不适合放密钥；本机其他用户/进程本来就能 `taskkill`，token 收益有限。若网关进程已死或端口没起来，页面也打不开，用 `stop.bat` / 任务管理器兜底。

**日志缓冲**：`Logger` 在写 stderr / 文件的同时记最近 100 行（`logRingSize`，编译期常量）；`logLevel` 过滤在写入前完成，被过滤的行不会出现在页面上。控制请求本身不计入 `requests`。

---

## 配置参考

`config.json`（纯 JSON，**不支持注释**）：

```json
{
  "listen": "127.0.0.1:18888",
  "allowHttp": false,
  "allowedUpstreamHosts": [
    "developer.amd.com.cn",
    "token.sensenova.cn",
    "api.vsllm.cc",
    "cn.vsllm.cc"
  ],
  "maxBodyBytes": 16777216,
  "logLevel": "info",
  "controlEnabled": true,
  "logFile": "gateway.log",
  "logMaxLines": 100,
  "normalRamp": {
    "delaysMs": [2000, 2000, 3000, 3000, 3000, 4500, 4500, 6750, 10000],
    "jitterRatio": 0.25
  },
  "ambiguousRamp": {
    "delaysMs": [4000, 6000, 9000, 13500, 20250, 30000],
    "jitterRatio": 0.25
  },
  "retryAfterCapRatio": 4,
  "responseHeaderTimeoutSec": 120,
  "nonStreamResponseHeaderTimeoutSec": 600,
  "smallRetryAfterFixed": false,
  "max5xxRetries": 5,
  "quotaExhaustedPatterns": [
    "credit_balance_exhausted",
    "organization_usage_limit_exceeded",
    "organization_spend_limit_exceeded",
    "project_spend_limit_exceeded",
    "daily usage limit exceeded"
  ],
  "rateLimitPatterns": [
    "rate_limit_exceeded",
    "token_rate_limit_exceeded",
    "ip_rate_limit_exceeded",
    "concurrency_rate_limit_exceeded",
    "tpm exhausted",
    "rpm exhausted"
  ],
  "requestRules": [
    {
      "name": "sensenova-image-no-watermark",
      "match": {
        "upstreamHost": "token.sensenova.cn",
        "path": "/v1/images/generations",
        "method": "POST"
      },
      "setBody": {
        "watermark": false,
        "self_correction": true
      }
    }
  ]
}
```

| 字段 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `listen` | string | `127.0.0.1:18888` | 只允许 `127.0.0.1` / `::1` / `localhost` |
| `allowHttp` | bool | `false` | 是否允许 `http://` 上游；默认关闭以防 Key 明文出网 |
| `allowedUpstreamHosts` | []string | `[]`（shipped `config.json` 已填 4 个上游域名） | 上游 host 白名单（只填域名，不带协议/路径/端口）。为空允许所有但启动打风险提示；**填上后，本机恶意网页借网关盲打内网（localhost CSRF）会被 403 挡住**——单人本机场景最便宜的安全修复 |
| `maxBodyBytes` | int | `16777216` | 重试路径请求体上限（16MB）。`/messages` 等端点带长上下文 / 图片时请求常超几百 KB，默认值留足余量；透传路径不受此限制 |
| `logLevel` | string | `info` | `debug` / `info` / `warn` / `error` |
| `controlEnabled` | bool | `false`（shipped `config.json` 为 `true`） | 启用 `/__control/` 本地控制台（状态 / 日志尾部 / 优雅停止）；见「本地控制台」一节 |
| `logFile` | string | `""`（shipped `config.json` 为 `gateway.log`） | 非空时日志同时写入该文件（相对 CWD）；空 = 只写 stderr |
| `logMaxLines` | int | `100` | 日志文件保留的最大行数（单文件，超出丢弃最旧行）；`logFile` 非空时须在 `[1,10000]` |
| `normalRamp.delaysMs` | []int | 见示例 | 瞬时限流 / 未分类退避序列，循环使用 |
| `normalRamp.jitterRatio` | float | `0.25` | 抖动比例，范围 `[0,1]` |
| `ambiguousRamp.delaysMs` | []int | 见示例 | 模糊配额退避序列，循环使用 |
| `ambiguousRamp.jitterRatio` | float | `0.25` | 同上 |
| `retryAfterCapRatio` | int | `4` | `Retry-After` 封顶比例，封顶 = 所选 ramp 的 `max(delaysMs) × 该值` |
| `responseHeaderTimeoutSec` | int | `120` | 等上游响应头的超时秒数；覆盖建连后到响应头之间，不掐断 SSE 长流。超时视为网络错误，按 `max5xxRetries` 重试，耗尽 → 502。**须大于上游自身的 524/504 触发时间**：标准版 Cloudflare 文档默认 ~100s，实测部分公益站 20–30s 就回——不确定链路时取 120 兜底两者；该超时只卡响应头，正常流式请求头到得快、不受影响。上游若在 ~60s 内必然回 504（如 Azure Application Gateway），可调小到 65 免得对死连接傻等 |
| `nonStreamResponseHeaderTimeoutSec` | int | `600` | 仅用于请求体 `"stream": true` 之外的请求（重试路径）：非流式的响应头要等整段回答生成完才出，用短的 `responseHeaderTimeoutSec` 会把思考超过 2 分钟的长回答掐成 502。默认 600 与 openai SDK 默认整请求超时对齐；`0` = 不设上限，只受客户端超时约束（客户端断开即取消）。透传路径仍用 `responseHeaderTimeoutSec` |
| `smallRetryAfterFixed` | bool | `false` | `true` 时：若 `Retry-After > 0` 且 **`<=`** 所选 ramp 的 `min(delaysMs)`，延迟固定为 `min(delaysMs) × [1-jitterRatio, 1+jitterRatio]`，跳过 ramp 爬坡；其余情况仍走 `max(capped, rampDelay)`。`false` 为原行为 |
| `max5xxRetries` | int | `0`（shipped `config.json` 为 `5`） | 5xx（502/503/504 + Cloudflare 52x 520–526）与网络层错误共用的最大重试次数（走 normalRamp 退避，与 429 共享 `rampIndex`；5xx 尊重 `Retry-After`）。`0` = 不重试，`-1` = 无限重试（直到成功或客户端断开），`N > 0` = 最多 N 次。5xx 重试耗尽后：响应体为 HTML 则拦截并包装为 OpenAI 兼容 JSON 错误，否则原样透传；网络错误耗尽回 502 |
| `quotaExhaustedPatterns` | []string | 见示例 | 明确配额耗尽子串（大小写不敏感） |
| `rateLimitPatterns` | []string | 见示例 | 明确瞬时限流子串（大小写不敏感） |
| `requestRules` | []RequestRule | `[]`（shipped `config.json` 含 SenseNova 图片规则） | 请求改写规则数组，字段见下表；未命中的请求完全不受影响 |

`requestRules` 每条规则的字段：

| 规则字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `name` | string | 必填且唯一，仅允许字母、数字与 `.` `_` `-`；会出现在日志里 |
| `match.upstreamHost` | string | 上游裸域名（不带 scheme/路径）；比较前经 `normalizeHost` 归一（大小写、端口、尾点） |
| `match.path` | string | 上游路径，大小写敏感，必须以 `/` 开头 |
| `match.pathMatch` | string | `exact`（默认）/ `prefix` / `suffix` |
| `match.method` | string | HTTP 方法，大小写不敏感；不写则不限制 |
| `setBody` | object | 覆盖进请求体**顶层**的 JSON 键值；值可以是任意 JSON（布尔 / 字符串 / 数字 / 对象） |
| `setHeaders` | object | 用 `Set` 覆盖写入上游请求头；禁止 `Host`、`Content-Length`、`Transfer-Encoding`、`Connection`、`Proxy-Connection`、`Expect`、`Accept-Encoding` |

`match` 至少写 `upstreamHost` 或 `path`（防止空 match 命中全部请求）。多条规则同时命中时按数组顺序应用，**后写覆盖先写**（body 键与 header 同理）。`setBody` 只做顶层键覆盖，不支持嵌套路径或数组下标。

**加载顺序**：默认值 → `config.json` → 环境变量 `LISTEN` / `LOG_LEVEL`。未知键名（拼写错误）启动即报错，不静默忽略；`allowedUpstreamHosts` 条目必须是裸域名（含 scheme/路径会启动报错）；`logLevel`（含 `LOG_LEVEL` 环境变量）只接受 `debug` / `info` / `warn` / `error`，拼错同样启动报错。

**启动校验**（任一失败即退出）：配置文件存在且可解析；`listen` 为回环地址；`maxBodyBytes >= 1024`；`retryAfterCapRatio >= 1`；`responseHeaderTimeoutSec >= 1`；`nonStreamResponseHeaderTimeoutSec >= 0`；`max5xxRetries >= -1`（`-1` = 无限）；`logFile` 非空时 `logMaxLines ∈ [1,10000]`；两个 ramp 的 `delaysMs` 非空且全部 `> 0`、`jitterRatio ∈ [0,1]`；`requestRules` 的 name 非空且唯一、match 至少含 host/path、path 以 `/` 开头、`pathMatch` 合法、`setBody` 值均为合法 JSON、`setHeaders` 不注入传输层头且名字/值合法（无 CR/LF）。

`max429BodyBytes` 是编译期常量 `64 * 1024`，**不是配置项**：429 响应体读取上限与请求体上限解耦，分类只需 body 前缀做子串匹配。

---

## 错误响应

统一 `{"error":"..."}`，`Content-Type: application/json; charset=utf-8`。

| 场景 | 状态码 |
| :--- | :--- |
| 缺少上游 URL 前缀 / 解析失败 / scheme 非法 / 读请求体失败 | 400 |
| `http://` 上游且 `allowHttp: false` → `http upstream not allowed; set allowHttp: true to enable` | 400 |
| host 不在白名单 | 403 |
| 控制 API 缺少 `X-Control: 1` | 403 |
| 控制接口未启用（`controlEnabled: false`）或未知子路径 | 404 |
| 控制 API 方法不匹配 | 405 |
| 请求 Host 非回环地址（防 DNS rebinding） | 421 |
| 重试路径请求体超过 `maxBodyBytes` | 413 |
| 透传路径上游失败 / 重试路径网络错误重试耗尽 / `http.NewRequest` 失败（后者不重试；均不带 `x-should-retry: false`——网关已用尽自身重试，SDK 自己的重试是最后兜底） | 502 |
| 客户端断开（ctx 取消） | 不写响应，静默返回 |
| 明确配额耗尽 | 透传上游 429（前 64KB 截断副本，保留 `Retry-After`），带 `x-should-retry: false` |
| 网关层 5xx 重试耗尽 | HTML 包装为 JSON / 非 HTML 透传，带 `x-should-retry: false` |

---

## 日志

`[INFO]` / `[WARN]` 级别输出 `req`（8 位 hex）、`attempt`、`upstream`、`status`、`class`、`retry_after`、`retry_used`（分母为配置的预算；`-1` 显示 `unlimited`）、`sleep_ms`、`final`（`ok` / `passthrough` / `5xx_retry` / `5xx_intercept` / `502`）。`final=502` 表示网络错误重试耗尽（或预算为 0 时首次即退）；流中断用 `logger.Warn` 记日志后结束。命中改写规则时输出 `rule`、`body_keys`、`header_keys`；规则命中但 body 超过 `maxBodyBytes` 或不是 JSON 对象时打 `[WARN] rewrite body skipped`。同一份日志会进入内存环形缓冲（最近 100 行），供 `/__control/logs` 读取；`logFile` 非空时同时写入文件，只保留最近 `logMaxLines` 行。

---

## 测试

```bash
go test ./... -v
```

`main_test.go` 覆盖：URL 提取与白名单归一化、四类分类器优先级、退避与 `Retry-After` 解析（含封顶与溢出防护）、逐跳头展开、合成响应 `Content-Length` 覆盖、错误响应格式、配置校验与环境变量覆盖、未知键拒绝、请求改写规则（启动校验、host/path/method 匹配、顶层覆盖与 `json.RawMessage` 保精度、header 覆盖不追加、重试 / 透传两条路径、未命中逐字节不变、超限 / 非 JSON 原样转发、多规则后写覆盖），以及端到端的 429 重试→200、配额耗尽透传与 >64KB 截断、网络错误重试→成功 / 预算耗尽 502 / 与 5xx 共用同一预算 / 预算为 0 时不重试 / 预算为 `-1` 时无限重试（5xx 与网络错误各一组，越过有限预算继续直到成功） / agent 断开不重试、非 chat 透传不重试且 `Content-Length` 不退化、`/responses`、`/messages` 与带尾部斜杠的 chat 路径同样走重试循环、流式 / 非流式各自的响应头超时、`x-should-retry: false` 只出现在网关判定重试无意义的最终响应上、`Expect` 头不透传、gzip 压缩的配额耗尽 429 不无限重试、gzip 压缩的 5xx HTML 照常包装为 JSON、524 及 52x 家族（520–526）与 502/503/504 同路（重试→成功 + HTML 包装）、400/403/413/421、`//` 前缀保留回归、本地控制台（未启用 404、缺 `X-Control` 403、页面 / 状态 / 日志尾部、优雅停止幂等、方法不允许、未知子路径、环形缓冲上限与 `tail` 解析）。

> 本地 mock 用 `httptest.NewServer` 时需 `allowHttp: true`；`httptest.NewTLSServer` 可配合默认 `allowHttp: false`。
> `-race` 需要 cgo + gcc，本机无 gcc 时跳过。

---

## CI 与 Release

| 工作流 | 触发 | 做什么 |
| :--- | :--- | :--- |
| `ci.yml` | push / PR 到 `master` | `gofmt` 检查 + `go vet ./...` + `go test ./... -count=1`，`ubuntu-latest` 与 `windows-latest` 双平台 |
| `release.yml` | 推送 `v*` tag；也可手动 `workflow_dispatch`（需填已存在的 tag 名） | 在 `windows-latest` 上 vet/test → 按 tag 注入版本号构建 exe → 生成 `SHA256SUMS.txt` → 取 `CHANGELOG.md` 中对应版本章节作为 Release 说明（没有则退回 `--generate-notes`），建 Release 并上传两个产物 |

发一个版本：

```bash
git tag -a v0.4.0 -m "v0.4.0"
git push origin v0.4.0
```

发版前先在 `CHANGELOG.md` 里写好该版本章节（`## [0.4.0] - YYYY-MM-DD`），Release 说明会直接取这一段；`main.go` 中的 `version` 默认值也同步改成同一个号。

`release.yml` 显式声明了 `permissions: contents: write`——仓库默认的 workflow 权限是只读，不声明会导致创建 Release 失败。

---

## 已知限制

- 重试路径只认三个后缀：`/chat/completions`、`/responses`、`/messages`（尾部斜杠忽略）。其余端点（`/embeddings`、`/messages/count_tokens` 等）走透传：不重试、不包装。重试路径固定 `POST`。
- 429 配额耗尽透传与 5xx 非 HTML 透传的响应体都固定截断到前 64KB（`max429BodyBytes`），**非字节级透传**：`Content-Length` 按截断后长度重写，截断的 JSON/gzip 副本可能无法被客户端解析。超长错误体极罕见，命中截断时网关会打 Warn 日志。
- 压缩响应体（重试路径）：openai SDK 等客户端默认带 `Accept-Encoding`，Go Transport 此时**不会**自动解压；若原样转发，gzip 压缩的 429 会让分类器拿到压缩字节——`ClassQuotaExhausted` 永不命中，已明确耗尽的配额被无限重试；gzip 压缩的 5xx HTML 错误页同样检测失效，原样漏给 agent。因此重试路径转发前**删除**客户端的 `Accept-Encoding`：Transport 自行只协商 gzip 并透明解压，网关始终读到明文，上述两种情形都被正常处理（有回归用例）。副作用：重试路径回给客户端的响应体总是明文（`br`/`zstd` 不再协商）——回环本机流量，无实际代价。残余盲区：上游无视 `Accept-Encoding` 强行返回非 gzip 压缩体（极罕见），退化为分类不出 / 原样透传。passthrough 路径不检测响应体，`Accept-Encoding` 仍原样转发。
- 429 响应体截断时是提前 `Close`（未读到 EOF），该连接不会归还共享连接池；错误响应场景可接受。
- 网络错误也会重试：上游建连后不发响应头会触发响应头超时，视为网络错误，与其他网络错误共用 `max5xxRetries` 预算——预算 > 0 时同一请求最多等 `(max5xxRetries + 1)` 个响应头超时（流式用 `responseHeaderTimeoutSec`，代码与 shipped `config.json` 均为 120s，兜底「标准版 Cloudflare ~100s 才回 524」的最坏情况；该超时只覆盖到响应头，不会掐断 SSE 长流。非流式用 `nonStreamResponseHeaderTimeoutSec`，默认 600s）。**超时类错误的重试会按预算倍数放大等待时间**：务必确认 agent SDK 的整请求 timeout ≥ `(max5xxRetries + 1)` × 单次尝试时间（shipped 配置下流式最坏 ≈ `6 × 120s + 退避`，会顶穿 openai SDK 默认 600s）——不想放大就调小超时或 `max5xxRetries`；真实链路中响应头超时远少于 524，通常由 524 主导等待。挂起连接会占满响应头超时，加剧并发压力。
- 非流式 + 5xx 重试的时间预算更紧：非流式每次成功尝试本身可能就要几分钟，再叠加 `max5xxRetries` 次 524（每次 ~20–30s）可能顶穿 SDK 的整请求超时——SDK 先超时则网关随 ctx 取消停止，表现为 SDK 超时错误而非 524。流式调用不受此影响。
- 5xx 重试耗时警告：**每次尝试的成本 ≈ 上游自己的超时触发时间**——504 类上游通常 ~60s；524 按标准版 Cloudflare 文档 ~100s，实测部分公益站 20–30s 即回；其余 52x（520/521/522/523/525/526）为秒级快速失败，重试成本可忽略。shipped 默认 `5` 按实测计：最坏 ≈ `6 × 30s + 退避 ≈ 230s`，openai SDK 默认 600s 内从容。设值方法：看网关日志 `attempt=` 的时间戳估出单次尝试成本 × `(max5xxRetries + 1)`，确认不超过 agent SDK 整请求超时（若某条链路单次逼近 100s，`5` 会到 ~610s 顶穿默认超时，调回 `3`）。
- `max5xxRetries: -1` 是无限重试：预算永不耗尽，只在成功或客户端 ctx 取消时停止。退避 ramp 是**循环**的（shipped 约 2–10s 一轮，不会指数增长），持续故障会按这个节奏反复打上游、日志持续增长；实际停止点通常是 agent SDK 的整请求 timeout。除非明确需要，优先用有限值（如 `5`–`20`）。
- `x-should-retry: false` 的覆盖面：只在网关**已经判定重试无意义**的最终响应上设置（配额耗尽 429、5xx 额度用尽）。网络错误 502 **不带**此头——网关已用尽自身重试预算，SDK 自己的 `max_retries` 是最后的兜底，代价是最坏再花 `max_retries` 次响应头超时。已核对 openai-python 与 anthropic-sdk-python 的 `_should_retry` 均优先服从此头；Node 版 SDK 及其它客户端未核对，不认此头时退回各 SDK 的默认重试行为（无害，只是慢）。
- 空 `allowedUpstreamHosts` 默认允许任意上游：回环监听下本机网页可借网关盲打内网。共享机器请务必配置白名单。
- 请求改写只做**顶层键覆盖**，不支持嵌套路径（`a.b.c`）或数组下标；命中后请求体会按 `json.Marshal` 重排键序并压缩空白——JSON 语义不变，但仅影响命中规则的请求。
- 透传路径命中且需改 body 时，缓冲上限为 `maxBodyBytes`：超限或 body 不是 JSON 对象时**放弃注入、原样转发并打 Warn**。规则不会让请求失败，但此时注入不生效，需看日志确认。
- 规则按解码后的上游路径 `u.Path` 匹配。重试路径的 `match.method` 比较客户端方法，而重试循环实际固定以 `POST` 转发；对 chat / responses / messages 写 `POST` 即可。
- 控制台是本机管理面，不是多用户功能：`controlEnabled: true` 后，本机任何用户/进程都能调用控制接口（回环监听不区分用户）；`X-Control: 1` 只挡浏览器跨站 CSRF，不是身份认证。单人本机场景可接受，共享机器请保持关闭。
- 控制台日志只保留内存中最近 100 行，重启即清空；完整历史看 `gateway.log`（程序按 `logMaxLines` 只保留最近 100 行，单文件，通常几十 KB）。
- 日志文件是整体重写：新行导致超过上限时会重写整个文件（日志量低，代价可忽略）；用编辑器打开该文件时可能阻止重写，关掉编辑器即可恢复。
- 网关进程死亡或端口未监听时，控制台页面打不开，需 `stop.bat` / 任务管理器兜底。

---

## 不做什么

Key 池 / 轮换 / 降级、主动限流、配置热重载、完整管理 Web UI（仅本机 `/__control/` 状态页）、完整 SSE 缓冲、响应体修改、嵌套 JSON 路径（`a.b.c`）改写、按模型字段匹配、API Key 管理（无环境变量注入、无兜底）、非 chat 端点重试、`maxRetries`。

---

## 代码结构（`main.go`）

```text
1.  imports（crand "crypto/rand" + mrand "math/rand" 别名；min/max 内建、slices.Min/Max 取 ramp 极值，均 Go 1.21+）
2.  常量：hopByHopHeaders、max429BodyBytes、logRingSize、retryPathSuffixes + isRetryPath、错误消息、gatewayError
3.  类型：Config, RampConfig, RequestRule, RuleMatch, Control, Classification, Logger（环形缓冲 + 单文件行数上限）, lineFile / newLogger, LogLevel, levelFromString, upstreamClients
4.  newUpstreamClients(streamHeaderTimeout, nonStreamHeaderTimeout) → newHTTPClient(respHeaderTimeout)（ResponseHeaderTimeout 由配置传入、CheckRedirect）；client 在 main() 构造后经参数传递，无包级变量
5.  main / loadConfig / validateConfig / validateRequestRules / validRuleName / validHeaderName / newControl / errCh + ctl.done + select 优雅关闭
6.  handle / isControlPath / extractUpstreamURL / normalizeHost / isLoopbackHost / isStreamRequest / matchRules / rulesNeedBody / rewriteBody / applyRuleHeaders / ruleNames / writeUpstreamFailure / handleChat / handlePassthrough
7.  forwardWithRetry / isGatewayFailure / readBodySnippet / retryGatewayFailure / retryNetworkFailure / wrapGatewayFailure / buildSyntheticResponse
8.  classify / matchesAny / extractTextForMatching / readLimited
9.  decideDelay / computeRampDelay / parseRetryAfter / capRetryAfter / sleepWithContext / rampFor
10. streamResponse / copyHeader / prepareUpstreamHeader / delHopByHop / writeJSONError
11. newRequestID
12. Control / serve / requireControl / parseTail / controlPageHTML
```

---

## 变更记录

各版本的新增 / 变更 / 修复见 [CHANGELOG.md](CHANGELOG.md)。当前版本 `0.4.0`，可用 `-version` 或 `/__control/status` 确认运行中实例的版本。

---

## License

MIT — 见 [LICENSE](LICENSE)。
