# FreeCode2API

把 **freecode.sh** 桌面端的上游模型服务复刻成 **OpenAI / Anthropic / Gemini 三协议兼容网关**。
复用桌面端同款的设备登录（OAuth Device Flow + DPoP 自证）与机器指纹，纯 Go 标准库实现，
零外部依赖，单文件二进制。

```text
┌──────────────┐  /v1/chat/completions   ┌───────────────┐  DPoP + 机器指纹  ┌────────────────────────┐
│ OpenAI SDK   │  /v1/responses          │               │  x-freecode-* 头  │ https://api.freecode.sh│
│ Claude Code  │  /v1/messages           │  FreeCode2API │ ────────────────▶ │ /api/workspace/        │
│ Gemini SDK   │  /v1beta/models/...     │   （本网关）  │ ◀──────────────── │ inference/v1/messages  │
│ dsh / Cline  │  SSE 流式 / 非流式       │               │   Anthropic SSE   └────────────────────────┘
└──────────────┘                         └───────┬───────┘
                                                 │ 设备登录（浏览器输码）
                                                 ▼
                            https://auth.freecode.sh/api/auth/device/code
                            https://auth.freecode.sh/api/auth/oauth2/token
```

## 能力

| 能力 | 说明 |
| --- | --- |
| 四协议入口 | OpenAI `/v1/chat/completions`、`/v1/responses`、Anthropic `/v1/messages`、Gemini `/v1beta/models/*` |
| 上游单出口 | 上游只有 Anthropic Messages 一种协议（请求/响应/SSE 都是 Anthropic 形状），其余协议在网关内翻译 |
| 工具调用 | OpenAI `tools` / 旧版 `functions`、Responses `function` / `custom` / `local_shell`、Gemini `functionDeclarations` 全链路打通 |
| 思考流 | 上游 `thinking` 块 → OpenAI `reasoning_content` / Gemini `thought: true` |
| 超长上下文 | 上游单请求有硬上限，按 `truncate` / `chunk` / `reject` 三策略处理 |
| 号池治理 | 轮询、失败换号、冷却退避、并发闸门（选号与占槽原子化）、凭据失效自动停用 |
| 设备隔离 | 每账号派生完整独立设备指纹（六段全部解耦）+ 独立安装号：上游按【设备】限流，共用一份指纹会让整池一起挂，且相似度可聚类 |
| 账号保活 | 按账号独立调度的 `get-session` 滑动续期 + 用量同步；凭据失效自动停用，传输失败只记录不惩罚 |
| 出口代理池 | 按账号绑出口（http/https/socks5），健康台账 + 指数退避冷却 + CONNECT/SOCKS5 预检 + 死出口落盘 |
| 版本自愈 | 启动时拉上游渠道清单跟进客户端版本；被 `409 client_update_required` 时自动拉新版本重试 |
| 静态加密 | refresh token 与 DPoP 私钥用 AES-256-GCM 加密落盘（`FREECODE2API_STATE_KEY`） |
| 控制台 | 内嵌单页 UI，无构建步骤、无外部 CDN，严格 CSP |

## 快速开始

```bash
make build                  # 产物 bin/fc2api
export FREECODE2API_ADMIN_PASSWORD='你的管理口令'
./bin/fc2api                # 默认监听 127.0.0.1:10088
```

打开 <http://127.0.0.1:10088/>，点「设备登录」→ 浏览器打开链接输码 → 账号自动入池并拉取模型目录。

首次调用（尚未签发密钥时仅回环放行）：

```bash
curl http://127.0.0.1:10088/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"free","messages":[{"role":"user","content":"hi"}]}'

curl -N http://127.0.0.1:10088/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"free","stream":true,"messages":[{"role":"user","content":"hi"}]}'
```

签发密钥后，客户端按各自协议接入：

```bash
# OpenAI SDK
export OPENAI_BASE_URL=http://127.0.0.1:10088/v1
export OPENAI_API_KEY=fc-xxxxx

# Anthropic SDK / Claude Code
export ANTHROPIC_BASE_URL=http://127.0.0.1:10088
export ANTHROPIC_AUTH_TOKEN=fc-xxxxx

# Gemini SDK
export GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:10088
```

## 接口清单

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/v1/models` | 下游模型列表（上游目录 + 别名） |
| POST | `/v1/chat/completions` | OpenAI 协议（含流式、工具调用、`reasoning_content`、`usage`） |
| POST | `/v1/responses` | OpenAI Responses 协议（含完整 SSE 事件序列） |
| POST | `/v1/messages` | Anthropic 协议（流式原样透传上游事件） |
| POST | `/v1/messages/count_tokens` | token 估算（上游无此端点） |
| GET | `/v1beta/models` | Gemini 模型列表 |
| POST | `/v1beta/models/{m}:generateContent` | Gemini 非流式 |
| POST | `/v1beta/models/{m}:streamGenerateContent` | Gemini 流式（`?alt=sse`） |
| GET | `/healthz` | 存活与可用账号数（无可用账号返回 503） |
| GET | `/` `/admin` | 内嵌控制台 |
| GET | `/api/status` | 版本 / 指纹质量 / 账号统计 / 模型 / 日志统计 |
| POST | `/api/accounts/device` | 开始设备登录（返回 `userCode` 与授权链接） |
| GET | `/api/accounts/device/{id}` | 轮询兑换（`pending` / `ok` / `error`） |
| POST | `/api/accounts/import` | 导入桌面端明文凭据（`fcv3:` 记录） |
| GET/POST | `/api/accounts` | 列表 / 新增 |
| GET/PATCH/DELETE | `/api/accounts/{id}` | 详情 / 停用·绑出口·改设备盐·改并发 / 删除 |
| POST | `/api/accounts/{id}/test` | 探活并同步用量 |
| POST | `/api/accounts/{id}/reset` | 清除冷却与停用标记 |
| GET/POST | `/api/keys` | 密钥列表 / 签发（明文仅返回一次） |
| PATCH/DELETE | `/api/keys/{id}` | 停用·改名 / 删除 |
| POST | `/api/keepalive` | 立即对全部账号做一次保活 |
| POST | `/api/models/refresh` | 立即刷新模型目录 |
| GET/PUT | `/api/aliases` | 模型别名（支持 `*` 兜底） |
| GET/PUT | `/api/settings` | 运行参数 |
| GET | `/api/proxies` | 出口池健康视图 |
| POST | `/api/proxies/assign` | 按池给账号分配出口 |
| POST | `/api/proxies/check` | 预检出口（10 分钟缓存，`force` 绕过） |
| GET/DELETE | `/api/logs` | 最近 200 条日志 / 清空 |
| POST | `/api/version/refresh` | 跟进上游客户端版本 |

## 鉴权

- **下游密钥**：`Authorization: Bearer fc-...`、`x-api-key`、`x-goog-api-key` 或 `?key=`（Gemini）。
  未签发任何密钥时仅本机回环放行，非回环返回 `503 setup_required`。
- **管理接口**：`X-Admin-Password` 或登录后的会话 cookie。未设口令时仅回环可用。
  写操作做同源校验，阻断 CSRF。

## 配置

| 变量 / 参数 | 默认 | 说明 |
| --- | --- | --- |
| `FREECODE2API_HOST` / `-host` | `127.0.0.1` | 监听地址 |
| `FREECODE2API_PORT` / `-port` | `10088` | 监听端口 |
| `FREECODE2API_DATA_PATH` / `-data` | 可执行文件同目录 | 状态文件 |
| `FREECODE2API_ADMIN_PASSWORD` / `-admin-password` | 空 | 管理口令（存哈希） |
| `FREECODE2API_STATE_KEY` | 空 | 状态加密口令（≥12 位）；空则明文落盘并告警 |
| `FREECODE2API_PROXIES` / `-proxies` | 空 | 出口池，逗号/换行分隔 |
| `FREECODE2API_PROXIES_FILE` / `-proxies-file` | 空 | 出口池文件（每行一条，`#` 注释） |
| `FREECODE2API_CLIENT_VERSION` | 自动 | 覆盖发给上游的客户端版本号 |
| `FREECODE2API_AUTH_URL` | `https://auth.freecode.sh` | 授权服务地址 |
| `FREECODE2API_API_URL` | `https://api.freecode.sh` | 业务 API 地址 |
| `FREECODE2API_MAX_RETRIES` / `-max-retries` | `2` | 单请求最多换号次数 |
| `FREECODE2API_REQUEST_TIMEOUT` | `10m` | 单次上游回合上限 |
| `FREECODE2API_KEEPALIVE_INTERVAL` | `6h` | 单账号保活周期（≥1m）。太密会被风控当异常轮询 |
| `FREECODE2API_SYNC_INTERVAL` | `30m` | 用量额度同步周期（≥30s） |
| `FREECODE2API_TRUST_PROXY` | `false` | 信任 `X-Forwarded-For` 判断来源 |
| `FREECODE2API_ALLOW_INSECURE` / `-allow-insecure` | `false` | 允许对外监听且不设管理口令 |

## 部署

### Docker

```bash
docker build -t freecode2api .
docker run -d --name freecode2api -p 10088:10088 \
  -v fc2api-data:/data \
  -e FREECODE2API_HOST=0.0.0.0 \
  -e FREECODE2API_ADMIN_PASSWORD='<管理口令>' \
  -e FREECODE2API_STATE_KEY='<状态加密口令>' \
  freecode2api
```

> 镜像内 `FREECODE2API_HOST` 已设为 `0.0.0.0`、状态文件固定在 `/data`。
> **必须**设置管理口令，否则启动时会被安全闸门拦下。
> 容器内需要有 `/etc/machine-id`（Debian 系一般有）：上游要求设备指纹 `quality=strong`，
> Linux 下的 strong 来源就是 `/etc/machine-id` 或 `/sys/class/dmi/id/product_uuid`，
> 两者都拿不到时推理会被 `403 device_verification_required` 拒绝（`/api/status` 会显示 `identityQuality: weak`）。
> 缺的话：`head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n' > /etc/machine-id`。

### 交叉编译

```bash
GOOS=linux  GOARCH=amd64 CGO_ENABLED=0 go build -o bin/fc2api-linux   ./cmd/fc2api
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o bin/fc2api.exe    ./cmd/fc2api
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -o bin/fc2api-darwin ./cmd/fc2api
```

## 协议细节

| 环节 | 实现 |
| --- | --- |
| 凭据落盘 | 桌面端 `session.json` 明文档位为 `fcv3:{refreshToken, dpopPrivateJwk}`；Windows 加密档位（DPAPI）解不开，需非 Windows 或开发档位导出 |
| 授权 | OAuth 2.0 设备流：`POST {auth}/api/auth/device/code` → 用户在 `https://freecode.sh/activate` 输码 → `POST {auth}/api/auth/oauth2/token`（`client_id=freecode-cli`） |
| 鉴权头 | `Authorization: DPoP <access_token>` + `DPoP: <ES256 proof>`（`htm/htu/iat/jti`，带 token 时附 `ath`） |
| 设备校验 | 推理端点要求 `x-freecode-machine-identity` 为 strong 且已通过 `GET {api}/api/auth/get-session` 登记，否则 `403 device_verification_required`；网关自动登记并重试一次 |
| 机器指纹 | `sha256("freecode:machine-fingerprint:v1\0" + stableJson(snapshot))`（base64url，43 字符），snapshot 含 cpu/machineId/network/os/runtime/system 六段 |
| 设备派生 | `machineId`/`system.uuid` 用 HMAC(原值, 盐) 派生为合法 UUID（保住 strong），hostname 加盐后缀；cpu/mac/os 保持真实值 |
| 客户端头 | `user-agent: FreeCode/<ver>`、`x-freecode-version/-platform/-architecture/-device-label/-timezone`、`x-freecode-installation` |
| 推理入口 | `POST {api}/api/workspace/inference/v1/messages`，额外头 `x-freecode-surface: desktop`、`x-freecode-conversation`、`x-freecode-conversation-created-at` |
| 周期令牌 | access token 1 小时；refresh token 每次刷新都会轮换，必须回写（网关按账号串行化刷新避免 `invalid_grant`） |
| 拒绝语义 | `401` 凭据失效 → 停用；`403 device_verification_required` → 重登记；`409 client_update_required` → 跟版本；`429 model_user_daily_budget_exhausted` → 冷却到 `resetsAt`；`429 model_device_rate_limited` → 短冷却换号 |

## 账号保活

`internal/server/keepalive.go` 的后台维护器按账号独立调度，不是「跑一轮遍历全部」
（账号多时遍历会互相拖慢）：

| 项 | 默认 | 说明 |
| --- | --- | --- |
| 保活周期 | 6h | 调 `get-session` 完成滑动续期并顺带登记设备；单账号每日 4 次，接近真人频率 |
| 用量同步 | 30m | 同步 `usedRatio` / `resetsAt` / totals，否则调度用的是过期数据 |
| 模型刷新 | 15m | 挂掉不覆盖旧缓存 |
| 并发上限 | 3 | 避免整池同一秒打满上游 |

失败处置：凭据失效（`KindAuth`）→ 停用账号等人工介入；传输层失败 → 只记录 `lastError`，
**不进业务冷却**（保活失败不该影响正常请求调度），下一轮再试。保活成功会自动清除
错误台账，并解除此前因错误造成的停用（凭据其实恢复了）。

保活流量不占用号池的并发槽：它是维护流量，不该挤占业务请求。

## 设备指纹隔离

上游按【设备】限流（`model_device_rate_limited`），如果一池账号共用一份指纹，
一个桶满了整池一起挂；更麻烦的是，若只有 `machineId`/`uuid` 变了而 cpu/MAC/OS 还是本机真实值，
上游对 snapshot 做相似度聚类时整池账号的关联性一眼可见。

因此 `deriveSnapshot` 把六段全部纳入盐派生：

| 段 | 派生方式 |
| --- | --- |
| machineId / system.uuid | HMAC(原值, 盐) → 形状合法的 UUID（保住 `quality=strong`） |
| cpu.model | 从真实常见机型池按盐稳定选取 |
| network.macAddresses | 由盐派生（本地管理位，保留网卡数量） |
| os.hostname / release | 加盐后缀 / 版本末位微调 |
| runtime.locale / timezone | 从常识组合池选取，避免一池账号同时区 |
| system.manufacturer / model | 从真实厂商与机型池选取 |
| cpu.cores / arch / platform | **保持真实**（换掉反而不合理） |

安装号（`x-freecode-installation`）同样每账号独立：上游把 installation 与 device 关联，
多个「设备」共用一个安装号比不伪装更显眼。

## 错误处置语义

号池按上游错误码决定动作，不是一律重试：

| 类别 | 触发 | 处置 |
| --- | --- | --- |
| `auth` | 401 / `authentication_required` / `invalid_grant` | 停用账号，等人工重新登录 |
| `device` | `device_verification_required` | 重登记设备并重试一次 |
| `upgrade` | `client_update_required` | 拉渠道清单更新版本号后重试 |
| `ip_blocked` | `vpn_blocked` / `region_blocked` | 出口判死并落盘，账号冷却换出口 |
| `budget` | `model_user_daily_budget_exhausted` 等 | 冷却到上游给的 `resetsAt` |
| `rate_limit` | `model_device_rate_limited` / 429 | 30s 冷却换号 |
| `busy` | `workspace_turn_busy` / 并发受限 | 5s 冷却重试 |
| `project_limit` | `OWNER_PROJECT_LIMIT` / `UNSAVED_ACCOUNT_STORAGE` | 30 分钟冷却 |
| `prompt_too_long` | 超过上游单请求上限 | 按策略截断/分段/报错 |
| `transient` | 5xx / 网关超时 | 20s 冷却换号 |

## 开发

```bash
make build      # 构建
make test       # 全部单测
make test-race  # 竞态检测
make vet        # 静态检查
make fmt        # 格式化
make run        # 本地跑
```

分层：

```text
cmd/fc2api         入口：配置、装配、后台维护、优雅退出
internal/freecode  上游 wire protocol：DPoP / 指纹 / 设备流 / token / 端点 / 错误分类 / 版本跟进
internal/gateway   协议翻译：OpenAI·Anthropic·Gemini·Responses ⇄ Anthropic Messages
internal/store     状态文件：账号、密钥、模型缓存、设置、静态加密、原子落盘
internal/pool      号池：选号、原子占槽、冷却、停用
internal/proxy     出口池：解析、轮询分配、SOCKS5 拨号、健康台账、预检
internal/server    HTTP：路由、鉴权、管理 API、内嵌控制台、日志环
```

## 已知限制

- 上游单请求有长度上限，`chunk` 模式会把超长提示词分段投喂同一会话，段数与语义连续性受上游回合限制；默认 `truncate` 更快。
- Responses 协议的流式工具参数在收尾时一次性下发（上游是逐段 `input_json_delta`，攒齐才是完整 JSON）。
- `/v1/completions`（旧版补全）映射到 chat 语义，`prompt` 字段按单条 user 消息处理。
- 上游模型目录为空时回落到内置 `free` 条目；真实目录以账号实际 `funded-models` 为准。
- 桌面端 Windows 加密凭据（DPAPI / electron-safe-storage）不解密，导入只支持明文 `fcv3:` 记录。
- 机器指纹里的 `runtime.nodeVersion` 为常量，与桌面端可能不同（各自都是合法 strong 设备，上游设备列表里会各占一条）。

## License

MIT
