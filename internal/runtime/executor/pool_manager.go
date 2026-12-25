package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	log "github.com/sirupsen/logrus"
)

const (
	poolHealthURLDefault    = "https://www.gstatic.com/generate_204"
	poolHealthTimeout       = 5 * time.Second
	poolHealthFailThreshold = 2
	poolHTTPTimeout         = 10 * time.Second

	// poolSoftBanDuration is how long a node that times out (transport error or
	// health-check miss) stays out of rotation before being allowed back. Public
	// proxy pools blip constantly, so timeout failures only get a temporary soft
	// ban — unlike region-blocked nodes ("User location is not supported"),
	// which are kicked permanently via KickNode.
	poolSoftBanDuration = 10 * time.Minute

	// poolEdgeBlockSoftBanDuration is how long a node that answered with an edge
	// block page (403 HTML from Google's front end) stays out of rotation. Such a
	// block is a property of the node's current egress IP reputation, not of the
	// account, so it is temporary by nature: the node returns on its own and the
	// 10-minute health check keeps proving whether it recovered. Kicking it for
	// good, the way a region block is handled, would silently drain the pool -
	// one block wave removed 61 nodes in a single minute on the production pool.
	poolEdgeBlockSoftBanDuration = 6 * time.Hour
)

// poolManager drives the mihomo/clash rotation pool through its
// external-controller API: it pins a node before each upstream request,
// soft-bans nodes that time out (temporary, they return after a cooldown),
// kicks nodes that are geo-blocked (permanent, until state reset), and runs
// a periodic delay-test loop so dead nodes drop out of the rotation.
type poolManager struct {
	mu sync.Mutex

	controllerURL string
	secret        string
	group         string
	statePath     string
	healthURL     string

	httpClient *http.Client

	loaded   bool
	members  []string             // group members as reported by the controller
	kicked   map[string]string    // node -> reason (permanent: geo-blocked / manual)
	soft     map[string]time.Time // node -> soft-ban expiry (transient timeouts)
	failCnt  map[string]int
	rrIndex  int
	lastNode string // last successfully pinned node

	// Per-credential exclusive binding: each auth owns one node for the whole
	// refresh window, and a node is never shared by two credentials. Bindings
	// are cleared on pool Refresh and when a node is kicked (e.g. geo-blocked),
	// so region problems allow a credential to switch to another node.
	binding  map[string]string // authID -> node
	nodeAuth map[string]string // node -> authID (reverse index)
}

var (
	globalPool     *poolManager
	globalPoolOnce sync.Once
)

// pool returns the process-wide pool manager. It is a no-op stub when the
// pool-controller-url / pool-group config is absent.
func pool(cfg *config.Config) *poolManager {
	if cfg == nil {
		return nil
	}
	globalPoolOnce.Do(func() {
		u := strings.TrimSpace(cfg.PoolControllerURL)
		g := strings.TrimSpace(cfg.PoolGroup)
		if u == "" || g == "" {
			return
		}
		interval := parsePoolDuration(cfg.PoolHealthInterval)
		globalPool = newPoolManager(u, strings.TrimSpace(cfg.PoolControllerSecret), g, strings.TrimSpace(cfg.PoolStatePath), interval)
	})
	return globalPool
}

func parsePoolDuration(s string) time.Duration {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

func newPoolManager(controllerURL, secret, group, statePath string, healthInterval time.Duration) *poolManager {
	m := &poolManager{
		controllerURL: strings.TrimRight(controllerURL, "/"),
		secret:        secret,
		group:         group,
		statePath:     statePath,
		healthURL:     poolHealthURLDefault,
		httpClient:    &http.Client{Timeout: poolHTTPTimeout},
		kicked:        make(map[string]string),
		soft:          make(map[string]time.Time),
		failCnt:       make(map[string]int),
		binding:       make(map[string]string),
		nodeAuth:      make(map[string]string),
	}
	m.loadState()
	if healthInterval > 0 {
		go m.healthLoop(healthInterval)
	}
	return m
}

// enabled reports whether pool integration is active.
func (m *poolManager) enabled() bool { return m != nil && m.controllerURL != "" && m.group != "" }

func (m *poolManager) do(ctx context.Context, method, path string, body io.Reader) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, m.controllerURL+path, body)
	if err != nil {
		return nil, 0, err
	}
	if m.secret != "" {
		req.Header.Set("Authorization", "Bearer "+m.secret)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	return data, resp.StatusCode, err
}

// ensureLoaded fetches the group member list once and subtracts persisted kicks.
func (m *poolManager) ensureLoaded(ctx context.Context) {
	if m.loaded {
		return
	}
	data, code, err := m.do(ctx, http.MethodGet, "/proxies/"+m.group, nil)
	if err != nil || code != http.StatusOK {
		log.Warnf("pool: load group %s failed: status=%d err=%v", m.group, code, err)
		return
	}
	var parsed struct {
		All []string `json:"all"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil || len(parsed.All) == 0 {
		log.Warnf("pool: decode group %s members failed: err=%v", m.group, err)
		return
	}
	m.members = parsed.All
	m.loaded = true
	log.Infof("pool: loaded %d members in group %s (%d previously kicked)", len(m.members), m.group, len(m.kicked))
}

// PinNode selects the next allowed node via round-robin and pins it on the
// controller. It returns the pinned node name ("" when pinning failed; the
// caller should proceed anyway).
func (m *poolManager) PinNode(ctx context.Context) string {
	return m.PinNodeFor(ctx, "")
}

// PinNodeFor pins an exclusive node for a credential. Semantics:
//   - A credential keeps the node it was bound to for the whole refresh window
//     (the pin is re-asserted on every request, so it survives controller
//     resets and concurrent users).
//   - Two different credentials are never bound to the same node; when the pool
//     has fewer healthy nodes than credentials the extra credentials fall back
//     to sharing (logged loudly) rather than failing the request.
//   - When a bound node is kicked (geo-block, health failure, manual kick) the
//     binding is released and the next request binds the credential to another
//     node — the "region problem" escape hatch.
func (m *poolManager) PinNodeFor(ctx context.Context, authID string) string {
	if !m.enabled() {
		return ""
	}
	authID = strings.TrimSpace(authID)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLoaded(ctx)
	if !m.loaded {
		return ""
	}
	// Keep an existing, still-valid binding (re-assert the pin).
	if authID != "" {
		if node, ok := m.binding[authID]; ok && node != "" {
			if !m.isKickedLocked(node) && m.pinNodeLocked(ctx, node) {
				return node
			}
			// Bound node became unavailable — release and rebind below.
			m.releaseBindingLocked(authID)
		}
	}
	allowed := m.allowedLocked()
	if len(allowed) == 0 {
		log.Warnf("pool: no allowed nodes left, resetting kicks")
		m.kicked = make(map[string]string)
		m.saveStateLocked()
		allowed = m.allowedLocked()
		if len(allowed) == 0 {
			return ""
		}
	}
	// Prefer a node not bound to any other credential (exclusive binding).
	for _, node := range allowed {
		if _, taken := m.nodeAuth[node]; taken {
			continue
		}
		if m.pinNodeLocked(ctx, node) {
			m.bindLocked(authID, node)
			return node
		}
	}
	// Pool smaller than the credential count: fall back to any allowed node
	// (shared) so the request still succeeds; the next refresh re-binds.
	node := allowed[m.rrIndex%len(allowed)]
	m.rrIndex++
	if m.pinNodeLocked(ctx, node) {
		if authID != "" {
			log.Warnf("pool: no free node for auth %s, sharing node %s (pool smaller than credential count)", authID, node)
		}
		return node
	}
	return ""
}

// pinNodeLocked asserts the node selection on the controller. Caller holds m.mu.
func (m *poolManager) pinNodeLocked(ctx context.Context, node string) bool {
	body := fmt.Sprintf(`{"name":%q}`, node)
	_, code, err := m.do(ctx, http.MethodPut, "/proxies/"+m.group, strings.NewReader(body))
	if err != nil || (code != http.StatusNoContent && code != http.StatusOK) {
		log.Warnf("pool: pin node %s failed: status=%d err=%v", node, code, err)
		return false
	}
	m.lastNode = node
	log.Debugf("pool: pinned node %s (%d allowed)", node, len(m.allowedLocked()))
	return true
}

func (m *poolManager) isKickedLocked(node string) bool {
	_, bad := m.kicked[node]
	return bad
}

func (m *poolManager) bindLocked(authID, node string) {
	if authID == "" || node == "" {
		return
	}
	m.releaseBindingLocked(authID)
	m.binding[authID] = node
	m.nodeAuth[node] = authID
}

func (m *poolManager) releaseBindingLocked(authID string) {
	if authID == "" {
		return
	}
	if node, ok := m.binding[authID]; ok && node != "" {
		if cur, ok2 := m.nodeAuth[node]; ok2 && cur == authID {
			delete(m.nodeAuth, node)
		}
	}
	delete(m.binding, authID)
}

func (m *poolManager) releaseNodeBindingLocked(node string) {
	if node == "" {
		return
	}
	if authID, ok := m.nodeAuth[node]; ok {
		delete(m.binding, authID)
	}
	delete(m.nodeAuth, node)
}

// KickNode removes a node from the rotation permanently (until state reset).
// Only used for hard failures — geo-blocked ("User location is not supported")
// and manual kicks. Timeout failures go through the temporary soft ban instead.
func (m *poolManager) KickNode(node, reason string) {
	if !m.enabled() || node == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.kicked[node]; ok {
		return
	}
	m.kicked[node] = reason + " @ " + time.Now().Format(time.RFC3339)
	delete(m.failCnt, node)
	delete(m.soft, node)
	m.releaseNodeBindingLocked(node)
	m.saveStateLocked()
	log.Infof("pool: kicked node %s (%s), %d nodes remain", node, reason, len(m.allowedLocked()))
}

// softBanNodeLocked temporarily excludes a node from rotation after repeated
// timeout failures. The node automatically returns once the soft ban expires;
// a node that keeps failing is re-banned on every pass, while a transient blip
// fades on its own. Caller holds m.mu.
func (m *poolManager) softBanNodeLocked(node, reason string) {
	m.softBanNodeForLocked(node, reason, poolSoftBanDuration)
}

// softBanNodeForLocked takes a node out of rotation until the given deadline.
// Caller holds m.mu.
func (m *poolManager) softBanNodeForLocked(node, reason string, d time.Duration) {
	m.soft[node] = time.Now().Add(d)
	delete(m.failCnt, node)
	m.releaseNodeBindingLocked(node)
	log.Infof("pool: soft-banned node %s for %s (%s), %d nodes remain", node, d, reason, len(m.allowedLocked()))
}

// SoftBanNode takes a node out of rotation for a bounded window instead of
// removing it for good. Use it for failures that are properties of the node's
// current egress reputation rather than of the node itself: an edge/WAF block
// page answers 403 today and may answer normally later, so a permanent kick
// would shrink the pool for a transient condition. The node returns to rotation
// on its own once the window expires.
func (m *poolManager) SoftBanNode(node, reason string, d time.Duration) {
	if !m.enabled() || node == "" {
		return
	}
	if d <= 0 {
		d = poolSoftBanDuration
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, bad := m.kicked[node]; bad {
		return
	}
	m.softBanNodeForLocked(node, reason, d)
}

// ReportFailure bumps the failure counter of a pinned node; consecutive
// transport failures temporarily take the node out of rotation (soft ban).
func (m *poolManager) ReportFailure(node, reason string) {
	if !m.enabled() || node == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failCnt[node]++
	if m.failCnt[node] >= poolHealthFailThreshold {
		m.softBanNodeLocked(node, reason+" x"+fmt.Sprint(m.failCnt[node]))
	}
}

func (m *poolManager) allowedLocked() []string {
	now := time.Now()
	out := make([]string, 0, len(m.members))
	for _, name := range m.members {
		if _, bad := m.kicked[name]; bad {
			continue
		}
		if until, soft := m.soft[name]; soft {
			if now.Before(until) {
				continue // soft-banned for a timeout, still cooling down
			}
			delete(m.soft, name) // soft ban expired — back in rotation
		}
		out = append(out, name)
	}
	return out
}

// AllowedNodes returns a snapshot of currently selectable node names.
func (m *poolManager) AllowedNodes() []string {
	if !m.enabled() {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.allowedLocked()
}

// Status returns a JSON-ready snapshot for the management API.
func (m *poolManager) Status() map[string]any {
	if !m.enabled() {
		return map[string]any{"enabled": false}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	kickedNames := make([]string, 0, len(m.kicked))
	for name := range m.kicked {
		kickedNames = append(kickedNames, name)
	}
	now := time.Now()
	softNames := make([]string, 0, len(m.soft))
	softUntil := make(map[string]string, len(m.soft))
	for name, until := range m.soft {
		if now.Before(until) {
			softNames = append(softNames, name)
			softUntil[name] = until.Format(time.RFC3339)
		} else {
			delete(m.soft, name)
		}
	}
	return map[string]any{
		"enabled":         true,
		"group":           m.group,
		"controller":      m.controllerURL,
		"members":         len(m.members),
		"allowed":         len(m.allowedLocked()),
		"kicked":          kickedNames,
		"kick_reasons":    m.kicked,
		"soft_banned":     softNames,
		"soft_until":      softUntil,
		"last_pinned":     m.lastNode,
		"round_robin_idx": m.rrIndex,
		"bindings":        len(m.binding),
		"bound_nodes":     len(m.nodeAuth),
	}
}

// Refresh re-reads the group membership (used by auto-update / management).
func (m *poolManager) Refresh(ctx context.Context) error {
	if !m.enabled() {
		return fmt.Errorf("pool not configured")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loaded = false
	// A refresh opens a new binding window: every credential re-picks a node,
	// no node is carried over from the previous cycle, and transient soft bans
	// from the old subscription are dropped (permanent kicks stay until reset).
	m.binding = make(map[string]string)
	m.nodeAuth = make(map[string]string)
	m.soft = make(map[string]time.Time)
	m.ensureLoaded(ctx)
	if !m.loaded {
		return fmt.Errorf("refresh failed")
	}
	return nil
}

// HealthNow runs one delay-test pass over the whole group immediately and
// kicks nodes that exceeded the failure threshold.
func (m *poolManager) HealthNow(ctx context.Context) (checked, kicked int, err error) {
	if !m.enabled() {
		return 0, 0, fmt.Errorf("pool not configured")
	}
	path := fmt.Sprintf("/group/%s/delay?url=%s&timeout=%d", m.group, m.healthURL, poolHealthTimeout.Milliseconds())
	data, code, err := m.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return 0, 0, err
	}
	if code != http.StatusOK {
		return 0, 0, fmt.Errorf("delay test status %d: %s", code, string(data))
	}
	var delays map[string]int
	if err := json.Unmarshal(data, &delays); err != nil {
		return 0, 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, node := range m.members {
		if _, bad := m.kicked[node]; bad {
			continue
		}
		if _, ok := delays[node]; ok {
			delete(m.failCnt, node)
			continue
		}
		m.failCnt[node]++
		if m.failCnt[node] >= poolHealthFailThreshold {
			m.softBanNodeLocked(node, "health-check timeout x"+fmt.Sprint(m.failCnt[node]))
			kicked++
			log.Infof("pool: auto soft-banned dead node %s (health check), returns after %s", node, poolSoftBanDuration)
		}
	}
	checked = len(delays)
	return checked, kicked, nil
}

func (m *poolManager) healthLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for range ticker.C {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		checked, kicked, err := m.HealthNow(ctx)
		cancel()
		if err != nil {
			log.Warnf("pool: health check failed: %v", err)
			continue
		}
		log.Infof("pool: health check done: %d alive, %d newly kicked, %d allowed", checked, kicked, len(m.AllowedNodes()))
	}
}

func (m *poolManager) stateFile() string {
	if m.statePath == "" {
		return ""
	}
	return m.statePath
}

func (m *poolManager) loadState() {
	path := m.stateFile()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var kicked map[string]string
	if err := json.Unmarshal(data, &kicked); err == nil && kicked != nil {
		m.kicked = kicked
		log.Infof("pool: restored %d kicked nodes from %s", len(kicked), path)
	}
}

func (m *poolManager) saveStateLocked() {
	path := m.stateFile()
	if path == "" {
		return
	}
	data, err := json.MarshalIndent(m.kicked, "", "  ")
	if err != nil {
		return
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		log.Warnf("pool: persist kicked nodes failed: %v", err)
	}
}

// antigravityIsLocationBlocked detects Cloudflare/upstream geo-restriction
// responses that mean the exit IP region is unsupported.
//
// Two known shapes:
//   - 400 "User location is not supported" (legacy Cloudflare edge block)
//   - 403 PERMISSION_DENIED UNSUPPORTED_LOCATION (Google's region gate:
//     "Your current account is not eligible for Gemini Code Assist for
//     individuals because it is located in an unsupported region")
//
// The 403 UNSUPPORTED_LOCATION variant is NOT a credential defect: the same
// account works fine through an exit IP in a supported region. So we treat it
// like a geo block (kick the node, switch credential) rather than killing the
// credential permanently.
func antigravityIsLocationBlocked(statusCode int, body []byte) bool {
	lower := strings.ToLower(string(body))
	switch statusCode {
	case http.StatusBadRequest:
		return strings.Contains(lower, "user location is not supported")
	case http.StatusForbidden:
		// Google's region gate. The reason is in error.details[0].reason or the
		// message itself; match broadly so both the reason token and the prose are
		// caught.
		return strings.Contains(lower, "unsupported_location") ||
			strings.Contains(lower, "unsupported region") ||
			strings.Contains(lower, "not eligible for gemini code assist for individuals because it is located")
	default:
		return false
	}
}

// antigravity403IsEdgeBlocked reports whether a 403 is Google's edge/WAF
// interception (an HTML error page, e.g. "Error 403 (Forbidden)!!1")
// rather than an API-level JSON rejection.
//
// When Google's edge blocks an exit IP (flagged datacenter/proxy IP, bot
// detection), the request never reaches the API and the response is a plain
// HTML page with no error.details. The credential itself is NOT defective:
// the same account works through an unflagged node. Like UNSUPPORTED_LOCATION
// we must kick the node and let the conductor switch credentials instead of
// permanently disabling the auth file. A JSON body (API-level 403 such as
// TOS_VIOLATION / VALIDATION_REQUIRED) is a genuine credential death and is
// handled separately by markAntigravityCredential403Disabled.
func antigravity403IsEdgeBlocked(statusCode int, body []byte) bool {
	if statusCode != http.StatusForbidden {
		return false
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "<!doctype html") ||
		strings.Contains(lower, "<html") ||
		strings.Contains(lower, "error 403 (forbidden)")
}

// Package-level management entry points (used by the management API handlers).

// PoolStatus returns a JSON-ready rotation pool snapshot.
func PoolStatus(cfg *config.Config) map[string]any {
	m := pool(cfg)
	if m == nil {
		return map[string]any{"enabled": false}
	}
	return m.Status()
}

// PoolKick removes one node from the rotation immediately.
func PoolKick(cfg *config.Config, node, reason string) error {
	m := pool(cfg)
	if m == nil {
		return fmt.Errorf("pool not configured")
	}
	if strings.TrimSpace(node) == "" {
		return fmt.Errorf("node is required")
	}
	if strings.TrimSpace(reason) == "" {
		reason = "manual"
	}
	m.KickNode(strings.TrimSpace(node), reason)
	return nil
}

// PoolResetKicks clears the persisted kick list so all members rotate again.
func PoolResetKicks(cfg *config.Config) error {
	m := pool(cfg)
	if m == nil {
		return fmt.Errorf("pool not configured")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kicked = make(map[string]string)
	m.failCnt = make(map[string]int)
	m.soft = make(map[string]time.Time)
	m.saveStateLocked()
	log.Infof("pool: kick list reset")
	return nil
}

// PoolRefresh re-reads group membership from the controller.
func PoolRefresh(ctx context.Context, cfg *config.Config) error {
	m := pool(cfg)
	if m == nil {
		return fmt.Errorf("pool not configured")
	}
	return m.Refresh(ctx)
}

// PoolHealthNow runs an immediate delay-test pass and kicks dead nodes.
func PoolHealthNow(ctx context.Context, cfg *config.Config) (int, int, error) {
	m := pool(cfg)
	if m == nil {
		return 0, 0, fmt.Errorf("pool not configured")
	}
	return m.HealthNow(ctx)
}
