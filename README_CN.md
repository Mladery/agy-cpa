# AGY Pool

[English](README.md) | 中文

AGY Pool 是把一组 Antigravity（AGY）账号池化后对外提供 OpenAI / Gemini / Claude / Codex / Grok 兼容接口的网关。它是 [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) 的部署分支：上游的路由内核、协议转换和 SDK 保留，本分支的工程量集中在 Antigravity 池——让很多凭证看起来像很多台普通安装、把上游只按比例公布的额度变成可调度的数字、让每个凭证走自己的出口。

上游指南、完整配置说明与管理接口文档见 <https://help.router-for.me/>。本文件说明 Antigravity 层、次要新增（Nebula、ocfree、egressd）以及这份快照不包含什么。

## Antigravity 层

### 按凭证塑造上游看到的流量

原生 Antigravity 是一台设备一个账号。一个代理同时服务几十个凭证时，任何全局固定的东西都会让它们在 upstream 聚集。本分支的身份相关字段都从凭证本身派生：

- **请求伪装**（`antigravity_executor_cloak.go`）：每个翻译后的请求都带原生线格式——`systemInstruction` 放官方 Antigravity 系统指令，`tools` 原样，客户端系统提示词放到最后一轮用户消息里、位于禁工具指令之后。`antigravity.sensitive-words` 可对配置的词在系统指令里插入零宽字符。
- **设备档案**（`antigravity_device_profile.go`）：主机名、构建号和 feature flag 身份由凭证 ID 确定性派生，重启后不变，账号之间互不相同。
- **控制面与遥测**：每个凭证独立的 Unleash 特性开关会话（启动注册一次、周期拉取、每 60 秒上报指标，各自的 instance / connection id），模型流量前后的原生 `listExperiments` / `recordCodeAssistMetrics` 调用，以及向 `play.googleapis.com` 上报的 play log，补齐原生客户端的请求面。
- **版本号**：上报给上游的客户端版本从 hub 读取，读不到时用内置回退值。
- **推理回放**：Antigravity 推理回放缓存与签名缓存让 thought signature 跨轮往返；`antigravity-signature-cache-enabled`、`antigravity-signature-bypass-strict` 控制缓存行为。

### 感知额度的调度

Antigravity 只按凭证、模型族和时间窗（5 小时与每周）公布剩余比例，响应里没有绝对 token 预算，所以由池子自己测：

- **额度标定**：持续采样每个凭证的剩余比例，把每次观测到的下降与同区间该凭证服务的 token 数配对，从而把「Pro 5 小时窗口的 1%」折算成 token。公开额度看板展示整个池子被 upstream 杀掉的比例，而不是暴露每个凭证的邮箱与 project id。
- **超额策略**：额度耗尽时可按配置切换 project 或切换 preview 模型，并支持按需重置额度状态。
- **按账号每日额度**：按账号、按模型族（Gemini 与 Claude 分开）统计成功请求数，持久化为 JSON，按北京时间零点重置（`/v0/management/account-daily-quota` 与 `/account-daily-quota/usage`）。
- **凭证熔断**：可选的按凭证额度熔断（`CredentialBreaker`，默认关闭），凭证自身 Antigravity 额度用完即移出调度。
- **缓存返还**：已记录的缓存消耗可从账号当日计数中返还（`/quota/cache-refund`）。
- **gemini-4 闸门**：只有持有 `gemini-4` 在其自身目录内的 Antigravity 凭证的调用方才可用 `gemini-4`，不能借用别人的权益。
- **凭证权重**：每个凭证带路由权重（`credentialweight`），池子可按权重配比，而不只是严格轮询。

### 池运维与出口隔离

- **池管理**：`/v0/management/pool/status`（成员、允许、踢出、最近固定）、`pool/kick`、`pool/reset-kicks`、`pool/refresh`（重新读取分组）、`pool/health-check`（立即做延迟测试并自动踢掉死节点）、`pool-credential-limit`。
- **egressd**（`cmd/egressd`）：只监听一个端口的 SOCKS5；**SOCKS5 用户名就是凭证口令**，由它决定这条流走哪个上游节点。每个出口 IP 承载若干凭证；某个凭证上报可归因于出口的故障时，整个节点拉黑，并把它上面的凭证全部迁移。控制操作走 UNIX socket。
- **出口接线**（`egress-pool` 配置：`enabled`、`socks-addr`、`control-socket`、`report-cooldown-seconds`）：开启后每个 Antigravity 请求（含 OAuth token 刷新）都走出口池，凭证不会从宿主自己的地址出现。代理侧客户端在 `internal/egresspool`；不开启 `egress-pool.enabled` 时保持原来的每凭证 / 全局 `proxy-url` 行为。

### 其他调度加固

通用调度层新增按凭证的预算（每分钟请求数、每日额度、并发上限与免限名单）；凭证报告当日额度用尽时立即标记耗尽并剔除（下一个 UTC 零点恢复）；定期从 provider 用量接口刷新额度；流完整性检查兼容 `finish_reason` 的格式差异，不再把正常结束的流误判成截断。

## 次要新增

### Nebula —— 免费渠道的加权随机路由池

`internal/nebula` 是进程内的第三方免费 API 路由器。请求 `nebula-<规范模型名>` 会按权重抽一个在线渠道；`nebula-allmodel` 先抽模型再抽渠道。渠道（`endpoints.json`）包含 Base URL、单 key 或 `api_keys` 轮换池、协议（`chat` / `responses`）、客户端身份（`workbuddy` / `codex` / `claude` / `cursor` / `opencode` / `off`）、可选的 `rpm` 与 `max_concurrency` 上限以及每渠道代理池。路由在 `models.json`；状态在 `NEBULA_HOME`（默认 `/opt/nebula`：`endpoints.json`、`models.json`、`settings.json`、`quota.json`），写入全部原子替换。冷却按失败类型分级（400/404/413/422 只记录；401/403 三分钟；429/5xx 三十秒），渠道内按 key 轮换。请求按字段白名单过滤（被改字段由 `x-nebula-filtered` 返回），额度在派发前检查，用完立刻拒绝。管理接口：`/v0/management/nebula/*`。

`endpoints.json` 最小条目：

```json
[
  {
    "id": "vendor-a",
    "name": "Vendor A",
    "base_url": "https://api.vendor-a.example/v1",
    "api_keys": ["sk-a-1", "sk-a-2"],
    "wire": "chat",
    "client": "workbuddy",
    "rpm": 20,
    "max_concurrency": 2,
    "enabled": true
  }
]
```

`models.json` 把规范模型映射到路由：

```json
[
  {
    "id": "some-model",
    "enabled": true,
    "weight": 1,
    "routes": [
      { "endpoint_id": "vendor-a", "upstream": "vendor-a/some-model", "weight": 10, "enabled": true }
    ]
  }
]
```

`settings.json` 含 `enabled`、`daily_limit`、`modes`（`["model","allmodel"]`）、`alias_prefixes` 与 `proxy_url`。`proxy_url` 留空表示直连；Go 的 transport 默认会读进程级 `HTTPS_PROXY`，而免费站点走了不对的出口只会回 403，排查时没有线索。

### ocfree —— opencode 免费模型的本地桥

`internal/ocfree` 把 opencode 的免费模型上游包装成本地 OpenAI 兼容端点：用 uTLS 复刻录下来的 ClientHello 以通过上游的客户端指纹检查，并在请求缺工具时注入 agent 工具模板。支持并发上限、会话轮换和按请求选代理。状态与刷新接口：`/v0/management/free-models`、`/v0/management/free-models/refresh`。

## 不包含的部分

- 不包含 Web 门户、Discord 登录层和账号注册工具；这份快照只有 Go 网关及其命令行工具。
- 不包含特定厂商的付费中转。
- 不包含部署配置、凭证和运营用的模型表。`auths/` 是占位目录，`config.example.yaml` 是配置起点。

## 构建与运行

需要 Go 1.26 或更高版本。

```bash
go build -o agy-pool ./cmd/server
cp config.example.yaml config.yaml   # 先按需修改
./agy-pool --config config.yaml
```

常用参数：`--config <path>`、`--tui`、`--standalone`、`--local-model`、`--no-browser`、`--oauth-callback-port <port>`。

出口网关：

```bash
go build -o egressd ./cmd/egressd
```

## 目录结构

| 路径 | 内容 |
|---|---|
| `cmd/server/` | 网关入口 |
| `cmd/egressd/` | 单端口 SOCKS5 出口网关 |
| `internal/runtime/executor/antigravity_*.go` | Antigravity 执行器：请求伪装、设备档案、控制面、遥测、推理回放、credits |
| `internal/auth/antigravity/` | Antigravity OAuth 登录与凭证文件 |
| `internal/egresspool/` | 代理侧 egressd 客户端 |
| `internal/api/` | Gin 路由、额度、权益闸门、管理接口 |
| `internal/nebula/` | 免费渠道随机路由池 |
| `internal/ocfree/` | opencode 免费模型桥 |
| `internal/thinking/` | 推理/思考内容管线 |
| `internal/translator/` | 协议转换 |
| `sdk/cliproxy/` | 可嵌入 SDK（`docs/sdk-*.md`） |

## 许可与致谢

MIT，见 [LICENSE](LICENSE)，上游版权声明保留。Antigravity 池相关改动、Nebula、ocfree、egressd 及调度改动是本分支新增的；相关问题请提在本仓库，上游功能请参考 [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)。
