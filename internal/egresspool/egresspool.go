// Package egresspool is the proxy-side client of the single-port egress
// gateway (cmd/egressd).
//
// Two things live here: the SOCKS5 URL a credential must use, whose username
// carries the credential identity, and the failure report that lets the gateway
// blacklist an egress node and migrate every credential that shared it.
package egresspool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// Failure reasons the gateway understands. Only the node-attributable ones let
// it blacklist an egress; account-level failures must never move a whole IP.
const (
	ReasonTransport = "transport" // EOF / timeout / reset on the tunnel itself
	ReasonGeoBlock  = "geo"       // upstream refused this location
	ReasonEdgeBlock = "edge"      // front end answered with a block page
	ReasonQuota     = "quota"     // account quota exhausted
	ReasonAccount   = "account"   // credential-level 403
)

const (
	defaultReportCooldown = 60 * time.Second
	controlCallTimeout    = 3 * time.Second
	maxDetailLen          = 300
)

// CredentialKey derives the stable per-credential identifier carried in the
// SOCKS5 username. It must stay byte-identical to egressd.CredentialKey: the
// gateway maps that username to an egress node, so a mismatch silently sends
// every credential to the wrong IP.
func CredentialKey(authID string) string {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("egressd\x00" + authID))
	return hex.EncodeToString(sum[:8])
}

// Enabled reports whether the pool is configured well enough to carry traffic.
func Enabled(cfg *config.Config) bool {
	if cfg == nil || !cfg.EgressPool.Enabled {
		return false
	}
	return strings.TrimSpace(cfg.EgressPool.SocksAddr) != ""
}

// ProxyURL renders the SOCKS5 URL for one credential. The password is a fixed
// placeholder: the gateway authenticates on the username alone and never checks
// the secret, because the listener is bound to loopback.
func ProxyURL(cfg *config.Config, authID string) string {
	if !Enabled(cfg) {
		return ""
	}
	key := CredentialKey(authID)
	if key == "" {
		return ""
	}
	return "socks5://" + key + ":x@" + strings.TrimSpace(cfg.EgressPool.SocksAddr)
}

// reportCooldown bounds how often one credential may knock on the control
// socket. A 403 storm from a single credential would otherwise flood the
// gateway with identical reports.
var (
	reportMu   sync.Mutex
	reportSeen = make(map[string]time.Time)
)

func reportCooldown(cfg *config.Config) time.Duration {
	if cfg != nil && cfg.EgressPool.ReportCooldownSeconds > 0 {
		return time.Duration(cfg.EgressPool.ReportCooldownSeconds) * time.Second
	}
	return defaultReportCooldown
}

func allowReport(cfg *config.Config, key string) bool {
	window := reportCooldown(cfg)
	now := time.Now()

	reportMu.Lock()
	defer reportMu.Unlock()
	if last, ok := reportSeen[key]; ok && now.Sub(last) < window {
		return false
	}
	reportSeen[key] = now
	// Opportunistic sweep so the map cannot grow without bound across a long run.
	if len(reportSeen) > 4096 {
		for k, at := range reportSeen {
			if now.Sub(at) > window {
				delete(reportSeen, k)
			}
		}
	}
	return true
}

type controlRequest struct {
	Cred   string `json:"cred"`
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

// Report tells the gateway that this credential could not use its egress node.
// It never blocks: the caller is on a request path and the report is advisory.
func Report(cfg *config.Config, authID, reason, detail string) {
	if !Enabled(cfg) {
		return
	}
	socket := strings.TrimSpace(cfg.EgressPool.ControlSocket)
	if socket == "" {
		return
	}
	key := CredentialKey(authID)
	if key == "" || !allowReport(cfg, key+reason) {
		return
	}
	body, err := json.Marshal(controlRequest{Cred: key, Reason: reason, Detail: clip(detail, maxDetailLen)})
	if err != nil {
		return
	}
	go postControl(socket, body)
}

func postControl(socket string, body []byte) {
	client := &http.Client{
		Timeout: controlCallTimeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
			DisableKeepAlives: true,
		},
	}
	req, err := http.NewRequest(http.MethodPost, "http://egressd/fail", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		log.Debugf("egresspool: report failed: %v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Debugf("egresspool: report status %d", resp.StatusCode)
	}
}

// ResetReportStateForTests clears the throttle map.
func ResetReportStateForTests() {
	reportMu.Lock()
	reportSeen = make(map[string]time.Time)
	reportMu.Unlock()
}

func clip(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n])
}
