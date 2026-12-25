package nebula

import (
	"net/http"
	"strings"
)

// Several of the upstream gateways in the pool only serve "coding clients" and
// answer 403 client_not_allowed to anything else — including Go's default
// "Go-http-client/1.1". The identity below is sent instead of whatever the
// caller used: the caller's UA says nothing about this gateway's identity, and
// a browser hitting the portal would otherwise be refused upstream.
//
// The values are not invented. The claude profile is the exact header set
// captured from a real `claude` CLI run against a local listener; the other
// agents are the UA strings their CLIs advertise. Only harmless marker headers
// are copied — no auth, no beta flags that could change what the upstream
// decides to answer.
const (
	ClientOff       = "off"
	ClientWorkBuddy = "workbuddy"
	ClientCodex     = "codex"
	ClientClaude    = "claude"
	ClientCursor    = "cursor"
	ClientOpenCode  = "opencode"
	ClientZCode     = "zcode"
	ClientCline     = "cline"
	ClientTrae      = "trae"
	ClientCopilot   = "copilot"
	ClientOMP       = "omp"
	ClientDeepSeek  = "deepseek"
)

type clientIdentity struct {
	Key     string
	UA      string
	Headers map[string]string
}

var clientIdentities = []clientIdentity{
	{Key: ClientOff, UA: ""},
	{Key: ClientWorkBuddy, UA: "WorkBuddy/1.0"},
	{
		Key: ClientCodex,
		// Gateways that only serve "official interactive coding clients" parse
		// the version out of this UA and answer 403 client_not_allowed below
		// their floor; xingchiapi rejected 0.48.0 and 0.144.1 on 2026-12-14
		// while accepting 0.177.4. This is the cli_version the desktop build on
		// this box reports, verified end to end: a streamed /responses call
		// with exactly this string returns 200 and a normal SSE body. Treat the
		// version as perishable — the same gate rejected a version that was
		// "known good" a few months earlier.
		UA: "codex_cli_rs/0.177.4 (Windows 11; x86_64)",
		Headers: map[string]string{
			"originator": "codex_cli_rs",
		},
	},
	{
		Key: ClientClaude,
		UA:  "claude-cli/2.0.55 (external, sdk-cli)",
		Headers: map[string]string{
			"x-app":            "cli",
			"x-stainless-lang": "js",
		},
	},
	{Key: ClientCursor, UA: "cursor/0.44.11"},
	{Key: ClientOpenCode, UA: "opencode/0.5.2"},
	// The rest are here for gateways whose whitelist names these clients
	// explicitly (xingchiapi rejects anything else with client_not_allowed).
	// Every UA below was accepted by such a gateway; the version numbers are
	// the ones it saw.
	{Key: ClientZCode, UA: "zcode/1.2.0"},
	{Key: ClientCline, UA: "cline/3.9.1"},
	{Key: ClientTrae, UA: "trae/1.5.3"},
	{Key: ClientCopilot, UA: "GitHubCopilotChat/0.26.7"},
	{Key: ClientOMP, UA: "omp/1.0.0"},
	{Key: ClientDeepSeek, UA: "deepseek-harness/1.0.0"},
}

// ClientIdentityView is what the management panel needs to render the picker.
type ClientIdentityView struct {
	Key string `json:"key"`
	UA  string `json:"ua"`
}

// ClientIdentities lists the identities a channel can wear, "off" first.
func ClientIdentities() []ClientIdentityView {
	out := make([]ClientIdentityView, 0, len(clientIdentities))
	for _, id := range clientIdentities {
		out = append(out, ClientIdentityView{Key: id.Key, UA: id.UA})
	}
	return out
}

// normalizeClient maps anything unknown to the default identity, so an old
// endpoints.json (no "client" key at all) keeps behaving like before.
func normalizeClient(raw string) string {
	key := strings.ToLower(strings.TrimSpace(raw))
	if key == "" {
		return ClientWorkBuddy
	}
	for _, id := range clientIdentities {
		if id.Key == key {
			return key
		}
	}
	return ClientWorkBuddy
}

func identityFor(key string) clientIdentity {
	key = normalizeClient(key)
	for _, id := range clientIdentities {
		if id.Key == key {
			return id
		}
	}
	return clientIdentities[1]
}

// applyClientIdentity stamps the channel's chosen identity onto an outgoing
// request. Channel-specific headers are applied by the caller afterwards, so an
// operator can always override a single field by hand.
func applyClientIdentity(req *http.Request, ep Endpoint) {
	id := identityFor(ep.Client)
	if id.Key == ClientOff {
		// Leave the header untouched: net/http then sends its own default,
		// which is exactly what "off" should look like.
		return
	}
	if id.UA != "" {
		req.Header.Set("user-agent", id.UA)
	}
	for k, v := range id.Headers {
		req.Header.Set(k, v)
	}
}
