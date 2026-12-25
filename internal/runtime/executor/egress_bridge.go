package executor

// Bridge between the Antigravity executor and whichever egress layer is
// active.
//
// Two layers exist:
//   - egresspool (cmd/egressd): single SOCKS5 port, credential identity in the
//     username, node assignment and migration owned by the gateway. When it is
//     enabled it is the only layer that may act on a failure.
//   - the legacy rotation pool (pool_manager.go): a shared mihomo group whose
//     node is pinned through the controller before each request. Kept as the
//     fallback so the gateway can be switched off without reverting code.
//
// Doing both at once is what made the old topology contradictory: the executor
// pinned a node on a controller group while the request itself left through a
// statically assigned per-credential port, so the pin had no effect on the
// traffic and the two views of "which IP served this credential" disagreed.

import (
	"context"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/egresspool"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// Failure kinds, deliberately independent of either layer's vocabulary.
const (
	egressFailTransport = "transport" // the tunnel broke: EOF, timeout, reset
	egressFailGeo       = "geo"       // upstream refused this location
	egressFailEdge      = "edge"      // front end served a block page
	egressFailQuota     = "quota"     // account quota exhausted
	egressFailAccount   = "account"   // credential-level permission problem
)

// pinEgressNode selects an egress for this credential before the request.
//
// With the gateway enabled this returns "" on purpose: the gateway assigns the
// node from the SOCKS5 username, so there is nothing to pin and closing idle
// connections would only throw away a pool that is already credential-scoped.
func pinEgressNode(ctx context.Context, cfg *config.Config, httpClient interface {
	CloseIdleConnections()
}, authID string) string {
	if egresspool.Enabled(cfg) {
		return ""
	}
	node := pool(cfg).PinNodeFor(ctx, authID)
	if node != "" && httpClient != nil {
		httpClient.CloseIdleConnections()
	}
	return node
}

// egressFailure attributes an upstream failure to the egress layer in use.
// pinnedNode is the legacy pin ("" under the gateway); detail is whatever the
// caller can cheaply say about the failure and is truncated downstream.
func egressFailure(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, pinnedNode, kind, detail string) {
	if auth == nil {
		return
	}
	if egresspool.Enabled(cfg) {
		egresspool.Report(cfg, auth.ID, kind, detail)
		return
	}
	if pinnedNode == "" {
		return
	}
	switch kind {
	case egressFailTransport:
		pool(cfg).ReportFailure(pinnedNode, "transport error")
	case egressFailGeo:
		pool(cfg).KickNode(pinnedNode, "location-blocked")
	case egressFailEdge:
		pool(cfg).SoftBanNode(pinnedNode, "edge-403", poolEdgeBlockSoftBanDuration)
	}
}

// egressDetail clips a failure body to something a log line can carry.
func egressDetail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 200 {
		return s
	}
	return s[:200]
}
