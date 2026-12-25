package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const maxStableSessionAliases = 64

// sessionEntry stores an auth binding, its identifier aliases, and expiration.
type sessionEntry struct {
	authID    string
	expiresAt time.Time
	aliases   []string
}

// sessionEntryJSON is the exported on-disk shape of sessionEntry: the in-memory
// struct keeps unexported fields for encapsulation, so persistence marshals
// through this mirror type.
type sessionEntryJSON struct {
	AuthID    string    `json:"auth_id"`
	ExpiresAt time.Time `json:"expires_at"`
	Aliases   []string  `json:"aliases,omitempty"`
}

func (e sessionEntry) toJSON() sessionEntryJSON {
	return sessionEntryJSON{AuthID: e.authID, ExpiresAt: e.expiresAt, Aliases: e.aliases}
}

func (e sessionEntryJSON) toEntry() sessionEntry {
	return sessionEntry{authID: e.AuthID, expiresAt: e.ExpiresAt, aliases: e.Aliases}
}

// SessionCache provides TTL-based session to auth mapping with automatic cleanup.
// When persistPath is configured the binding table is periodically flushed to
// disk (and reloaded on startup) so session-sticky credential bindings survive
// a process restart — keeping upstream prompt caches warm across deploys
// instead of forcing every session to rebuild its cache on a new credential.
type SessionCache struct {
	mu          sync.RWMutex
	entries     map[string]sessionEntry
	ttl         time.Duration
	stopCh      chan struct{}
	stopOnce    sync.Once
	persistPath string
	dirty       bool
}

// NewSessionCache creates a cache with the specified TTL.
// A background goroutine periodically cleans expired entries.
func NewSessionCache(ttl time.Duration) *SessionCache {
	return NewSessionCacheWithPersist(ttl, "")
}

// sessionSnapshot is the on-disk shape of the binding table. Entries share the
// sessionEntry shape; aliases are stored per key because every key in a group
// maps to the same entry in memory.
type sessionSnapshot struct {
	Version int                         `json:"version"`
	SavedAt string                      `json:"saved_at"`
	Entries map[string]sessionEntryJSON `json:"entries"`
}

// NewSessionCacheWithPersist creates a cache that periodically persists its
// binding table to persistPath and reloads it on startup. An empty persistPath
// disables persistence entirely (legacy in-memory behaviour). Persistence is
// best-effort: write or load failures are logged and never affect routing.
func NewSessionCacheWithPersist(ttl time.Duration, persistPath string) *SessionCache {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	c := &SessionCache{
		entries:     make(map[string]sessionEntry),
		ttl:         ttl,
		stopCh:      make(chan struct{}),
		persistPath: strings.TrimSpace(persistPath),
	}
	if c.persistPath != "" {
		c.loadSnapshot()
	}
	go c.cleanupLoop()
	return c
}

// persistInterval controls how often dirty binding tables are flushed.
const persistInterval = 30 * time.Second

// loadSnapshot restores bindings from disk, dropping expired entries. Corrupt
// snapshots are discarded (a fresh table rebuilds itself over time).
func (c *SessionCache) loadSnapshot() {
	raw, err := os.ReadFile(c.persistPath)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Warnf("session-cache: failed to read snapshot %s: %v", c.persistPath, err)
		}
		return
	}
	var snap sessionSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		log.Warnf("session-cache: corrupt snapshot %s discarded: %v", c.persistPath, err)
		return
	}
	now := time.Now()
	restored := 0
	for key, entryJSON := range snap.Entries {
		entry := entryJSON.toEntry()
		if entry.authID == "" || !now.Before(entry.expiresAt) {
			continue
		}
		c.entries[key] = entry
		restored++
	}
	log.Infof("session-cache: restored %d session bindings from %s", restored, c.persistPath)
}

// persistLocked serializes the current table and writes it atomically.
// Caller must NOT hold c.mu (writes the file outside the lock after serializing).
func (c *SessionCache) persistLocked() {
	if c.persistPath == "" {
		return
	}
	now := time.Now()
	snap := sessionSnapshot{
		Version: 1,
		SavedAt: now.Format(time.RFC3339),
		Entries: make(map[string]sessionEntryJSON, len(c.entries)),
	}
	for key, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			continue
		}
		snap.Entries[key] = entry.toJSON()
	}
	encoded, err := json.Marshal(snap)
	if err != nil {
		log.Debugf("session-cache: marshal snapshot failed: %v", err)
		return
	}
	tmp := c.persistPath + ".tmp"
	if err := os.MkdirAll(filepath.Dir(c.persistPath), 0o755); err != nil {
		log.Debugf("session-cache: mkdir for snapshot failed: %v", err)
		return
	}
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		log.Debugf("session-cache: write snapshot failed: %v", err)
		return
	}
	if err := os.Rename(tmp, c.persistPath); err != nil {
		log.Debugf("session-cache: rename snapshot failed: %v", err)
	}
}

// markDirtyLocked flags the table for the next periodic flush.
func (c *SessionCache) markDirtyLocked() {
	if c.persistPath != "" {
		c.dirty = true
	}
}

// persistLoop periodically flushes a dirty binding table to disk.
func (c *SessionCache) persistLoop() {
	ticker := time.NewTicker(persistInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			// Final flush on shutdown so recent bindings survive a graceful stop.
			c.mu.Lock()
			if c.dirty {
				c.persistLocked()
			}
			c.mu.Unlock()
			return
		case <-ticker.C:
			c.mu.Lock()
			if !c.dirty {
				c.mu.Unlock()
				continue
			}
			c.dirty = false
			c.persistLocked()
			c.mu.Unlock()
		}
	}
}

// Get retrieves the auth ID bound to a session, if still valid.
// Does NOT refresh the TTL on access.
func (c *SessionCache) Get(sessionID string) (string, bool) {
	if sessionID == "" {
		return "", false
	}
	now := time.Now()
	c.mu.RLock()
	entry, ok := c.entries[sessionID]
	if ok && now.Before(entry.expiresAt) {
		c.mu.RUnlock()
		return entry.authID, true
	}
	c.mu.RUnlock()
	if !ok {
		return "", false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok = c.entries[sessionID]
	if !ok {
		return "", false
	}
	if time.Now().Before(entry.expiresAt) {
		return entry.authID, true
	}
	c.removeAliasGroupLocked(entry)
	return "", false
}

// GetAndRefresh retrieves the auth ID bound to a session and refreshes the TTL
// for every identifier known to represent the same logical session.
func (c *SessionCache) GetAndRefresh(sessionID string) (string, bool) {
	if sessionID == "" {
		return "", false
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[sessionID]
	if !ok {
		return "", false
	}
	if !now.Before(entry.expiresAt) {
		c.removeAliasGroupLocked(entry)
		return "", false
	}

	aliases := compactSessionAliases(mergeSessionAliases([]string{sessionID}, entry.aliases...))
	c.replaceAliasGroupsLocked(entry.authID, now.Add(c.ttl), aliases, entry)
	return entry.authID, true
}

// Set binds a session to an auth ID with TTL refresh. Existing aliases for the
// same logical session remain attached when the binding is refreshed or moved.
func (c *SessionCache) Set(sessionID, authID string) {
	c.SetAliases(authID, sessionID)
}

// SetAliases binds multiple identifiers for one logical session to an auth ID.
func (c *SessionCache) SetAliases(authID string, sessionIDs ...string) {
	if authID == "" {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	aliases := mergeSessionAliases(nil, sessionIDs...)
	previousGroups := make([]sessionEntry, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		entry, ok := c.entries[sessionID]
		if !ok {
			continue
		}
		if !now.Before(entry.expiresAt) {
			c.removeAliasGroupLocked(entry)
			continue
		}
		previousGroups = append(previousGroups, entry)
		aliases = mergeSessionAliases(aliases, entry.aliases...)
	}
	aliases = compactSessionAliases(aliases)
	if len(aliases) == 0 {
		return
	}
	c.replaceAliasGroupsLocked(authID, now.Add(c.ttl), aliases, previousGroups...)
	c.markDirtyLocked()
}

func (c *SessionCache) replaceAliasGroupsLocked(authID string, expiresAt time.Time, aliases []string, previousGroups ...sessionEntry) {
	for _, previous := range previousGroups {
		c.removeAliasGroupLocked(previous)
	}
	entry := sessionEntry{authID: authID, expiresAt: expiresAt, aliases: aliases}
	for _, alias := range aliases {
		c.entries[alias] = entry
	}
}

func (c *SessionCache) removeAliasGroupLocked(entry sessionEntry) {
	for _, alias := range entry.aliases {
		current, ok := c.entries[alias]
		if !ok || current.authID != entry.authID || !current.expiresAt.Equal(entry.expiresAt) ||
			!equalSessionAliases(current.aliases, entry.aliases) {
			continue
		}
		delete(c.entries, alias)
	}
}

func compactSessionAliases(aliases []string) []string {
	return compactSessionAliasesWith(aliases, isLocalPromptCacheSessionAlias)
}

func compactHomeSessionAliases(aliases []string) []string {
	return compactSessionAliasesWith(aliases, func(alias string) bool {
		return strings.HasPrefix(alias, "pck:")
	})
}

func compactSessionAliasesWith(aliases []string, isPromptCacheAlias func(string) bool) []string {
	compacted := make([]string, 0, len(aliases))
	hasPromptCacheKey := false
	stableAliases := 0
	for _, alias := range aliases {
		if isPromptCacheAlias(alias) {
			if hasPromptCacheKey {
				continue
			}
			hasPromptCacheKey = true
		} else {
			if stableAliases >= maxStableSessionAliases {
				continue
			}
			stableAliases++
		}
		compacted = append(compacted, alias)
	}
	return compacted
}

func isLocalPromptCacheSessionAlias(alias string) bool {
	if strings.HasPrefix(alias, "pck:") {
		return true
	}
	_, sessionAndModel, ok := strings.Cut(alias, "::")
	return ok && strings.HasPrefix(sessionAndModel, "pck:")
}

func equalSessionAliases(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func mergeSessionAliases(existing []string, candidates ...string) []string {
	aliases := make([]string, 0, len(existing)+len(candidates))
	seen := make(map[string]struct{}, cap(aliases))
	add := func(alias string) {
		if alias == "" {
			return
		}
		if _, ok := seen[alias]; ok {
			return
		}
		seen[alias] = struct{}{}
		aliases = append(aliases, alias)
	}
	for _, alias := range existing {
		add(alias)
	}
	for _, alias := range candidates {
		add(alias)
	}
	return aliases
}

// Release drops the binding that covers sessionID together with every alias that
// shares it, leaving the session free for the next successful request to claim.
//
// This is what a selector does when the bound credential stops being usable: the
// stale binding must go, because a later success is only allowed to claim a free
// session (it must never overwrite a live binding), so a kept binding would lock
// the session out of the credential actually serving it.
func (c *SessionCache) Release(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[sessionID]
	if !ok {
		return false
	}
	c.removeAliasGroupLocked(entry)
	delete(c.entries, sessionID)
	c.markDirtyLocked()
	return true
}

// SetAliasesIfAbsent binds identifiers that currently hold no live binding to an
// auth ID, and leaves an existing live binding untouched. It reports whether a
// new binding was written.
//
// This is the rebinding primitive for request results: a success may claim a
// session whose binding was released earlier (a failover deletes the failed
// credential's binding first, so the credential that actually served the request
// takes it over and keeps the upstream prompt cache warm), but a delayed result
// from an older attempt must never steal a binding that a newer success already
// established. Every identifier that stands for the same logical session counts
// as one binding, so an existing binding on any expanded alias blocks the write.
func (c *SessionCache) SetAliasesIfAbsent(authID string, sessionIDs ...string) bool {
	if authID == "" || len(sessionIDs) == 0 {
		return false
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	requested := mergeSessionAliases(nil, sessionIDs...)
	free := make([]string, 0, len(requested))
	stale := make([]sessionEntry, 0, len(requested))
	for _, sessionID := range requested {
		entry, ok := c.entries[sessionID]
		if !ok {
			free = append(free, sessionID)
			continue
		}
		if now.Before(entry.expiresAt) {
			// A live binding already represents this logical session.
			return false
		}
		stale = append(stale, entry)
		free = append(free, sessionID)
	}
	aliases := compactSessionAliases(free)
	if len(aliases) == 0 {
		return false
	}
	if len(stale) > 0 {
		// Expired entries the new binding replaces, plus any entry that shares
		// their alias group but was not part of this request.
		for _, entry := range stale {
			c.removeAliasGroupLocked(entry)
		}
	}
	c.replaceAliasGroupsLocked(authID, now.Add(c.ttl), aliases)
	c.markDirtyLocked()
	return true
}

// Touch refreshes the expiration for a session binding if it currently matches expectedAuthID.
func (c *SessionCache) Touch(sessionID, expectedAuthID string) bool {
	if sessionID == "" || expectedAuthID == "" {
		return false
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[sessionID]
	if !ok || entry.authID != expectedAuthID || !now.Before(entry.expiresAt) {
		return false
	}
	aliases := compactSessionAliases(mergeSessionAliases([]string{sessionID}, entry.aliases...))
	c.replaceAliasGroupsLocked(expectedAuthID, now.Add(c.ttl), aliases, entry)
	c.markDirtyLocked()
	return true
}

// CompareAndDelete removes the session binding only if it is currently bound to expectedAuthID.
func (c *SessionCache) CompareAndDelete(sessionID, expectedAuthID string) bool {
	if sessionID == "" || expectedAuthID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[sessionID]
	if !ok || entry.authID != expectedAuthID {
		return false
	}
	c.markDirtyLocked()
	delete(c.entries, sessionID)
	for _, alias := range entry.aliases {
		if alias == sessionID {
			continue
		}
		current, exists := c.entries[alias]
		if !exists || current.authID != entry.authID {
			continue
		}
		filtered := make([]string, 0, len(current.aliases))
		for _, candidate := range current.aliases {
			if candidate != sessionID {
				filtered = append(filtered, candidate)
			}
		}
		current.aliases = filtered
		c.entries[alias] = current
	}
	return true
}

// Invalidate removes a specific session binding without allowing another alias
// in the same group to recreate it on its next refresh.
func (c *SessionCache) Invalidate(sessionID string) {
	if sessionID == "" {
		return
	}
	c.mu.Lock()
	entry, ok := c.entries[sessionID]
	delete(c.entries, sessionID)
	if ok {
		c.markDirtyLocked()
		for _, alias := range entry.aliases {
			if alias == sessionID {
				continue
			}
			current, exists := c.entries[alias]
			if !exists || current.authID != entry.authID {
				continue
			}
			filtered := make([]string, 0, len(current.aliases))
			for _, candidate := range current.aliases {
				if candidate != sessionID {
					filtered = append(filtered, candidate)
				}
			}
			current.aliases = filtered
			c.entries[alias] = current
		}
	}
	c.mu.Unlock()
}

// InvalidateAuth removes all sessions bound to a specific auth ID.
// Used when an auth becomes unavailable.
func (c *SessionCache) InvalidateAuth(authID string) {
	if authID == "" {
		return
	}
	c.mu.Lock()
	for sid, entry := range c.entries {
		if entry.authID == authID {
			c.markDirtyLocked()
			delete(c.entries, sid)
		}
	}
	c.mu.Unlock()
}

// Stop terminates the background cleanup goroutine.
func (c *SessionCache) Stop() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		close(c.stopCh)
	})
}

func (c *SessionCache) cleanupLoop() {
	if c.persistPath != "" {
		go c.persistLoop()
	}
	ticker := time.NewTicker(c.ttl / 2)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			c.cleanup()
		}
	}
}

func (c *SessionCache) cleanup() {
	now := time.Now()
	c.mu.Lock()
	for sid, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			delete(c.entries, sid)
		}
	}
	c.mu.Unlock()
}
