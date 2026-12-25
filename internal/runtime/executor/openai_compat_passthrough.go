package executor

// Client-header passthrough for OpenAI-compatible channels.
//
// 背景：绝大多数上游是 Anthropic / Google 自家的形状，网关会刻意重建请求头
// （wire profile、cloak），因为「像不像官方客户端」直接决定能不能用。聚合网关
// 恰好相反 —— 它靠客户端自己的头做路由、计费与诊断，重建过的头会让同一个模型
// 在网关里表现得和直连不一样（实测差异是自己加的一层 x-litellm-* 丢失后，
// 上游把请求判成低优先级）。
//
// 所以做成渠道级开关，默认关闭：打开后客户端带什么就送什么，只有一条不能动 ——
// 鉴权头必须还是本渠道的 key，否则任何人都能用自己的 key 覆盖渠道凭证。

import (
	"net/http"
	"strings"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// openAICompatHeaderPassthroughSkip lists the client headers that must never
// reach an OpenAI-compatible upstream, even when the channel opted in.
//
// Two groups. Hop-by-hop headers belong to this connection and would corrupt or
// be rejected by the next one. Credential headers decide who pays: forwarding
// the caller Authorization would replace the channel key with whatever the
// client sent, breaking billing and letting any caller point the channel at
// their own account.
var openAICompatHeaderPassthroughSkip = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Connection":    {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
	"Host":                {},
	"Content-Length":      {},
	"Content-Type":        {},
	"Accept-Encoding":     {},
	"Authorization":       {},
	"X-Api-Key":           {},
	"Cookie":              {},
	"Forwarded":           {},
	"X-Forwarded-For":     {},
	"X-Forwarded-Host":    {},
	"X-Forwarded-Proto":   {},
	"X-Real-Ip":           {},
	"Cf-Connecting-Ip":    {},
}

// applyClientHeaderPassthrough copies the caller headers onto an outgoing
// provider request when the channel asked for it (see
// OpenAICompatibility.PassthroughClientHeaders).
//
// Call it after the channel headers and auth are in place: it only fills in what
// the client sent, and the skip list keeps the credential intact.
func (e *OpenAICompatExecutor) applyClientHeaderPassthrough(httpReq *http.Request, auth *cliproxyauth.Auth, opts cliproxyexecutor.Options) {
	if httpReq == nil || len(opts.Headers) == 0 {
		return
	}
	if !e.compatPassthroughEnabled(auth) {
		return
	}
	connectionScoped := map[string]struct{}{}
	for _, raw := range opts.Headers.Values("Connection") {
		for _, name := range strings.Split(raw, ",") {
			if name = strings.TrimSpace(name); name != "" {
				connectionScoped[http.CanonicalHeaderKey(name)] = struct{}{}
			}
		}
	}
	for key, values := range opts.Headers {
		canonical := http.CanonicalHeaderKey(key)
		if _, skip := openAICompatHeaderPassthroughSkip[canonical]; skip {
			continue
		}
		if _, scoped := connectionScoped[canonical]; scoped {
			continue
		}
		if len(values) == 0 {
			continue
		}
		httpReq.Header[canonical] = append([]string(nil), values...)
	}
}

// compatPassthroughEnabled reports whether this channel opted into client-header
// passthrough.
//
// 凭证属性优先，配置快照兜底：门户新建渠道走单条增量写入，执行器持有的
// *config.Config 是构造时那一份，新渠道在它里面根本不存在 —— 只查配置的话，
// 用户刚绑好的一把 windfarbet key 会稳定丢掉请求头，重启之后才「突然好了」。
// 属性由 config synthesizer 写入，随 auth 一起注册/刷新，跟快照新旧无关。
func (e *OpenAICompatExecutor) compatPassthroughEnabled(auth *cliproxyauth.Auth) bool {
	if auth != nil && auth.Attributes != nil {
		raw, ok := auth.Attributes[cliproxyauth.AttributePassthroughClientHeaders]
		if ok {
			switch strings.ToLower(strings.TrimSpace(raw)) {
			case "true", "1", "yes", "on":
				return true
			case "false", "0", "no", "off":
				return false
			}
		}
	}
	compat := e.resolveCompatConfig(auth)
	return compat != nil && compat.PassthroughClientHeaders
}
