# AGY Pool

English | [中文](README_CN.md)

AGY Pool is a gateway for running a pool of Antigravity (AGY) accounts behind one OpenAI / Gemini / Claude / Codex / Grok-compatible endpoint. It is a deployment fork of [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI): upstream's routing core, translators and SDK are kept, and the fork's engineering is concentrated on the Antigravity pool — making many credentials behave like many ordinary installs, tracking a quota that upstream only publishes as fractions, and keeping each credential on its own egress.

Upstream guides, full configuration reference and Management API docs: <https://help.router-for.me/>. This page describes the Antigravity layer, the secondary additions (Nebula, ocfree, egressd) and what this snapshot leaves out.

## The Antigravity layer

### Per-credential traffic shape

Native Antigravity installs are one-device-one-account. When one proxy serves dozens of credentials, anything global clusters them upstream. The fork therefore derives every identity-bearing detail from the credential itself:

- **Request cloaking** (`antigravity_executor_cloak.go`): every translated request leaves with the native wire shape — the official Antigravity system instruction in `systemInstruction`, tools untouched, and the client's system prompt carried in the final user turn behind the tool-disable directive. `antigravity.sensitive-words` optionally obfuscates configured words in system instructions with zero-width characters.
- **Device profile** (`antigravity_device_profile.go`): hostname, build number and feature-flag identity are derived deterministically from the credential ID, so they stay stable across restarts and differ across accounts.
- **Control plane and telemetry**: per-credential Unleash feature-flag sessions (register once, periodic fetch, 60-second metric posts, each with its own instance and connection id), the native `listExperiments` / `recordCodeAssistMetrics` calls around model traffic, and play log uploads to `play.googleapis.com` reproduce the request surface of a native client.
- **Version**: the client version reported upstream is read from the hub with a built-in fallback.
- **Reasoning replay**: the Antigravity reasoning-replay cache and signature cache round-trip thought signatures across turns; `antigravity-signature-cache-enabled` and `antigravity-signature-bypass-strict` control the cache.

### Quota-aware scheduling

Antigravity publishes quota only as a remaining fraction per credential, model family and window (5-hour and weekly) — there is no absolute token budget in the response. The pool measures what it needs instead:

- **Quota calibration**: every credential's remaining fraction is sampled and each observed drop is paired with the tokens that credential served in the same interval, so "1% of a Pro 5-hour window" can be expressed in tokens. The public quota dashboard renders the killed share of the pool next to the upstream queue pool instead of exposing per-credential mailboxes and project ids.
- **Quota-exceeded policies**: on quota exhaustion the gateway can switch project or switch the preview model per config, and reset quota state on demand.
- **Per-account daily quota**: successful requests are counted per account, per model family (Gemini and Claude separately), persisted to JSON and reset at Beijing midnight (`/v0/management/account-daily-quota` and `/account-daily-quota/usage`).
- **Credential breaker**: an optional per-credential quota breaker (`CredentialBreaker`, off by default) removes a credential from routing when its own Antigravity quota runs out.
- **Cache refund**: recorded cache spend can be refunded against an account's daily count (`/quota/cache-refund`).
- **gemini-4 gate**: `gemini-4` is served only to callers holding an Antigravity credential whose own catalog includes `gemini-4`; callers cannot ride someone else's entitlement.
- **Credential weights**: each credential carries a routing weight (`credentialweight`), so a pool can be sized rather than strictly round-robin.

### Pool operations and egress isolation

- **Pool management**: `/v0/management/pool/status` (members, allowed, kicked, last pinned), `pool/kick`, `pool/reset-kicks`, `pool/refresh` (re-read group membership), `pool/health-check` (immediate delay test that auto-kicks dead nodes), `pool-credential-limit`.
- **egressd** (`cmd/egressd`): one listening port speaking SOCKS5; the SOCKS5 **username is the credential key** and decides which upstream node the stream leaves through. Credentials are packed a few per exit IP; when one credential reports an egress-attributable failure, the whole node is blacklisted and every credential on it is migrated. Control operations run over a UNIX socket.
- **Egress wiring** (`egress-pool` config: `enabled`, `socks-addr`, `control-socket`, `report-cooldown-seconds`): with the pool enabled every Antigravity request — including the OAuth token refresh — leaves through it, so a credential never appears from the host's own address. The proxy client lives in `internal/egresspool`; without `egress-pool.enabled` the legacy per-auth / global `proxy-url` behaviour is unchanged.

### Other scheduling hardening

The generic scheduler gained per-credential budgets (requests-per-minute, daily quota, concurrency caps, exemption list), immediate dropping of credentials that report a daily limit (restored at the next UTC midnight), periodic quota refresh from provider usage endpoints, and a stream completeness check that tolerates formatting variations in `finish_reason`.

## Secondary additions

### Nebula — weighted random router for free-tier channels

`internal/nebula` is an in-process router for third-party free-tier APIs. Requests for `nebula-<canonical>` draw a weighted-random live channel; `nebula-allmodel` draws a model first, then a channel. Channels (`endpoints.json`) carry base URL, a single key or an `api_keys` rotation pool, wire protocol (`chat` / `responses`), client identity (`workbuddy` / `codex` / `claude` / `cursor` / `opencode` / `off`), optional `rpm` and `max_concurrency` caps and a per-channel proxy pool. Routes live in `models.json`; state in `NEBULA_HOME` (default `/opt/nebula`: `endpoints.json`, `models.json`, `settings.json`, `quota.json`), all writes atomic. Cooldowns are tiered by failure class (400/404/413/422 record only; 401/403 three minutes; 429/5xx thirty seconds), with per-key rotation inside a channel. Requests are filtered to a known field set (`x-nebula-filtered` reports rewritten fields), and quota is checked before dispatch so an exhausted caller fails fast. Admin: `/v0/management/nebula/*`.

Minimal `endpoints.json` entry:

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

`models.json` maps canonical names to routes:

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

`settings.json` holds `enabled`, `daily_limit`, `modes` (`["model","allmodel"]`), `alias_prefixes` and `proxy_url`. Leave `proxy_url` empty for direct connections; Go's transport would otherwise silently pick up the process-wide `HTTPS_PROXY`, and a free tier reached through the wrong egress answers 403 with no clue why.

### ocfree — local bridge for opencode free models

`internal/ocfree` exposes an opencode free-model upstream behind a local OpenAI-compatible endpoint: it replays a recorded ClientHello through uTLS to satisfy the upstream's client fingerprint check and injects the agent tool template when the request has none. Supports concurrency caps, session rotation and per-request proxy lists. Status and refresh: `/v0/management/free-models`, `/v0/management/free-models/refresh`.

## What is not here

- No web portal, no Discord login layer, no account registration tooling; this snapshot ships only the Go gateway and its command-line tools.
- No provider-specific paid relays.
- No deployment configuration, credentials or operator model tables. `auths/` is a placeholder; `config.example.yaml` is the starting point.

## Build and run

Requires Go 1.26 or newer.

```bash
go build -o agy-pool ./cmd/server
cp config.example.yaml config.yaml   # edit it first
./agy-pool --config config.yaml
```

Common flags: `--config <path>`, `--tui`, `--standalone`, `--local-model`, `--no-browser`, `--oauth-callback-port <port>`.

Egress gateway:

```bash
go build -o egressd ./cmd/egressd
```

## Layout

| Path | Contents |
|---|---|
| `cmd/server/` | gateway entrypoint |
| `cmd/egressd/` | single-port SOCKS5 egress gateway |
| `internal/runtime/executor/antigravity_*.go` | Antigravity executor: cloaking, device profile, control plane, telemetry, reasoning replay, credits |
| `internal/auth/antigravity/` | Antigravity OAuth login and credential files |
| `internal/egresspool/` | proxy-side client of egressd |
| `internal/api/` | Gin routes, quotas, pricing gates, management handlers |
| `internal/nebula/` | random router for free-tier channels |
| `internal/ocfree/` | opencode free-model bridge |
| `internal/thinking/` | reasoning/thinking pipeline |
| `internal/translator/` | protocol translators |
| `sdk/cliproxy/` | embeddable SDK (`docs/sdk-*.md`) |

## License and attribution

MIT — see [LICENSE](LICENSE). Upstream copyright notices are retained. The Antigravity pool layer, Nebula, ocfree, egressd and the scheduling changes are additions of this fork; for issues about those, open an issue here. For upstream features, refer to [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI).
