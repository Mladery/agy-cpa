# Nebula CPA

[English](README.md) | 中文

Nebula CPA 是基于 [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) 的部署分支：对外仍是同一套 OpenAI / Gemini / Claude / Codex / Grok 兼容网关，另外内置了一个面向第三方免费额度 API 的随机路由池，以及让这类池子可用的出口、调度和额度机制。

上游的指南、配置说明与管理接口文档见 <https://help.router-for.me/>，那些内容同样适用。本文件只说明这个分支新增了什么、这份快照不包含什么。

## 这个分支新增的内容

### 1. Nebula —— 免费渠道的加权随机路由池

`internal/nebula` 是内嵌在网关里的自包含路由器，不感知 OAuth 凭证和 provider 注册表：一个上游就是一组 Base URL、一把或多把 API Key、一种协议和一份模型列表。

两个入口各有独立开关：

| 模型名 | 抽到什么 |
|---|---|
| `nebula-<规范模型名>` | 服务该模型的一个在线渠道（按权重随机） |
| `nebula-allmodel` | 先抽规范模型，再在它里面抽渠道 |

要点：

- **渠道**（`endpoints.json`）：Base URL、单 key 或 `api_keys` 轮换池、协议（`chat` 或 `responses`）、上游看到的客户端身份（`workbuddy` / `codex` / `claude` / `cursor` / `opencode` / `off`）、可选的 `rpm` 与 `max_concurrency` 上限、可选的每渠道 `proxies` 池（每个 key 固定一个出口，出口失效自动切换）。
- **模型与路由**（`models.json`）：规范模型名加每渠道路由。路由指向该渠道自己的模型 id（`upstream`）并带权重；`models.json` 同时充当白名单。
- **按失败类型分级冷却**：400/404/413/422 只记录、不冷却；401/403 冷却 3 分钟；429/5xx 冷却 30 秒。配了多 key 时，429/401 只冷却当前 key，下一次请求立刻换下一把；2xx 清零计数。
- **请求清洗**：chat 请求体在选渠道前先按字段白名单过滤（token 下限、temperature 范围、`n=1`、role 归一），被改写的字段通过 `x-nebula-filtered` 返回。请求显式要 `accept-encoding: identity`，同时仍兜底解 `br` / `gzip` / `deflate` / `zstd`；非文本响应只给摘要，不回显原文。
- **额度**：按调用方的每日调用账本、全局每日上限、按调用方的免计名单和总开关。额度在请求派发前检查，用完立刻拒绝，不再空打上游。
- **存储**：一个目录 `NEBULA_HOME`（默认 `/opt/nebula`），四个 JSON 文件：`endpoints.json`、`models.json`、`settings.json`、`quota.json`。所有写入都是原子替换（临时文件 + rename）。
- **路由**：`/v1/chat/completions` 上带 `nebula-*` 模型的请求进程内直接接管；桥接路径 `/_nebula/v1/*` 只允许本机调用。
- **管理接口**：`/v0/management/nebula/*`（状态、设置、入口开关、别名规则、免计名单、渠道增删改与探测、模型发现/归组/写入）。

三个文件的最小形态：

```json
// endpoints.json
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

```json
// models.json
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

```json
// settings.json
{
  "enabled": true,
  "daily_limit": 50,
  "modes": ["model", "allmodel"],
  "alias_prefixes": ["kiro-"],
  "proxy_url": ""
}
```

`proxy_url` 留空表示直连。Go 的 transport 默认会读进程级 `HTTPS_PROXY`，而免费站点走了不对的出口只会回一个 403，排查时没有任何线索。

### 2. ocfree —— opencode 免费模型的本地桥

`internal/ocfree` 把 opencode 的免费模型包装成本地 OpenAI 兼容端点。上游闸门要求两件事同时成立：客户端 TLS 指纹必须是对应形状，请求体里要有 agent 工具集。桥用 uTLS 复刻内嵌的 ClientHello 样本，并在请求缺工具时注入模板。支持并发上限、会话轮换和按请求选代理。状态与强制刷新接口：`/v0/management/free-models`、`/v0/management/free-models/refresh`。

### 3. egressd —— 单端口 SOCKS5 出口网关

`cmd/egressd` 是凭证池的配套守护进程，防止不同凭证不小心共用出口 IP：

- 只监听一个端口、说 SOCKS5；**SOCKS5 用户名就是凭证口令（credential key）**，由用户名决定这条流走哪个上游节点；
- 每个出口 IP 允许承载若干凭证；某个凭证报告了可归因于出口的故障时，整个节点拉黑，并把它上面的所有凭证迁移走；
- 控制操作（上报故障、查看状态）走 UNIX socket，因此进程始终保持只有一个监听端口。

### 4. 凭证调度加固

网关调度层新增按凭证的预算：每分钟请求数、每日额度与并发上限，并支持免限名单；凭证一旦报告当日额度用尽立即标记耗尽并剔除（下一个 UTC 零点恢复）；定期从 provider 的用量接口刷新额度；流完整性检查兼容 `finish_reason` 的格式差异，不再把正常结束的流误判成截断。

## 不包含的部分

- 不包含 Web 门户与 Discord 登录层，这份快照只有 Go 网关及其命令行工具。
- 不包含特定厂商的付费中转和账号注册脚本。
- 不包含部署配置、凭证和运营用的模型表。`auths/` 是占位目录，`config.example.yaml` 是配置起点。

## 构建与运行

需要 Go 1.26 或更高版本。

```bash
go build -o cli-proxy-api ./cmd/server
cp config.example.yaml config.yaml   # 先按需修改
./cli-proxy-api --config config.yaml
```

常用参数：`--config <path>`、`--tui`、`--standalone`、`--local-model`、`--no-browser`、`--oauth-callback-port <port>`。

可选守护进程：

```bash
go build -o egressd ./cmd/egressd
```

## 目录结构

| 路径 | 内容 |
|---|---|
| `cmd/server/` | 网关入口 |
| `cmd/egressd/` | 单端口 SOCKS5 出口网关 |
| `internal/nebula/` | 随机路由池、渠道池、额度、出口与管理接口 |
| `internal/ocfree/` | opencode 免费模型桥 |
| `internal/api/` | Gin 路由、中间件、管理接口 |
| `internal/runtime/executor/` | 各 provider 执行器 |
| `internal/thinking/` | 推理/思考内容管线 |
| `internal/translator/` | 协议转换 |
| `sdk/cliproxy/` | 可嵌入 SDK（`docs/sdk-*.md`） |

## 许可与致谢

MIT，见 [LICENSE](LICENSE)，上游版权声明保留。Nebula、ocfree、egressd 及调度改动是本分支新增的；相关问题请提在本仓库，上游功能请参考 [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)。
