# Nebula CPA

English | [中文](README_CN.md)

Nebula CPA is a deployment fork of [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI): the same OpenAI / Gemini / Claude / Codex / Grok compatible gateway, plus an in-process random router for third-party free-tier APIs and the egress, scheduling and quota plumbing that keeps such a pool usable.

Upstream guides, configuration reference and Management API docs: <https://help.router-for.me/>. Everything documented there still applies. This page only covers what the fork adds and what this snapshot leaves out.

## What the fork adds

### 1. Nebula — weighted random router for free-tier channels

`internal/nebula` is a self-contained router that lives inside the gateway. It knows nothing about OAuth credentials or the provider registry: an upstream is a base URL, one or more API keys, a wire protocol and a model list.

Two entry points, each with its own switch:

| Model id | What it draws |
|---|---|
| `nebula-<canonical>` | a channel serving `<canonical>` (weighted random among live routes) |
| `nebula-allmodel` | a canonical model first, then a channel within it |

Highlights:

- **Channels** (`endpoints.json`): base URL, single key or an `api_keys` rotation pool, wire protocol (`chat` or `responses`), client identity to present upstream (`workbuddy` / `codex` / `claude` / `cursor` / `opencode` / `off`), optional `rpm` and `max_concurrency` caps, and an optional per-channel `proxies` pool that pins each key to its own exit and fails over on breakage.
- **Models and routes** (`models.json`): canonical model name plus per-channel routes. Each route maps to the channel's own model id (`upstream`) and carries a weight; `models.json` doubles as the whitelist.
- **Cooldowns by failure class**: 400/404/413/422 are recorded without cooling the channel down; 401/403 cool for 3 minutes; 429/5xx for 30 seconds. With a key pool, a 429/401 cools only the current key and the next request moves to the next key immediately. A 2xx clears the counter.
- **Request hygiene**: chat bodies are filtered to a known field set before routing (token bounds, temperature range, `n=1`, role normalization), and the response reports any rewritten field in `x-nebula-filtered`. Requests ask for `accept-encoding: identity` and still decode `br` / `gzip` / `deflate` / `zstd` defensively; non-text responses are summarised instead of echoed.
- **Quota**: a daily call ledger per caller, a global daily limit, a per-caller opt-out list, and a master switch. Quota is checked before dispatch so an exhausted caller fails fast.
- **Storage**: one directory, `NEBULA_HOME` (default `/opt/nebula`), four JSON files — `endpoints.json`, `models.json`, `settings.json`, `quota.json`. Every write is atomic (temp file + rename).
- **Routes**: requests to `/v1/chat/completions` with a `nebula-*` model are intercepted in-process. The bridge `/_nebula/v1/*` is bound to local callers only.
- **Admin**: `/v0/management/nebula/*` (state, settings, modes, alias rules, unlimited list, endpoint upsert/delete/probe, model discover/group/upsert).

Minimal shape of the three files:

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

Leave `proxy_url` empty for a direct connection. Go's transport would otherwise pick up the process-wide `HTTPS_PROXY` silently, and a free tier reached through the wrong egress answers 403 with no clue why.

### 2. ocfree — local bridge for opencode free models

`internal/ocfree` exposes a free-model upstream behind a local OpenAI-compatible endpoint. The upstream gate wants a specific client TLS fingerprint and an agent tool set, so the bridge replays a recorded ClientHello via uTLS and injects the tool template when the request has none. Concurrency caps, session rotation and per-request proxy lists are supported. Status and forced refresh: `/v0/management/free-models` and `/v0/management/free-models/refresh`.

### 3. egressd — single-port SOCKS5 egress gateway

`cmd/egressd` is the companion daemon for credential pools that must not share an exit IP by accident:

- one listening port speaking SOCKS5; the SOCKS5 **username is the credential key**, and the username decides which upstream node the stream leaves through;
- credentials are packed several per exit IP; when one credential reports an egress-attributable failure, the whole node is blacklisted and every credential on it is migrated;
- control operations (report a failure, inspect state) run over a UNIX socket, so the process keeps a single listening port.

### 4. Credential scheduling hardening

The gateway scheduler gained per-credential budgets: requests-per-minute, daily quota and concurrency caps with an exemption list, an immediate "exhausted" drop for credentials that report a daily limit (restored at the next UTC midnight), periodic quota refresh from provider usage endpoints, and a stream completeness check that accepts formatting variations in `finish_reason` instead of flagging a finished stream as truncated.

## What is not here

- No web portal, no Discord login layer; this snapshot ships only the Go gateway and its command-line tools.
- No provider-specific paid relays and no account registration tooling.
- No deployment configuration, credentials or operator model tables. `auths/` is a placeholder; `config.example.yaml` is the starting point.

## Build and run

Requires Go 1.26 or newer.

```bash
go build -o cli-proxy-api ./cmd/server
cp config.example.yaml config.yaml   # edit it first
./cli-proxy-api --config config.yaml
```

Common flags: `--config <path>`, `--tui`, `--standalone`, `--local-model`, `--no-browser`, `--oauth-callback-port <port>`.

Optional daemon:

```bash
go build -o egressd ./cmd/egressd
```

## Layout

| Path | Contents |
|---|---|
| `cmd/server/` | gateway entrypoint |
| `cmd/egressd/` | single-port SOCKS5 egress gateway |
| `internal/nebula/` | random router, channel pool, quota, egress, admin surface |
| `internal/ocfree/` | opencode free-model bridge |
| `internal/api/` | Gin routes, middleware, management handlers |
| `internal/runtime/executor/` | per-provider executors |
| `internal/thinking/` | reasoning/thinking pipeline |
| `internal/translator/` | protocol translators |
| `sdk/cliproxy/` | embeddable SDK (`docs/sdk-*.md`) |

## License and attribution

MIT — see [LICENSE](LICENSE). Upstream copyright notices are retained. Nebula, ocfree, egressd and the scheduling changes are additions of this fork; for issues about those, open an issue here. For upstream features, refer to [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI).
