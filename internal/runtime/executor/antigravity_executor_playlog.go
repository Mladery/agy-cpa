package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

// Native Antigravity clients stream telemetry to play.googleapis.com/log
// (clearcut LogRequest protobuf). Captured native behavior:
//
//   - a startup burst: several bodies within the first minute (app-state load,
//     user-config, feature-flag dumps, tier/region info)
//   - afterwards event-driven traffic at low frequency
//   - headers are exactly: content-type octet-stream, Authorization Bearer,
//     content-length, accept-encoding gzip, User-Agent Go-http-client/2.0
//   - machineId is sent as an EMPTY string even by real clients
//
// This file replays captured templates with per-credential substitutions
// (timestamps always; tier/region when known) on a per-credential session.

const (
	playlogURL            = "https://play.googleapis.com/log"
	playlogRequestTimeout = 10 * time.Second
	playlogBurstCount     = 3 // bodies sent in the startup burst
	playlogBurstGap       = 4 * time.Second
	playlogIdleMin        = 45 * time.Second // post-burst cadence window
	playlogIdleMax        = 150 * time.Second
)

type playlogSession struct {
	auth   *cliproxyauth.Auth
	client *http.Client
	stopCh chan struct{}
	once   sync.Once
}

var (
	playlogSessionsMu sync.Mutex
	playlogSessions   = map[string]*playlogSession{}
)

// buildPlaylogBody re-encodes template idx with fresh timestamps and optional
// tier/region overrides. Overrides only apply when the template actually
// carries those fields; empty-string tier stays empty for free-tier accounts.
func buildPlaylogBody(templateIdx int, now time.Time, tier, region string) ([]byte, bool) {
	var tpl []byte
	switch templateIdx {
	case 0:
		tpl = playlogTemplate226
	case 1:
		tpl = playlogTemplate1679
	default:
		return nil, false
	}
	root, ok := pbParse(tpl)
	if !ok {
		return nil, false
	}
	pbDeepParse(root, 0)
	ms := uint64(now.UnixMilli())

	// top-level field4 = request_time_ms
	if f4 := pbFind(root, 4); f4 != nil && f4.wireType == 0 {
		f4.varint, f4.hasVarint = ms, true
	}
	// nested LogEvent field3.field1 = event_time_ms
	if f3 := pbFind(root, 3); f3 != nil && f3.isMessage {
		if ev := pbFind(f3, 1); ev != nil && ev.wireType == 0 {
			ev.varint, ev.hasVarint = ms, true
		}
		// ClientInfo sub-block: app/version/os/arch/tier/region live inside a
		// nested source-extension message. Locate by walking field6 subtree.
		if f6 := pbFind(f3, 6); f6 != nil && f6.isMessage {
			setStringField(f6, tierRegionSlotTier, tier)
			setStringField(f6, tierRegionSlotRegion, region)
		}
	}
	out := pbEncode(root)
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// Field numbers inside the ClientInfo block where tier and region strings sit,
// identified from captures (b2 01 => field22, ca 01 => field25).
const (
	tierRegionSlotTier   = 22
	tierRegionSlotRegion = 25
)

func setStringField(parent *pbNode, fieldNum uint64, value string) {
	if value == "" {
		return
	}
	for _, c := range parent.children {
		if c.fieldNum == fieldNum && c.wireType == 2 {
			c.bytes = []byte(value)
			c.children = nil
			c.isMessage = false
			return
		}
	}
}

func (s *playlogSession) send(body []byte) error {
	token := playlogAccessToken(s.auth)
	if token == "" {
		return errNoToken
	}
	ctx, cancel := context.WithTimeout(context.Background(), playlogRequestTimeout)
	defer cancel()
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, playlogURL, bytes.NewReader(body))
	if errReq != nil {
		return errReq
	}
	httpReq.Header.Set("Content-Type", "application/octet-stream")
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept-Encoding", "gzip")
	httpReq.Header.Set("User-Agent", "Go-http-client/2.0")
	resp, errDo := s.client.Do(httpReq)
	if errDo != nil {
		return errDo
	}
	drainAndClose(resp)
	log.Debugf("playlog[%s]: status=%d body=%dB", credentialLabel(s.auth), resp.StatusCode, len(body))
	return nil
}

type simpleErr string

func (e simpleErr) Error() string { return string(e) }

const errNoToken = simpleErr("no access token")

// credentialLabel is a compact log identifier.
func credentialLabel(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return "?"
	}
	id := antigravityTransportScope(auth)
	if len(id) > 24 {
		id = id[:24]
	}
	return id
}

// run drives the full lifecycle: startup burst then idle-cadence heartbeats.
func (s *playlogSession) run(tier, region string) {
	now := time.Now()
	// Startup burst mirrors the native boot sequence shape.
	bodies := []struct{ idx int }{{0}, {1}, {0}}
	sent := 0
	for i, b := range bodies {
		body, ok := buildPlaylogBody(b.idx, now.Add(time.Duration(i)*playlogBurstGap), tierFor(i, tier), region)
		if !ok {
			continue
		}
		time.Sleep(playlogBurstGap)
		if errSend := s.send(body); errSend == nil {
			sent++
		} else if errSend == errNoToken {
			// Token not ready yet; retry once later in idle loop instead of spinning.
			break
		}
	}
	_ = sent

	rng := newJitterSource()
	for {
		select {
		case <-s.stopCh:
			return
		case <-time.After(idleWindow(rng)):
		}
		body, ok := buildPlaylogBody(0, time.Now(), tier, region)
		if !ok {
			continue
		}
		if errSend := s.send(body); errSend == errNoToken {
			continue
		}
	}
}

func tierFor(idx int, tier string) string {
	// The first burst body natively carries no tier (pre-auth state); the
	// second carries the account's tier and region.
	if idx == 0 {
		return ""
	}
	return tier
}

func idleWindow(rng *jitterSource) time.Duration {
	delta := rng.int63n(int64(playlogIdleMax - playlogIdleMin))
	return playlogIdleMin + time.Duration(delta)
}

type jitterSource struct {
	mu sync.Mutex
	st [32]byte
	i  int
}

func newJitterSource() *jitterSource {
	j := &jitterSource{}
	seed := time.Now().UnixNano()
	var b [8]byte
	for i := 0; i < 8; i++ {
		b[i] = byte(seed >> (8 * i))
	}
	sum := sha256Sum(b[:])
	copy(j.st[:], sum)
	return j
}

func (j *jitterSource) int63n(max int64) int64 {
	if max <= 0 {
		return 0
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.i+8 > len(j.st) {
		sum := sha256Sum(j.st[:])
		copy(j.st[:], sum)
		j.i = 0
	}
	v := int64(uint64(j.st[j.i]) | uint64(j.st[j.i+1])<<8 |
		uint64(j.st[j.i+2])<<16 | uint64(j.st[j.i+3])<<24 |
		uint64(j.st[j.i+4])<<32 | uint64(j.st[j.i+5])<<40 |
		uint64(j.st[j.i+6])<<48 | uint64(j.st[j.i+7])<<56)
	j.i += 8
	if v < 0 {
		v = -v
	}
	return v % max
}

// startPlaylogForCredential launches one telemetry session per credential.
// Repeated calls with the same credential ID are no-ops. Tier is resolved
// lazily on first send from cached loadCodeAssist data when available.
func startPlaylogForCredential(credentialID string, auth *cliproxyauth.Auth) {
	playlogSessionsMu.Lock()
	if _, exists := playlogSessions[credentialID]; exists {
		playlogSessionsMu.Unlock()
		return
	}
	sess := &playlogSession{
		auth:   auth,
		client: &http.Client{Timeout: playlogRequestTimeout},
		stopCh: make(chan struct{}),
	}
	playlogSessions[credentialID] = sess
	playlogSessionsMu.Unlock()

	go sess.run(resolveCredentialTier(auth), resolveCredentialRegion(auth))
}

// resolveCredentialTier prefers the real paidTier from cached
// loadCodeAssist-derived credit balances; falls back to empty so free
// accounts keep the empty-tier capture shape.
func resolveCredentialTier(auth *cliproxyauth.Auth) string {
	if auth == nil || auth.ID == "" {
		return ""
	}
	if bal, ok := antigravityCreditsBalanceByAuth.Load(auth.ID); ok {
		if bal, ok := bal.(antigravityCreditsBalance); ok && bal.PaidTierID != "" {
			return bal.PaidTierID
		}
	}
	return ""
}

// Region reporting follows the real egress country of the upstream traffic:
// the value is probed through the same proxy chain the credential uses and
// cached, so a Japan exit reports JP, a US exit reports US. Falls back to the
// captured default (US) only when the probe fails.
const (
	regionProbeURL         = "https://ipinfo.io/country"
	regionProbeTimeout     = 8 * time.Second
	regionCacheTTL         = 30 * time.Minute
	regionFallbackFallback = "US"
)

var (
	regionMu       sync.RWMutex
	regionCacheVal string
	regionCacheAt  time.Time
)

func resolveCredentialRegion(auth *cliproxyauth.Auth) string {
	regionMu.RLock()
	if regionCacheVal != "" && time.Since(regionCacheAt) < regionCacheTTL {
		v := regionCacheVal
		regionMu.RUnlock()
		return v
	}
	regionMu.RUnlock()

	cc := probeExitCountry(playlogAuthProxyURL(auth))
	if cc == "" {
		cc = regionFallbackFallback
	}

	regionMu.Lock()
	regionCacheVal = cc
	regionCacheAt = time.Now()
	regionMu.Unlock()
	log.Debugf("playlog: egress country=%s", cc)
	return cc
}

func probeExitCountry(proxyURL string) string {
	client := &http.Client{Timeout: regionProbeTimeout}
	if strings.TrimSpace(proxyURL) != "" {
		if tr, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL); errBuild == nil && tr != nil {
			client = &http.Client{Transport: tr, Timeout: regionProbeTimeout}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), regionProbeTimeout)
	defer cancel()
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodGet, regionProbeURL, nil)
	if errReq != nil {
		return ""
	}
	resp, errDo := client.Do(httpReq)
	if errDo != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return ""
	}
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, 16))
	_ = resp.Body.Close()
	if errRead != nil {
		return ""
	}
	cc := strings.ToUpper(strings.TrimSpace(string(raw)))
	if len(cc) != 2 {
		return ""
	}
	for _, c := range cc {
		if c < 'A' || c > 'Z' {
			return ""
		}
	}
	return cc
}

func playlogAuthProxyURL(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	return strings.TrimSpace(auth.ProxyURL)
}

func playlogAccessToken(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if tok, ok := auth.Metadata["access_token"].(string); ok {
		return strings.TrimSpace(tok)
	}
	return ""
}

func sha256Sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}
