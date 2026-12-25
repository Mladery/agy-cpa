// Package config provides configuration management for the CLI Proxy API server.
// It handles loading and parsing YAML configuration files, and provides structured
// access to application settings including server port, authentication directory,
// debug settings, proxy configuration, and API keys.
package config

// OcfreeConfig 是内置 free 通道（opencode 免费模型）的参数。
//
// 这条通道的请求形状很挑剔：TLS 指纹必须是 opencode 自家客户端的形状，
// 请求体还要带上 gate 认的工具集，否则一律 429。所以它不走标准 HTTP
// 客户端，而是用 uTLS 复刻 ClientHello 后手工拼请求 —— 这部分逻辑现在
// 在 internal/ocfree 里，随主程序一起启动。
type OcfreeConfig struct {
	// Enabled 打开/关闭这条通道。关闭时相关模型不会出现在模型列表里。
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Upstream 是上游 host:port，默认 opencode.ai:443。
	Upstream string `yaml:"upstream,omitempty" json:"upstream,omitempty"`
	// Path 是上游推理路径，默认 /inference/openai/v1/chat/completions。
	Path string `yaml:"path,omitempty" json:"path,omitempty"`
	// ProxiesFile 是 SOCKS5 出口列表，每行 host:port；为空则直连。
	ProxiesFile string `yaml:"proxies-file,omitempty" json:"proxies-file,omitempty"`
	// EgressFile 仅用于日志标注，每行 port<TAB>出口IP。
	EgressFile string `yaml:"egress-file,omitempty" json:"egress-file,omitempty"`
	// MaxConcurrency 是这条 lane 自己的并发上限（默认 20），与全局闸互不占用。
	MaxConcurrency int `yaml:"max-concurrency,omitempty" json:"max-concurrency,omitempty"`
	// SessionFile 保存当日会话，保证重启不丢当日名额。
	SessionFile string `yaml:"session-file,omitempty" json:"session-file,omitempty"`
	// SessionRotate 每 N 个请求换一次 x-opencode-session；0 = 按 UTC 日锁定。
	// 原独立进程线上跑的是 1（每请求换），迁移时保持一致以免改变吞吐特征。
	SessionRotate int `yaml:"session-rotate,omitempty" json:"session-rotate,omitempty"`
	// APITokens 是内部调用方需要携带的 key；Cpa 自身转发时会带上同名 key。
	APITokens []string `yaml:"api-tokens,omitempty" json:"api-tokens,omitempty"`
	// Merge 把客户端的 system/tools 与 gate 原版合并，而不是整份覆盖。
	Merge bool `yaml:"merge,omitempty" json:"merge,omitempty"`
	// MergeTail 配合 Merge：客户端 system 作主体，只保留原版尾部约 1500 字符。
	MergeTail bool `yaml:"merge-tail,omitempty" json:"merge-tail,omitempty"`
	// SpecPath / TemplatePath 可用外部文件覆盖内嵌的指纹样本与 gate 模板，
	// 供 gate 升级时热替换；为空则用编译进二进制的版本。
	SpecPath     string `yaml:"spec-path,omitempty" json:"spec-path,omitempty"`
	TemplatePath string `yaml:"template-path,omitempty" json:"template-path,omitempty"`
}

// SDKConfig represents the application's configuration, loaded from a YAML file.
type SDKConfig struct {
	// ProxyURL is the URL of an optional proxy server to use for outbound requests.
	ProxyURL string `yaml:"proxy-url" json:"proxy-url"`

	// UpstreamConcurrencyLimit bounds how many upstream (model) requests execute
	// concurrently across the whole proxy. The Antigravity account behind this
	// proxy is a single shared identity, so traffic is deliberately bounded to
	// avoid burning the 5-hour quota or tripping abuse heuristics.
	//
	// The limit is read live on every request, so it can be changed at runtime
	// via the management API (GET/PUT/PATCH/DELETE /upstream-concurrency-limit)
	// without restarting the server. A value of 0 (the default when unset) means
	// the built-in default of 3 is used. Values below 1 are treated as the default.
	UpstreamConcurrencyLimit int `yaml:"upstream-concurrency-limit" json:"upstream-concurrency-limit"`

	// Ocfree 配置内置的 free 通道：opencode 免费模型。这条 lane 的抓取逻辑
	// （uTLS 指纹复刻、gate 模板注入、出口轮转）已经并入主程序，不再需要
	// 单独的 ocfree 进程与 8901 端口。
	//
	// MaxConcurrency 是**独立名额**：free 请求不占用 UpstreamConcurrencyLimit
	// 的全局槽位，全局流量也不占 free 的名额，两条 lane 互不影响。
	Ocfree OcfreeConfig `yaml:"ocfree,omitempty" json:"ocfree,omitempty"`

	// AccountRateLimits maps Discord account user IDs (see CPA_USER_KEYS_FILE)
	// to a per-minute request limit (RPM). Accounts not present are unlimited. A
	// value <= 0 disables limiting for an account. The limit applies to every
	// API key owned by that account, so it survives key rotation (revoke &
	// re-issue). The limits are read live on every request, so changes via the
	// management API take effect without a restart. Requests authenticated with
	// non-gateway keys (no resolved Discord account) are not limited.
	AccountRateLimits map[string]int `yaml:"account-rate-limits,omitempty" json:"account-rate-limits,omitempty"`

	// AccountRateLimitExempt lists Discord account user IDs that are never rate
	// limited, whatever account-rate-limits says. Test/operator keys live here:
	// the gateway writes a fresh row on every key rotation, so "delete the row"
	// alone would not keep them unlimited for long.
	AccountRateLimitExempt []string `yaml:"account-rate-limit-exempt,omitempty" json:"account-rate-limit-exempt,omitempty"`

	// AccountUnlimited lists Discord account user IDs that are privileged on
	// every account-scoped gate at once: the per-account RPM ceiling, the daily
	// successful-call budget, and the gemini-4 credential entitlement. It is the
	// operator's own account (and anyone the operator trusts with an unmetered
	// key), so it is one list rather than three: keeping them apart only creates
	// accounts that are unlimited on one axis and refused on another, which
	// reads as a bug to the person holding the key.
	//
	// Model availability still follows the credential pool: an unlimited account
	// may request any model the pool can actually serve, and still fails with the
	// usual upstream error when no credential carries that model. The name says
	// "unlimited", not "magic".
	AccountUnlimited []string `yaml:"account-unlimited,omitempty" json:"account-unlimited,omitempty"`

	// PoolControllerURL is the mihomo/clash external-controller endpoint that
	// drives the rotating proxy pool (e.g. http://127.0.0.1:7897). When set
	// together with PoolGroup, the Antigravity executor pins a pool node via
	// this controller before every upstream request and kicks nodes that are
	// geo-blocked ("User location is not supported") or repeatedly fail health
	// checks. Empty disables all pool integration.
	PoolControllerURL string `yaml:"pool-controller-url,omitempty" json:"pool-controller-url,omitempty"`

	// PoolControllerSecret authenticates requests to PoolControllerURL
	// (Authorization: Bearer <secret>).
	PoolControllerSecret string `yaml:"pool-controller-secret,omitempty" json:"pool-controller-secret,omitempty"`

	// PoolGroup is the selector group name inside the pool controller whose
	// members form the rotation pool.
	PoolGroup string `yaml:"pool-group,omitempty" json:"pool-group,omitempty"`

	// PoolStatePath persists kicked pool nodes across restarts as a JSON array.
	PoolStatePath string `yaml:"pool-state-path,omitempty" json:"pool-state-path,omitempty"`

	// PoolHealthInterval is the delay-test period for pool auto-update, e.g.
	// "10m". Empty or <=0 disables the background health loop.
	PoolHealthInterval string `yaml:"pool-health-interval,omitempty" json:"pool-health-interval,omitempty"`

	// DisableImageGeneration controls whether the built-in image_generation tool is injected/allowed.
	//
	// Supported values:
	//   - false (default): image_generation is enabled everywhere (normal behavior).
	//   - true: image_generation is disabled everywhere. The server stops injecting it, removes it from request payloads,
	//     and returns 404 for /v1/images/generations and /v1/images/edits.
	//   - "chat": disable image_generation injection for all non-images endpoints (e.g. /v1/responses, /v1/chat/completions),
	//     while keeping /v1/images/generations and /v1/images/edits enabled and preserving image_generation there.
	//   - "passthrough": do not modify the tool list on non-images endpoints — keep image_generation if the client
	//     sent it and do not inject it otherwise; on /v1/images/generations and /v1/images/edits behave like "chat".
	DisableImageGeneration DisableImageGenerationMode `yaml:"disable-image-generation" json:"disable-image-generation"`

	// GPTImage2BaseModel sets the base (mainline) model used by the legacy hosted
	// image_generation tool path when a Codex image request is not proxied directly
	// through the Image API.
	//
	// The value must start with "gpt-" (case-insensitive). If empty or invalid, the
	// default base model ("gpt-5.4-mini") is used.
	GPTImage2BaseModel string `yaml:"gpt-image-2-base-model,omitempty" json:"gpt-image-2-base-model,omitempty"`

	// VideoResultAuthCacheTTL controls how long video IDs stay pinned to the credential
	// that created them. Accepts duration strings like "30m" or "3h".
	// Empty or invalid values use the default 3h.
	VideoResultAuthCacheTTL string `yaml:"video-result-auth-cache-ttl,omitempty" json:"video-result-auth-cache-ttl,omitempty"`

	// ForceModelPrefix requires explicit model prefixes (e.g., "teamA/gemini-3-pro-preview")
	// to target prefixed credentials. When false, unprefixed model requests may use prefixed
	// credentials as well.
	ForceModelPrefix bool `yaml:"force-model-prefix" json:"force-model-prefix"`

	// RequestLog enables or disables detailed request logging functionality.
	RequestLog bool `yaml:"request-log" json:"request-log"`

	// CodexOptimizeMultiAgentV2 mirrors the provider-wide runtime setting for API handlers.
	CodexOptimizeMultiAgentV2 bool `yaml:"-" json:"-"`

	// ClaudeCode configures Claude Code compatibility behavior.
	ClaudeCode ClaudeCodeConfig `yaml:"claude-code" json:"claude-code"`

	// APIKeys is a list of keys for authenticating clients to this proxy server.
	APIKeys []string `yaml:"api-keys" json:"api-keys"`

	// KeyModelScopes 给个别客户端 key 限定可用模型。没列在这里的 key 不受
	// 影响，行为和只有 api-keys 时完全一致。
	KeyModelScopes []KeyModelScope `yaml:"key-model-scopes" json:"key-model-scopes,omitempty"`

	// APIKeyBreakerExempt lists top-level API keys that are NOT subject to the
	// quota circuit breaker. Requests authenticated with one of these keys are
	// forwarded to upstream even while the breaker is tripped, so designated
	// keys stay usable while the shared upstream quota is paused.
	APIKeyBreakerExempt []string `yaml:"api-key-breaker-exempt" json:"api-key-breaker-exempt"`

	// AccountDailyQuota bounds how many *successful* upstream requests each
	// Discord account (see CPA_USER_KEYS_FILE) may complete per day. Failed
	// requests (non-2xx responses) never consume quota. An account's daily
	// budget is Initial, plus FreeBonus per bound free-tier credential and
	// ProBonus per bound pro-tier credential (see CPA_USER_CREDS_FILE).
	//
	// Gemini and Claude are counted and limited independently: each family gets
	// its own copy of the budget, so burning the Gemini budget never blocks
	// Claude requests (and vice versa).
	//
	// The feature is opt-in: Enabled=false (the default) disables all
	// enforcement and counting. When Enabled is true but an account's computed
	// budget is <= 0 the account is treated as unlimited.
	AccountDailyQuota AccountDailyQuotaConfig `yaml:"account-daily-quota" json:"account-daily-quota"`

	// RequestLimits bounds what a single downstream request may carry. See
	// RequestLimitsConfig.
	RequestLimits RequestLimitsConfig `yaml:"request-limits" json:"request-limits"`

	// CredentialBreaker configures the per-credential Antigravity quota
	// circuit breaker (公益站设置 · 凭证限制). It replaces the old global
	// breaker: instead of pausing ALL upstream traffic when the combined quota
	// drops, each credential trips independently per model family (Gemini and
	// Claude consume separate quotas).
	//
	// When Enabled, a credential whose 5-hour remaining fraction drops to
	// FiveHourPercent (default 10) is held out until its next 5h window reset;
	// a credential whose weekly (7d) remaining fraction drops to WeeklyPercent
	// (default 10) is held out until the next weekly reset (weekly dominates).
	// Tripped credentials are excluded from the credential rotation pool, so
	// requests shift to healthy credentials automatically.
	//
	// Disabled by default: enforcement is off and the old (pre-breaker)
	// behaviour applies.
	CredentialBreaker CredentialBreakerConfig `yaml:"credential-breaker" json:"credential-breaker"`

	// QuotaProbe configures how the Antigravity quota collector probes
	// retrieveUserQuotaSummary. A large credential pool refreshing all at
	// once can trip the upstream per-egress rate limit (RPX), which surfaces
	// as intermittent 403 HTML responses. QPS caps the global probe rate and
	// DirectRatio splits probes deterministically across the direct IP and
	// the configured proxy pool so a single egress cannot take down the
	// whole refresh.
	QuotaProbe QuotaProbeConfig `yaml:"quota-probe" json:"quota-probe"`

	// QuotaUnavailable configures the fail-fast rejection of requests for a
	// model whose Antigravity quota family no credential can serve: every
	// candidate is held back by the per-credential quota breaker or the
	// executor's reactive 429 ban. Such a request is answered immediately with
	// HTTP 400 naming the model, the family and the earliest known reset,
	// instead of rotating through exhausted credentials and burning a 429
	// storm. It is enabled by default and only ever fires on quota state the
	// proxy already holds: a missing quota cache, a transiently rate-limited
	// pool or a single cooling credential keep the previous behaviour.
	QuotaUnavailable QuotaUnavailableConfig `yaml:"quota-unavailable" json:"quota-unavailable"`

	// EgressPool routes every Antigravity request through the single-port
	// egress gateway, which owns the credential -> egress-IP assignment. See
	// EgressPoolConfig.
	EgressPool EgressPoolConfig `yaml:"egress-pool" json:"egress-pool"`

	// PoolCredentialLimit caps how many credentials the shared pool may hold.
	// It applies to BOTH user file uploads (gateway /portal/creds/upload) and
	// newly generated OAuth credentials (proxy-side Antigravity flow), so one
	// operator-visible knob controls the whole pool.
	//
	// When the struct is all-zero (not configured), the legacy default applies:
	// enabled, max 50. MaxCreds <= 0 also disables enforcement.
	PoolCredentialLimit PoolCredentialLimitConfig `yaml:"pool-credential-limit" json:"pool-credential-limit"`

	// PassthroughHeaders controls whether upstream response headers are forwarded to downstream clients.
	// Default is false (disabled).
	PassthroughHeaders bool `yaml:"passthrough-headers" json:"passthrough-headers"`

	// Streaming configures server-side streaming behavior (keep-alives and safe bootstrap retries).
	Streaming StreamingConfig `yaml:"streaming" json:"streaming"`

	// NonStreamKeepAliveInterval controls how often blank lines are emitted for non-streaming responses.
	// <= 0 disables keep-alives. Value is in seconds.
	NonStreamKeepAliveInterval int `yaml:"nonstream-keepalive-interval,omitempty" json:"nonstream-keepalive-interval,omitempty"`
}

// ClaudeCodeConfig configures Claude Code compatibility behavior.
type ClaudeCodeConfig struct {
	// DisableCloakingModelList disables model ID cloaking in Anthropic model list responses.
	DisableCloakingModelList bool `yaml:"disable-cloaking-model-list" json:"disable-cloaking-model-list"`
}

// StreamingConfig holds server streaming behavior configuration.
type StreamingConfig struct {
	// KeepAliveSeconds controls how often the server emits SSE heartbeats (": keep-alive\n\n").
	// <= 0 disables keep-alives. Default is 0.
	KeepAliveSeconds int `yaml:"keepalive-seconds,omitempty" json:"keepalive-seconds,omitempty"`

	// FirstChunkHeartbeatSeconds bounds how long a streaming handler waits for the
	// first upstream chunk before committing the response and heartbeating. The
	// wait is otherwise a completely idle socket, which clients read as a dead
	// connection on the slow models. Unset uses the built-in default; a negative
	// value disables the guard.
	FirstChunkHeartbeatSeconds int `yaml:"first-chunk-heartbeat-seconds,omitempty" json:"first-chunk-heartbeat-seconds,omitempty"`

	// BootstrapRetries controls how many times the server may retry a streaming request before any bytes are sent,
	// to allow auth rotation / transient recovery.
	// <= 0 disables bootstrap retries. Default is 0.
	BootstrapRetries int `yaml:"bootstrap-retries,omitempty" json:"bootstrap-retries,omitempty"`
}

// CredentialBreakerConfig configures the per-credential quota breaker.
// See SDKConfig.CredentialBreaker for semantics.
type CredentialBreakerConfig struct {
	// Enabled turns on per-credential breaker enforcement.
	Enabled bool `yaml:"enabled" json:"enabled"`

	// FiveHourPercent is the 5h remaining-fraction threshold (0..100) at/below
	// which a credential trips until the next 5h window. 0 disables the 5h
	// breaker; values > 100 are clamped to 100.
	FiveHourPercent float64 `yaml:"five-hour-percent" json:"five-hour-percent"`

	// WeeklyPercent is the weekly (7d) remaining-fraction threshold (0..100)
	// at/below which a credential trips until the next weekly reset. 0 disables
	// the weekly breaker; values > 100 are clamped to 100.
	WeeklyPercent float64 `yaml:"weekly-percent" json:"weekly-percent"`
}

// QuotaProbeConfig configures the Antigravity quota collector's probing
// behaviour. See SDKConfig.QuotaProbe for context.
type QuotaProbeConfig struct {
	// Enabled enables rate limiting / egress splitting. When false or the
	// struct is all-zero, the legacy behaviour is kept (no pacing, all probes
	// go through the configured proxy).
	Enabled bool `yaml:"enabled" json:"enabled"`

	// QPS caps the global probe rate across ALL credentials per second
	// (token-bucket, burst = QPS). 0 or negative falls back to the built-in
	// default of 3 req/s so a 500-credential refresh takes ~3 minutes and
	// stays under the upstream RPX floor. When Enabled is false QPS is unused.
	QPS float64 `yaml:"qps" json:"qps"`

	// DirectRatio is the fraction of credentials (deterministic by email hash)
	// whose quota probes go out over the direct IP instead of the configured
	// proxy pool. 0..1. Values outside the range are clamped. Default 0.5
	// splits the credential pool half/half so the proxy egress only carries
	// half the RPX pressure.
	DirectRatio float64 `yaml:"direct-ratio" json:"direct-ratio"`

	// ForceAsync makes /api/quota/antigravity?force=1 trigger a background
	// refresh and return the currently cached entries immediately instead of
	// synchronously probing every credential (which can stall the HTTP
	// request for minutes on a large pool). Default false keeps the legacy
	// synchronous behaviour.
	ForceAsync bool `yaml:"force-async" json:"force-async"`
}

// defaultQuotaProbeQPS is the built-in probe rate when QPS is unset.
const defaultQuotaProbeQPS = 3.0

// defaultQuotaProbeDirectRatio is the built-in direct-IP fraction when
// DirectRatio is unset or out of [0,1].
const defaultQuotaProbeDirectRatio = 0.5

// EffectiveQuotaProbe normalizes a possibly-unset config into effective values.
func EffectiveQuotaProbe(cfg QuotaProbeConfig) (enabled bool, qps float64, directRatio float64, forceAsync bool) {
	enabled = cfg.Enabled
	qps = cfg.QPS
	if qps <= 0 {
		qps = defaultQuotaProbeQPS
	}
	directRatio = cfg.DirectRatio
	if directRatio < 0 || directRatio > 1 {
		directRatio = defaultQuotaProbeDirectRatio
	}
	forceAsync = cfg.ForceAsync
	return enabled, qps, directRatio, forceAsync
}

// QuotaUnavailableConfig configures the fail-fast rejection of requests for a
// model whose Antigravity quota family no credential can serve.
// See SDKConfig.QuotaUnavailable for semantics.
type QuotaUnavailableConfig struct {
	// Enabled turns the fail-fast rejection on or off. It is unset (nil) by
	// default, which means enabled; set it to false to keep the previous
	// behaviour of rotating through the credential pool.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

// EffectiveQuotaUnavailable reports whether the fail-fast rejection of
// unservable model families is enabled, applying the default (enabled) when the
// operator left the option unset.
func EffectiveQuotaUnavailable(cfg QuotaUnavailableConfig) bool {
	return cfg.Enabled == nil || *cfg.Enabled
}

// QuotaUnavailableDisabled reports whether the fail-fast rejection must be
// switched off, i.e. EffectiveQuotaUnavailable negated. It is the value the
// credential scheduler is configured with.
func QuotaUnavailableDisabled(cfg QuotaUnavailableConfig) bool {
	return !EffectiveQuotaUnavailable(cfg)
}

// PoolCredentialLimitConfig caps the total number of credentials the shared
// pool may hold. An all-zero value means "not configured" and resolves to the
// legacy default (enabled, 50). MaxCreds <= 0 disables enforcement even when
// Enabled is true.
type PoolCredentialLimitConfig struct {
	// Enabled turns on pool-size enforcement.
	Enabled bool `yaml:"enabled" json:"enabled"`

	// MaxCreds is the maximum number of credentials allowed in the shared pool
	// (uploaded + OAuth-generated). <= 0 disables the cap.
	MaxCreds int `yaml:"max-creds" json:"max-creds"`
}

// DefaultPoolCredentialLimit is the legacy hard limit before this became
// configurable: enabled, 50 credentials.
const DefaultPoolCredentialLimit = 50

// EffectivePoolCredentialLimit normalizes a possibly-unset config into its
// effective (enabled, max) values: an all-zero config keeps the legacy default.
func EffectivePoolCredentialLimit(cfg PoolCredentialLimitConfig) (enabled bool, max int) {
	if !cfg.Enabled && cfg.MaxCreds == 0 {
		return true, DefaultPoolCredentialLimit
	}
	if cfg.MaxCreds <= 0 {
		return false, 0
	}
	return cfg.Enabled, cfg.MaxCreds
}

// Quota families: the independent daily budgets an account can consume. Each one
// is counted and limited on its own, so draining one never eats another's budget.
const (
	// QuotaFamilyGemini is the general family: Gemini and every model that is not
	// grouped elsewhere.
	QuotaFamilyGemini = "gemini"
	// QuotaFamilyClaude is the Claude family (Antigravity Claude models).
	QuotaFamilyClaude = "claude"
	// QuotaFamilyDeepseek is the Deepseek family, served by the Freebuff V4.1
	// Flash tier.
	QuotaFamilyDeepseek = "deepseek"
)

// QuotaFamilies lists every quota family in display order. Accounting, usage
// reporting and the reset-code sweep all walk this one list so a family cannot be
// enforced in one place and forgotten in another.
var QuotaFamilies = []string{QuotaFamilyGemini, QuotaFamilyClaude, QuotaFamilyDeepseek}

// DefaultDeepseekDailyBudget is the shipped daily budget of the Deepseek family:
// zero. The family has no base allowance at all — it is earned through Freebuff
// contributions (DefaultDeepseekFreebuffBonus per live bound Freebuff
// credential), so an account that contributed nothing has nothing to spend here.
//
// Zero is a real zero for every family: no family reads a cleared initial as
// "no limit" any more (see quotaZeroBudgetIsUnlimited). Shipping a zero base
// therefore refuses calls instead of silently making the family unlimited.
const DefaultDeepseekDailyBudget = 0

// DefaultDeepseekFreebuffBonus is the shipped per-credential bonus of the Deepseek
// family: every live Freebuff credential bound to an account adds this to that
// account's Deepseek budget. It is deliberately separate from the flat
// DefaultDeepseekDailyBudget base and from the shared free/pro bonuses, because
// the Deepseek family is served by Freebuff alone — contributing an Antigravity
// credential must not raise it, and a Freebuff contribution must.
const DefaultDeepseekFreebuffBonus = 50

// RequestLimitsConfig bounds the size of one downstream request.
//
// The gate applies before any upstream work: a rejected request costs no quota
// and no credential slot. The estimate is character-density based rather than a
// real tokenizer (see internal/api/input_token_limit.go), so the limit is a
// budget, not an accounting figure.
type RequestLimitsConfig struct {
	// MaxInputTokens is the largest prompt a single request may carry, in
	// estimated tokens. Unset (nil) keeps the shipped default of 300000; an
	// explicit 0 or a negative value disables the gate.
	//
	// The default matches the largest context the pool's models actually serve
	// with headroom, so a client that hits this limit was already going to be
	// rejected upstream or to spend a whole quota window on one call.
	MaxInputTokens *int `yaml:"max-input-tokens,omitempty" json:"max-input-tokens,omitempty"`
}

// AccountDailyQuotaConfig configures the per-Discord-account daily successful
// call budget. See SDKConfig.AccountDailyQuota for semantics.
type AccountDailyQuotaConfig struct {
	// Enabled turns on enforcement (and counting) for all gateway accounts.
	Enabled bool `yaml:"enabled" json:"enabled"`

	// Initial is the base daily successful-call budget every account starts
	// with. A value <= 0 combined with no credential bonuses means the account
	// is unlimited — except in the Deepseek family, where a zero budget grants no
	// calls at all (see DeepseekInitial).
	Initial int `yaml:"initial" json:"initial"`

	// FreeBonus is added to an account's daily budget per bound free-tier
	// credential.
	FreeBonus int `yaml:"free-bonus" json:"free-bonus"`

	// ProBonus is added to an account's daily budget per bound pro-tier
	// credential. Non-free tiers (pro / elite / ...) all count as pro.
	ProBonus int `yaml:"pro-bonus" json:"pro-bonus"`

	// ClaudeInitial / ClaudeFreeBonus / ClaudeProBonus configure the
	// Claude-family budget independently of the general (Gemini / other)
	// budget. They use the same relative semantics as Initial / FreeBonus /
	// ProBonus: ClaudeInitial is the base budget and the free/pro credential
	// bonuses (shared with the general budget — same bound-credential counts)
	// are added per bound credential.
	ClaudeInitial   int `yaml:"claude-initial" json:"claude-initial"`
	ClaudeFreeBonus int `yaml:"claude-free-bonus" json:"claude-free-bonus"`
	ClaudeProBonus  int `yaml:"claude-pro-bonus" json:"claude-pro-bonus"`

	// DeepseekInitial / DeepseekFreeBonus / DeepseekProBonus configure the
	// Deepseek-family budget (the Freebuff V4.1 Flash tier) independently of the
	// general and Claude budgets.
	//
	// DeepseekInitial has no shipped value (0): the family is earned per live
	// Freebuff credential, so an account that contributed nothing may make no
	// Deepseek calls at all. Zero here means zero, NOT the "no limit" that a
	// cleared initial means for the other families — setting this to 0 on purpose
	// is what keeps the family contribution-funded. Both tier bonuses are 0 as
	// well, so contributing an Antigravity credential does not raise it through
	// the shared free/pro counts.
	DeepseekInitial   int `yaml:"deepseek-initial" json:"deepseek-initial"`
	DeepseekFreeBonus int `yaml:"deepseek-free-bonus" json:"deepseek-free-bonus"`
	DeepseekProBonus  int `yaml:"deepseek-pro-bonus" json:"deepseek-pro-bonus"`

	// DeepseekFreebuffBonus is added to an account's Deepseek-family budget per
	// live bound *Freebuff* credential. It is the one provider-specific bonus:
	// the tier bonuses above are shared across the families that pay them and
	// cannot tell a Freebuff credential from an Antigravity one, so the Deepseek
	// family rewards Freebuff contributions through this field instead. The
	// shipped value is 50, and it is the family's whole allowance: DeepseekInitial
	// ships as 0.
	DeepseekFreebuffBonus int `yaml:"deepseek-freebuff-bonus" json:"deepseek-freebuff-bonus"`

	// CacheRefundEnabled turns on the Claude cache refund: when a Claude call's
	// prompt hits the upstream prompt cache, part of what it consumed is given
	// back as quota units (see internal/api/cache_refund.go). It applies to the
	// Claude family only and is off unless the operator turns it on, either
	// here or at runtime through /v0/management/quota/cache-refund.
	CacheRefundEnabled bool `yaml:"cache-refund-enabled" json:"cache-refund-enabled"`
}
