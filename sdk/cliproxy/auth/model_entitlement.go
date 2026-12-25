package auth

import (
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// This file holds the two answers to one question: which Antigravity
// credentials may be asked for a model at all.
//
//   - antigravityModelMinTier is a static statement about the subscription a
//     model needs. It is what the gateway's credential registry knows.
//   - modelRejectionStore is what the upstream has actually answered, one
//     (credential, model) pair at a time. It exists because the static table
//     cannot express "this particular pro account does not have it".
//
// Measurements behind both, taken from the live pool (tail of usage.jsonl,
// 2026-10-14; full table in _stage/opus55-404-findings.md):
//
//	claude-opus-5-5-high     free    0 ok /   157 not-found   pro 152 ok / 661 not-found
//	claude-sonnet-5-5-high   free    0 ok / 14181 not-found   pro  73 ok / 197 not-found
//	gemini-4-argon-high      free    0 ok / 21087 not-found   pro   0 ok / 15665 not-found
//	claude-opus-4-6-thinking free  168 ok /     0 not-found   <- served to free
//	claude-sonnet-4-6        free 4136 ok /     0 not-found   <- served to free
//	gemini-3.7-flash-high    free 10812 ok /   744 not-found  <- served to free
//
// The 4-6 and 3.x families are deliberately absent from the table: free
// accounts do serve them, so gating them would throw away working supply.

// antigravityModelMinTier maps a model-name fragment to the least subscription
// tier that serves it. Entries are matched against the canonical model key.
//
// The gemini-4 family deliberately has no entry here. Its gate is per account
// rather than per tier — measured 2026-11-20, 4 of 24 pro credentials were
// served gemini-4-argon-{low,medium,high} while the other 20 were offered only
// gemini-4-argon-disabled, and the catalog tag says "available to Ultra and paid
// Pro plan subscribers". Gating it to ultra would therefore drop the pro
// accounts that can actually serve it, and gating it to pro would drop the free
// accounts that can. The catalog's own "-disabled" verdict is the only exact
// signal, and the scheduler reads it (antigravity_model_availability.go).
//
// The claude entries stay: those models are absent from a non-entitled account's
// catalog entirely rather than flagged, so there is no flag to read.
var antigravityModelMinTier = []struct {
	match string
	tier  string
}{
	{match: "claude-opus-5-5", tier: "pro"},
	{match: "claude-sonnet-5-5", tier: "pro"},
}

// antigravityMinTierFor returns the least tier that serves model, and whether
// the model is gated at all. The match is on the canonical key so a thinking
// suffix cannot slip a gated model past the gate.
func antigravityMinTierFor(model string) (string, bool) {
	key := strings.ToLower(canonicalModelKey(model))
	if key == "" {
		return "", false
	}
	for _, entry := range antigravityModelMinTier {
		if strings.Contains(key, entry.match) {
			return entry.tier, true
		}
	}
	return "", false
}

// Gemini-4 access.
//
// The gemini-4 family is not gated by subscription tier: a paid plan does not
// guarantee it and a free plan does not exclude it. What decides is the
// account's own catalog answer, which the portal reads when it verifies the
// credential and records as the per-credential "gemini4" flag in user-creds.json
// (see logging.CredentialHasGemini4). The scheduler requires that flag, so a
// credential nobody has measured cannot serve the family — "unknown" is not a
// licence.
//
// The flag is deliberately separate from account_type: the label answers "which
// plan and does it reach paid-only models" (free / free-beta / plus / plus-paid /
// pro / pro-paid), while gemini-4 is a per-account catalog fact that cuts across
// all six. Encoding it in the label made a plus account with gemini-4
// unrepresentable and a pro account without it look capable.

// antigravityGemini4Model reports whether model belongs to the gemini-4
// family. The match is on segment boundaries: canonicalModelKey only strips a
// parenthesised suffix, so "gemini-4-argon-high" arrives intact and must
// match, while a hypothetical "gemini-40" must not.
func antigravityGemini4Model(model string) bool {
	key := strings.ToLower(canonicalModelKey(model))
	if key == "" {
		return false
	}
	return key == "gemini-4" || strings.HasPrefix(key, "gemini-4-")
}

// AntigravityGemini4Model reports whether model belongs to the gemini-4 family.
// It is exported for the request-level entitlement gate in internal/api, which
// has to reach the same verdict as the scheduler below: two copies of this rule
// would drift, and a gate that disagrees with the selector is worse than none.
func AntigravityGemini4Model(model string) bool { return antigravityGemini4Model(model) }

// antigravityTierRank orders the plan labels the gateway records in
// user-creds.json. The labels come from the gateway's friendlyAntigravityTier
// (discord-gateway/usercreds.go), which folds the upstream paidTier ids into
// free / plus / pro and passes anything else through verbatim — verbatim is how
// an "ultra" label would arrive, which is why the ordering looks for it by
// substring rather than by an exact id.
//
// The paid suffix rides along on the plan it belongs to: "pro-paid" contains
// "pro" and ranks 2, "plus-paid" contains "plus" and ranks 1, "free-beta"
// contains neither and ranks 0. A suffix therefore never grants a claude
// entitlement the underlying plan does not have, and never takes one away.
//
// Anything unrecognised ranks 0, alongside free: an unknown label must never be
// read as a paid subscription.
func antigravityTierRank(label string) int {
	label = strings.ToLower(strings.TrimSpace(label))
	if label == "" {
		return 0
	}
	switch {
	case strings.Contains(label, "ultra"):
		return 4
	case strings.Contains(label, "elite"):
		return 3
	case strings.Contains(label, "pro"):
		return 2
	case strings.Contains(label, "plus"):
		return 1
	default:
		// free, free-tier, free-beta, freebuff, unknown, and anything else.
		return 0
	}
}

// antigravityUnderMinTier reports whether a credential whose registry label is
// accountType is below the tier a gated model needs.
//
// A credential with no recorded label is left alone. The registry cannot prove
// it is unpaid, and blocking on the absence of a label would silently drop
// supply on nothing but a gap in the registry — which is exactly what happens
// for a credential uploaded outside the portal. Those pairs are the job of the
// rejection store below, which judges them on what upstream actually answered.
func antigravityUnderMinTier(accountType, minTier string) bool {
	if strings.TrimSpace(accountType) == "" {
		return false
	}
	return antigravityTierRank(accountType) < antigravityTierRank(minTier)
}

const (
	// modelRejectionStrikes is how many consecutive not-found answers a
	// (credential, model) pair must collect before the pair leaves the rotation.
	// It is deliberately far above one: claude-opus-5-5-high was observed both
	// succeeding and failing on the same credential within a day (15 ok /
	// 5 not-found), so a single answer is not evidence that a credential can
	// never serve a model. A pair that genuinely cannot reach a model collects
	// hundreds of strikes a day, so the threshold still separates the two cases
	// within minutes.
	modelRejectionStrikes = 10

	// modelRejectionTTL bounds how long a struck pair stays out. It also makes
	// the block self-clearing: entitlement changes do not need a restart, and a
	// pair that was wrongly struck costs at most this window.
	modelRejectionTTL = 12 * time.Hour
)

type modelRejectionKey struct {
	authID string
	model  string
}

// modelRejectionStore counts consecutive not-found answers per (credential,
// model) pair and remembers the ones that crossed modelRejectionStrikes.
//
// It is intentionally independent of the cooling switch: the operator runs with
// disable-cooling, which is the right trade for transient upstream errors, but a
// repeated not-found is a capability fact rather than a transient fault. The
// pair block still clears on the first success and expires by itself, so nothing
// here is a permanent write-off.
type modelRejectionStore struct {
	mu      sync.Mutex
	strikes map[modelRejectionKey]int
	blocked map[modelRejectionKey]time.Time
}

var modelRejections = &modelRejectionStore{}

// noteFailure records one not-found answer. It returns the expiry of the block
// when this call is the one that tripped it, and the zero time otherwise, so the
// caller can log each transition exactly once.
func (s *modelRejectionStore) noteFailure(authID, model string, now time.Time) time.Time {
	authID = strings.TrimSpace(authID)
	model = canonicalModelKey(model)
	if authID == "" || model == "" {
		return time.Time{}
	}
	key := modelRejectionKey{authID: authID, model: model}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.strikes == nil {
		s.strikes = make(map[modelRejectionKey]int)
	}
	if until, ok := s.blocked[key]; ok {
		if now.Before(until) {
			// Already out; keep the counter parked so a late duplicate answer
			// cannot extend the block beyond one TTL.
			return time.Time{}
		}
		delete(s.blocked, key)
		delete(s.strikes, key)
	}
	s.strikes[key]++
	if s.strikes[key] < modelRejectionStrikes {
		return time.Time{}
	}
	delete(s.strikes, key)
	if s.blocked == nil {
		s.blocked = make(map[modelRejectionKey]time.Time)
	}
	until := now.Add(modelRejectionTTL)
	s.blocked[key] = until
	return until
}

// noteSuccess clears everything remembered for the pair: a credential that
// served the model is able to serve it, so neither the strike count nor an
// active block may outlive that.
func (s *modelRejectionStore) noteSuccess(authID, model string) {
	authID = strings.TrimSpace(authID)
	model = canonicalModelKey(model)
	if authID == "" || model == "" {
		return
	}
	key := modelRejectionKey{authID: authID, model: model}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.strikes != nil {
		delete(s.strikes, key)
	}
	if s.blocked != nil {
		delete(s.blocked, key)
	}
}

// blockedUntil reports whether the pair is currently out of rotation, and until
// when. Expired entries are dropped on sight so the maps cannot grow forever.
func (s *modelRejectionStore) blockedUntil(authID, model string, now time.Time) (time.Time, bool) {
	authID = strings.TrimSpace(authID)
	model = canonicalModelKey(model)
	if authID == "" || model == "" {
		return time.Time{}, false
	}
	key := modelRejectionKey{authID: authID, model: model}
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.blocked[key]
	if !ok {
		return time.Time{}, false
	}
	if !now.Before(until) {
		delete(s.blocked, key)
		return time.Time{}, false
	}
	return until, true
}

// pruneRejections drops every expired block. It is called from the selection
// path cheaply via blockedUntil, and exists for callers that want to bound the
// map without a lookup.
func (s *modelRejectionStore) pruneRejections(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, until := range s.blocked {
		if !now.Before(until) {
			delete(s.blocked, key)
		}
	}
}

func logModelRejectionTripped(authID, model string, until time.Time, provider string) {
	log.Warnf("model rejection: credential %s (provider %s) removed for %s after %d consecutive not-found answers (until %s)",
		authID, provider, model, modelRejectionStrikes, until.UTC().Format(time.RFC3339))
}
