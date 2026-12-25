package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const (
	// schedulerSessionDefaultTTL keeps a session on one credential long enough for
	// upstream prompt caches to stay warm, and short enough that a dead credential
	// is not resurrected by a stale binding.
	schedulerSessionDefaultTTL = time.Hour
	// schedulerSessionSoftLimit bounds the binding table. The table only has to
	// remember conversations that are still in flight, not the whole day.
	schedulerSessionSoftLimit = 2048
	// schedulerSessionFlushInterval bounds how much binding churn reaches disk:
	// persistence exists to survive a restart, not to record every request.
	schedulerSessionFlushInterval = 45 * time.Second
	// schedulerSessionCleanupOps triggers a sweep of expired bindings so an idle
	// pool does not keep dead sessions resident.
	schedulerSessionCleanupOps = 256
	// schedulerSessionKeySeparator avoids collisions between provider names,
	// session ids and model keys that themselves contain colons.
	schedulerSessionKeySeparator = "\x1f"
)

// schedulerSessionBinding is one session -> credential binding.
type schedulerSessionBinding struct {
	authID    string
	primary   string
	expiresAt time.Time
}

// schedulerSessionState is the scheduler-owned session affinity table. It lives
// next to the shard state instead of inside a Selector because the scheduler is
// the only routing path when built-in selection is active: a selector-level
// binding table would be bypassed entirely on that path.
type schedulerSessionState struct {
	enabled atomic.Bool

	mu       sync.Mutex
	ttl      time.Duration
	bindings map[string]schedulerSessionBinding
	path     string
	dirty    bool
	ops      uint64
	stop     chan struct{}

	// loads counts live primary bindings per credential and feeds the
	// per-credential concurrency cap. It is a cache: any mutation of bindings
	// marks it dirty and the next reader rebuilds it from the table, so a missed
	// invalidation can only cost one stale read, never a permanently wrong count.
	loads      map[string]int
	loadsDirty bool
}

// schedulerSessionPersistFile is the on-disk form of the binding table.
type schedulerSessionPersistFile struct {
	Bindings map[string]schedulerSessionPersistEntry `json:"bindings"`
}

// schedulerSessionPersistEntry stores one binding with an absolute expiry so a
// restart does not resurrect a session whose TTL already elapsed.
type schedulerSessionPersistEntry struct {
	Auth      string `json:"auth"`
	Primary   string `json:"primary,omitempty"`
	ExpiresAt int64  `json:"exp"`
}

// SetSchedulerSessionAffinity installs the session-affinity settings on the
// manager's scheduler. It is called from the config layer with the same values
// that used to build a wrapping SessionAffinitySelector, so the scheduler stays
// the single routing path and keeps the quota floor, quota weights and the
// session binding in one decision.
func (m *Manager) SetSchedulerSessionAffinity(enabled bool, ttl time.Duration, persistPath string) {
	if m == nil || m.scheduler == nil {
		return
	}
	m.scheduler.setSessionAffinity(enabled, ttl, persistPath)
}

// setSessionAffinity applies the operator's routing.session-affinity settings.
func (s *authScheduler) setSessionAffinity(enabled bool, ttl time.Duration, persistPath string) {
	if s == nil {
		return
	}
	if ttl <= 0 {
		ttl = schedulerSessionDefaultTTL
	}
	persistPath = strings.TrimSpace(persistPath)

	s.sessions.mu.Lock()
	defer s.sessions.mu.Unlock()
	s.sessions.ttl = ttl
	if !enabled {
		s.sessions.enabled.Store(false)
		s.sessions.bindings = nil
		s.sessions.loads = nil
		s.sessions.loadsDirty = false
		s.sessions.dirty = false
		s.stopSessionFlusherLocked()
		s.sessions.path = ""
		return
	}
	if s.sessions.bindings == nil {
		s.sessions.bindings = make(map[string]schedulerSessionBinding)
	}
	if persistPath != s.sessions.path {
		s.sessions.path = persistPath
		if persistPath != "" {
			s.loadSessionBindingsLocked(time.Now())
		}
		s.restartSessionFlusherLocked()
	}
	s.sessions.enabled.Store(true)
}

// loadSessionBindingsLocked restores the persisted table so a restart keeps
// upstream prompt caches warm instead of moving every conversation to a fresh
// credential. A missing or unreadable file is not an error: cold start simply
// begins with an empty table.
func (s *authScheduler) loadSessionBindingsLocked(now time.Time) {
	path := s.sessions.path
	if path == "" {
		return
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		return
	}
	var file schedulerSessionPersistFile
	if errUnmarshal := json.Unmarshal(raw, &file); errUnmarshal != nil {
		log.Warnf("scheduler session affinity: ignoring unreadable binding file %s: %v", path, errUnmarshal)
		return
	}
	restored := 0
	for key, entry := range file.Bindings {
		key = strings.TrimSpace(key)
		authID := strings.TrimSpace(entry.Auth)
		if key == "" || authID == "" {
			continue
		}
		expiresAt := time.Unix(entry.ExpiresAt, 0)
		if !expiresAt.After(now) {
			continue
		}
		primary := strings.TrimSpace(entry.Primary)
		if primary == "" {
			primary = key
		}
		s.sessions.bindings[key] = schedulerSessionBinding{authID: authID, primary: primary, expiresAt: expiresAt}
		restored++
	}
	if restored > 0 {
		log.Infof("scheduler session affinity: restored %d session binding(s) from %s", restored, path)
	}
	s.sessions.loadsDirty = true
}

// restartSessionFlusherLocked starts the write-behind flusher. Bindings change
// on every request, so writing the table inline would put a file write on the
// request path.
func (s *authScheduler) restartSessionFlusherLocked() {
	s.stopSessionFlusherLocked()
	if s.sessions.path == "" {
		return
	}
	stop := make(chan struct{})
	s.sessions.stop = stop
	go func() {
		ticker := time.NewTicker(schedulerSessionFlushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				s.flushSessionBindings()
				return
			case <-ticker.C:
				s.flushSessionBindings()
			}
		}
	}()
}

func (s *authScheduler) stopSessionFlusherLocked() {
	if s.sessions.stop == nil {
		return
	}
	close(s.sessions.stop)
	s.sessions.stop = nil
}

// flushSessionBindings writes the binding table when it changed since the last
// flush, using a temp file plus rename so a crash never leaves a truncated table.
func (s *authScheduler) flushSessionBindings() {
	if s == nil {
		return
	}
	s.sessions.mu.Lock()
	path := s.sessions.path
	if path == "" || !s.sessions.dirty {
		s.sessions.mu.Unlock()
		return
	}
	file := schedulerSessionPersistFile{Bindings: make(map[string]schedulerSessionPersistEntry, len(s.sessions.bindings))}
	// Expired bindings are skipped on write the same way they are skipped on
	// read: they no longer hold a credential's session slot, so carrying them to
	// disk would only grow the file and slow the next restore.
	now := time.Now()
	dropped := 0
	for key, binding := range s.sessions.bindings {
		if !binding.expiresAt.After(now) {
			dropped++
			continue
		}
		file.Bindings[key] = schedulerSessionPersistEntry{
			Auth:      binding.authID,
			Primary:   binding.primary,
			ExpiresAt: binding.expiresAt.Unix(),
		}
	}
	s.sessions.dirty = false
	s.sessions.mu.Unlock()
	if dropped > 0 {
		log.Debugf("scheduler session affinity: dropped %d expired binding(s) on flush", dropped)
	}

	raw, errMarshal := json.Marshal(file)
	if errMarshal != nil {
		log.Warnf("scheduler session affinity: marshal bindings: %v", errMarshal)
		return
	}
	dir := filepath.Dir(path)
	if errMkdir := os.MkdirAll(dir, 0o755); errMkdir != nil {
		log.Warnf("scheduler session affinity: create binding dir %s: %v", dir, errMkdir)
		return
	}
	temp, errTemp := os.CreateTemp(dir, ".session-affinity-*")
	if errTemp != nil {
		log.Warnf("scheduler session affinity: create temp binding file: %v", errTemp)
		return
	}
	tempName := temp.Name()
	if _, errWrite := temp.Write(raw); errWrite != nil {
		_ = temp.Close()
		_ = os.Remove(tempName)
		log.Warnf("scheduler session affinity: write temp binding file: %v", errWrite)
		return
	}
	if errSync := temp.Sync(); errSync != nil {
		_ = temp.Close()
		_ = os.Remove(tempName)
		log.Warnf("scheduler session affinity: sync temp binding file: %v", errSync)
		return
	}
	if errClose := temp.Close(); errClose != nil {
		_ = os.Remove(tempName)
		log.Warnf("scheduler session affinity: close temp binding file: %v", errClose)
		return
	}
	if errRename := os.Rename(tempName, path); errRename != nil {
		_ = os.Remove(tempName)
		log.Warnf("scheduler session affinity: replace binding file %s: %v", path, errRename)
	}
}

// sessionAffinityEnabled reports whether the scheduler owns session stickiness.
func (s *authScheduler) sessionAffinityEnabled() bool {
	if s == nil {
		return false
	}
	return s.sessions.enabled.Load()
}

// sessionKeys derives the affinity keys of one request. It is called before the
// scheduler lock is taken because it may parse the request body, and it returns
// empty keys for a request without a session so callers skip the table entirely.
func (s *authScheduler) sessionKeys(provider, modelKey string, opts cliproxyexecutor.Options) (string, string) {
	if !s.sessionAffinityEnabled() {
		return "", ""
	}
	primary, fallback := extractSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	primary = strings.TrimSpace(primary)
	if primary == "" {
		return "", ""
	}
	if modelKey == "" {
		modelKey = "*"
	}
	key := provider + schedulerSessionKeySeparator + primary + schedulerSessionKeySeparator + modelKey
	fallback = strings.TrimSpace(fallback)
	if fallback == "" || fallback == primary {
		return key, ""
	}
	return key, provider + schedulerSessionKeySeparator + fallback + schedulerSessionKeySeparator + modelKey
}

// lookupSessionBinding returns the credential bound to key while refreshing its
// TTL, mirroring the "last used credential wins" behaviour of the legacy
// session affinity selector.
func (s *authScheduler) lookupSessionBinding(key string, now time.Time) (string, bool) {
	if s == nil || key == "" {
		return "", false
	}
	s.sessions.mu.Lock()
	defer s.sessions.mu.Unlock()
	binding, ok := s.sessions.bindings[key]
	if !ok {
		return "", false
	}
	if !binding.expiresAt.After(now) {
		authID := binding.authID
		s.releaseSessionBindingLocked(key)
		log.Debugf("scheduler session expired: auth=%s session=%s", authID, schedulerSessionKeyLabel(key))
		return "", false
	}
	s.touchSessionBindingLocked(key, binding, now)
	return binding.authID, true
}

// touchSessionBindingLocked extends the TTL of a live binding on every hit, so
// an active conversation keeps its credential for as long as it keeps talking.
func (s *authScheduler) touchSessionBindingLocked(key string, binding schedulerSessionBinding, now time.Time) {
	expiresAt := now.Add(s.sessions.ttl)
	changed := false
	if binding.expiresAt.Before(expiresAt.Add(-time.Minute)) {
		binding.expiresAt = expiresAt
		s.sessions.bindings[key] = binding
		changed = true
	}
	if binding.primary != "" && binding.primary != key {
		if primary, ok := s.sessions.bindings[binding.primary]; ok && primary.authID == binding.authID && primary.expiresAt.Before(expiresAt.Add(-time.Minute)) {
			primary.expiresAt = expiresAt
			s.sessions.bindings[binding.primary] = primary
			changed = true
		}
	}
	if changed {
		s.sessions.dirty = true
	}
}

// bindSession records that a credential served this session.
func (s *authScheduler) bindSession(key, fallbackKey, authID string, now time.Time) {
	if s == nil || key == "" || authID == "" {
		return
	}
	s.sessions.mu.Lock()
	defer s.sessions.mu.Unlock()
	if s.sessions.bindings == nil {
		s.sessions.bindings = make(map[string]schedulerSessionBinding)
	}
	expiresAt := now.Add(s.sessions.ttl)
	previous, existed := s.sessions.bindings[key]
	s.sessions.bindings[key] = schedulerSessionBinding{authID: authID, primary: key, expiresAt: expiresAt}
	if fallbackKey != "" && fallbackKey != key {
		s.sessions.bindings[fallbackKey] = schedulerSessionBinding{authID: authID, primary: key, expiresAt: expiresAt}
	}
	s.sessions.dirty = true
	s.sessions.loadsDirty = true
	s.sessions.ops++
	if s.sessions.ops%schedulerSessionCleanupOps == 0 {
		s.pruneSessionBindingsLocked(now)
	}
	// A new conversation landing on a credential is the observable event behind
	// the per-credential session cap: it shows which credential the picker chose
	// and how full that credential was at the moment of the choice. Rebinding an
	// existing session is routine request traffic and stays silent.
	if !existed || previous.authID != authID {
		limit := int(s.sessionMaxPerCredential.Load())
		log.Debugf("scheduler session bound: auth=%s sessions=%d limit=%d session=%s",
			authID, s.sessionLoadLocked(authID, now), limit, schedulerSessionKeyLabel(key))
	}
}

// sessionLoadLocked counts the live primary bindings of one credential. The
// caller holds the session mutex, so the shared cache cannot be used here: it
// is marked dirty by the very write this count is meant to describe.
func (s *authScheduler) sessionLoadLocked(authID string, now time.Time) int {
	if s == nil || authID == "" {
		return 0
	}
	load := 0
	for key, binding := range s.sessions.bindings {
		if binding.authID != authID || !binding.expiresAt.After(now) {
			continue
		}
		if binding.primary != "" && binding.primary != key {
			continue
		}
		load++
	}
	return load
}

// schedulerSessionKeyLabel renders a session key for logs: the separator is
// unprintable and the key can carry a long client-supplied session id.
func schedulerSessionKeyLabel(key string) string {
	label := strings.ReplaceAll(key, schedulerSessionKeySeparator, "|")
	if runes := []rune(label); len(runes) > 72 {
		return string(runes[:72]) + "…"
	}
	return label
}

// releaseSessionBinding drops one key, used when the bound credential can no
// longer serve the request (quota floor, cooldown, already tried in this round).
func (s *authScheduler) releaseSessionBinding(key string) {
	if s == nil || key == "" {
		return
	}
	s.sessions.mu.Lock()
	defer s.sessions.mu.Unlock()
	if _, ok := s.sessions.bindings[key]; !ok {
		return
	}
	s.releaseSessionBindingLocked(key)
	s.sessions.dirty = true
}

func (s *authScheduler) releaseSessionBindingLocked(key string) {
	binding, ok := s.sessions.bindings[key]
	if !ok {
		return
	}
	delete(s.sessions.bindings, key)
	s.sessions.loadsDirty = true
	if binding.primary != "" && binding.primary != key {
		if primary, exists := s.sessions.bindings[binding.primary]; exists && primary.authID == binding.authID {
			delete(s.sessions.bindings, binding.primary)
		}
	}
	s.dropOrphanAliasesLocked()
}

// dropOrphanAliasesLocked removes alias entries whose primary is gone. An alias
// keeps a pointer to its primary and carries the primary's owner, so an alias
// left behind answers lookups with a released credential for as long as its own
// expiry lasts — the exact resurrection the TTL is meant to prevent.
func (s *authScheduler) dropOrphanAliasesLocked() {
	for key, binding := range s.sessions.bindings {
		if binding.primary == "" || binding.primary == key {
			continue
		}
		if _, ok := s.sessions.bindings[binding.primary]; ok {
			continue
		}
		delete(s.sessions.bindings, key)
	}
}

// pruneSessionBindingsLocked enforces the TTL and the soft limit. The oldest
// expiry is evicted first, which is the session least likely to come back.
func (s *authScheduler) pruneSessionBindingsLocked(now time.Time) {
	s.sessions.loadsDirty = true
	for key, binding := range s.sessions.bindings {
		if !binding.expiresAt.After(now) {
			delete(s.sessions.bindings, key)
		}
	}
	if len(s.sessions.bindings) > schedulerSessionSoftLimit {
		keys := make([]string, 0, len(s.sessions.bindings))
		for key := range s.sessions.bindings {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			return s.sessions.bindings[keys[i]].expiresAt.Before(s.sessions.bindings[keys[j]].expiresAt)
		})
		excess := len(s.sessions.bindings) - schedulerSessionSoftLimit
		for _, key := range keys[:excess] {
			delete(s.sessions.bindings, key)
		}
	}
	// Pruning can drop a primary while its alias is still inside its own TTL.
	s.dropOrphanAliasesLocked()
}

// boundSessionAuth returns the ready scheduler entry of a bound credential.
// A binding outranks credential priority: the session already owns this
// credential's upstream prompt cache, so it is reused even when a
// higher-priority credential recovered in the meantime.
func (m *modelScheduler) boundSessionAuth(authID string, now time.Time) *scheduledAuth {
	if m == nil || authID == "" {
		return nil
	}
	entry, ok := m.entries[authID]
	if !ok || entry == nil || entry.auth == nil {
		return nil
	}
	if entry.state != scheduledStateReady {
		return nil
	}
	return entry
}

// sessionCapacityProvider is the provider whose upstream caps how many
// conversations one account may hold at once. Antigravity answers a credential
// that carries too many live sessions by evicting the older ones, so the
// scheduler keeps each credential below the cap instead of discovering the
// eviction after the fact. Other providers are untouched: their quotas are
// request-based and a session count means nothing to them.
const sessionCapacityProvider = "antigravity"

// sessionCapacityHint carries one request's view of the per-credential session
// load into the picker. A nil hint means "no constraint", which is what every
// provider other than Antigravity and every install with the cap disabled sees.
type sessionCapacityHint struct {
	loads map[string]int
	limit int
	// atCap counts the candidates the picker skipped because they already held
	// limit live sessions. The picker records it so the caller can say whether a
	// round was pressured by the cap, without threading a logger into readyView.
	atCap int
}

// SetSchedulerSessionLimit installs the per-credential session cap on the
// manager's scheduler. Zero disables it. The cap only limits how many new
// sessions may land on one credential: an established binding is always served,
// because moving a live conversation to satisfy a count would throw away the
// upstream prompt cache it owns.
func (m *Manager) SetSchedulerSessionLimit(limit int) {
	if m == nil || m.scheduler == nil {
		return
	}
	m.scheduler.setSessionLimit(limit)
}

func (s *authScheduler) setSessionLimit(limit int) {
	if s == nil {
		return
	}
	if limit < 0 {
		limit = 0
	}
	s.sessionMaxPerCredential.Store(int64(limit))
}

// sessionCapacityHintLocked builds the load view for one provider. It returns
// nil when the cap is off, affinity is off, the provider is not capped, or the
// binding table is empty — in every one of those cases the picker must behave
// exactly as it did before the cap existed.
func (s *authScheduler) sessionCapacityHintLocked(providerKey string, now time.Time) *sessionCapacityHint {
	if s == nil {
		return nil
	}
	limit := int(s.sessionMaxPerCredential.Load())
	if limit <= 0 {
		return nil
	}
	if !s.sessions.enabled.Load() {
		return nil
	}
	if strings.ToLower(strings.TrimSpace(providerKey)) != sessionCapacityProvider {
		return nil
	}
	loads := s.sessionLoadsLocked(now)
	if len(loads) == 0 {
		return nil
	}
	return &sessionCapacityHint{loads: loads, limit: limit}
}

// sessionLoadsLocked returns how many live conversations each credential
// currently holds.
//
// Only primary keys are counted: a session that also carries a fallback alias
// has one binding entry per alias but is still one conversation, and counting
// the aliases would make a single session look like two or three.
func (s *authScheduler) sessionLoadsLocked(now time.Time) map[string]int {
	if s == nil {
		return nil
	}
	s.sessions.mu.Lock()
	defer s.sessions.mu.Unlock()
	if !s.sessions.loadsDirty && s.sessions.loads != nil {
		return s.sessions.loads
	}
	loads := make(map[string]int, len(s.sessions.bindings))
	for key, binding := range s.sessions.bindings {
		if !binding.expiresAt.After(now) {
			continue
		}
		if binding.primary != "" && binding.primary != key {
			continue
		}
		loads[binding.authID]++
	}
	// The map is published, never mutated in place, so a reader that keeps the
	// old reference is still looking at a consistent snapshot.
	s.sessions.loads = loads
	s.sessions.loadsDirty = false
	return loads
}
