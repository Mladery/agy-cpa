package auth

import (
	"strings"
	"sync"
	"time"
)

// This file carries the one authoritative statement about which models a
// particular Antigravity account may be asked for: the upstream catalog itself.
//
// fetchAvailableModels answers per account. A model the account cannot use comes
// back under a "-disabled" suffixed key carrying disabled:true plus a tag that
// names the plan gate, for example:
//
//	"gemini-4-argon-disabled": {
//	  "disabled": true,
//	  "tagTitle": "Unavailable",
//	  "tagDescription": "Gemini 4 Argon is currently available to Ultra and paid Pro plan subscribers."
//	}
//
// An account that does have the model is served the real ids instead
// (gemini-4-argon-low / -medium / -high), with no flag and a "New" tag.
//
// Measured on the live pool 2026-11-20: of 24 pro credentials, 20 carried
// gemini-4-argon-disabled and 4 were served the real ids; of 112 free
// credentials, 108 carried the disabled key and 4 were served the real ids.
//
// A subscription-tier table cannot express that split — the label "pro" covers
// both groups — and the learned 404 counter only converges after ten failed
// calls per pair. This record is upstream's own answer, so the scheduler uses it
// directly, and it keeps working for every code name the catalog invents
// (argon / carbon / hydrogen / neon) without another measurement round.

const (
	// antigravityDisabledModelTTL bounds how long one catalog answer counts.
	// Entitlement changes are slow, so a full day is safe, and the next model
	// registration overwrites the record long before it expires.
	antigravityDisabledModelTTL = 24 * time.Hour

	// AntigravityDisabledModelSuffix is the marker the catalog appends to the key
	// of a model the account cannot use. Exported so the catalog parser in the
	// parent package strips exactly the marker this package records.
	AntigravityDisabledModelSuffix = "-disabled"
)

// antigravityDisabledModels holds, per credential, the model prefixes the
// upstream catalog marked unavailable, with the expiry of each set.
var antigravityDisabledModels = struct {
	mu   sync.Mutex
	sets map[string]map[string]time.Time
}{}

// RecordAntigravityDisabledModels replaces the recorded set for one credential.
//
// prefixes are catalog keys with the "-disabled" marker stripped. An empty slice
// is a real answer ("the catalog listed models and barred none") and is recorded
// as such, so an account that gains a model stops being excluded as soon as the
// catalog says so rather than when an old record expires.
func RecordAntigravityDisabledModels(authID string, prefixes []string, now time.Time) {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	expiry := now.Add(antigravityDisabledModelTTL)
	set := make(map[string]time.Time, len(prefixes))
	for _, raw := range prefixes {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		set[p] = expiry
	}
	antigravityDisabledModels.mu.Lock()
	if antigravityDisabledModels.sets == nil {
		antigravityDisabledModels.sets = make(map[string]map[string]time.Time)
	}
	antigravityDisabledModels.sets[authID] = set
	antigravityDisabledModels.mu.Unlock()
}

// ForgetAntigravityDisabledModels drops the record for one credential so the map
// cannot grow without bound when credentials come and go.
func ForgetAntigravityDisabledModels(authID string) {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	antigravityDisabledModels.mu.Lock()
	delete(antigravityDisabledModels.sets, authID)
	antigravityDisabledModels.mu.Unlock()
}

// antigravityModelDisabled reports whether the upstream catalog said this
// credential cannot use the model.
//
// The match is on a segment boundary rather than an equality: the catalog names
// a whole family (gemini-4-argon) while callers ask for one thinking level of it
// (gemini-4-argon-high). Requiring the prefix to end at a "-" or at the end of
// the key keeps gemini-4-argon from also swallowing a hypothetical
// gemini-4-argonite.
func antigravityModelDisabled(authID, model string, now time.Time) bool {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return false
	}
	key := strings.ToLower(canonicalModelKey(model))
	if key == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	antigravityDisabledModels.mu.Lock()
	defer antigravityDisabledModels.mu.Unlock()
	set, ok := antigravityDisabledModels.sets[authID]
	if !ok {
		return false
	}
	for prefix, expiry := range set {
		if !now.Before(expiry) {
			delete(set, prefix)
			continue
		}
		if key == prefix || strings.HasPrefix(key, prefix+"-") {
			return true
		}
	}
	if len(set) == 0 {
		delete(antigravityDisabledModels.sets, authID)
	}
	return false
}
