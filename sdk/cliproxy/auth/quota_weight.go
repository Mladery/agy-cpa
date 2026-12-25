package auth

import (
	"math"
	"strings"
	"time"
)

// AntigravityQuotaFractionForProject resolves the live remaining 5h quota
// fraction (0..1) for an Antigravity project and model family (gemini / claude
// / other). It is registered by the API layer, which owns the upstream quota
// cache, and stays nil until that layer initializes. The hook takes a project
// id (not an auth id) so it can be invoked while the scheduler holds its own
// lock without re-entering the auth manager (which would deadlock on the
// manager RWMutex). When nil (or when no fraction is known for a project),
// selection falls back to the static weight and behaves exactly as before.
var AntigravityQuotaFractionForProject func(projectID, family string) float64

// AntigravityBreakerStateForProject resolves the per-credential breaker state
// for an Antigravity project and model family: whether the credential is
// currently tripped (5h / weekly remaining quota at/below the configured
// threshold) and when it recovers (next window reset). It is registered by the
// API layer alongside AntigravityQuotaFractionForProject and stays nil until
// then. While nil (or not tripped), availability selection behaves exactly as
// before — the hook never blocks when disabled or unknown.
var AntigravityBreakerStateForProject func(projectID, family string) (tripped bool, until time.Time)

// AntigravityQuotaBanStateForAuth resolves the in-memory quota-ban state for
// an Antigravity credential and model family: whether the credential is
// currently held out because its upstream 5h quota for the family has been
// exhausted (a reactive ban set by the executor after a 429), and when the ban
// lifts. It is registered by the API layer when the Antigravity executor
// initializes and stays nil until then. While nil (or not banned), selection
// behaves exactly as before. The hook is keyed by auth ID (not project) because
// the reactive ban applies per credential, unlike the per-project breaker.
var AntigravityQuotaBanStateForAuth func(authID, family string) (banned bool, until time.Time)

// AntigravityBreakerStateForAuth is the credential-keyed counterpart of
// AntigravityBreakerStateForProject: whether this single credential's own
// cached quota for the family is at/below the configured breaker threshold
// (tripped) and the reset time that lifts it. It is registered by the API
// layer, which owns the per-credential quota cache rows, and stays nil until
// then. The hook is keyed by auth ID because hundreds of credentials can share
// one upstream project id, so a project-keyed state is an aggregate over
// siblings (see aggregateProjectQuotaEntry) and can never exclude the one
// drained credential. Like the project-keyed hook it takes plain strings so it
// can run while the scheduler holds its own lock: it must never re-enter the
// auth manager (that deadlocks on the manager RWMutex).
var AntigravityBreakerStateForAuth func(authID, family string) (tripped bool, until time.Time)

// AntigravityQuotaFractionForAuth is the credential-keyed counterpart of
// AntigravityQuotaFractionForProject: the live remaining 5h quota fraction
// (0..1) of one credential for a model family. It is registered by the API
// layer and stays nil until then. Callers prefer it over the project aggregate
// and fall back to the project-keyed hook only when it reports no data
// (negative), so a credential unknown to the cache keeps today's behaviour.
var AntigravityQuotaFractionForAuth func(authID, family string) float64

// antigravityQuotaWeightScale maps a remaining-fraction (0..1) into an integer
// weight range with enough resolution to express strong skew (e.g. 0.9 -> 90,
// 0.05 -> 5, an ~18x preference) while keeping both credentials eligible.
const antigravityQuotaWeightScale = 100

// antigravityProjectIDFromAuth returns the Antigravity project_id carried on
// the auth metadata, or "" when absent. The project id is the stable key the
// upstream quota cache is indexed by.
func antigravityProjectIDFromAuth(auth *Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	if v, ok := auth.Metadata["project_id"].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// antigravityQuotaFamily maps a model name to the Antigravity quota family whose
// 5h bucket should gate selection. It mirrors the executor's family classifier
// so gemini requests weigh the gemini quota and claude/gpt requests weigh the
// claude/gpt quota.
func antigravityQuotaFamily(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(m, "claude"):
		return "claude"
	case strings.Contains(m, "gemini"):
		return "gemini"
	default:
		return "other"
	}
}

// antigravityQuotaUnknownFraction is reported by the credential-keyed quota
// fraction hook when the cache holds no row (or no bucket) for that credential
// and family. Remaining fractions are always 0..1, so a negative value is
// unambiguous and lets the caller fall back to the project-keyed hook.
const antigravityQuotaUnknownFraction = -1

// antigravityQuotaWeightMultiplier returns the fraction to multiply a
// credential's static weight by, based on its live remaining quota for the
// family. The credential's own cache entry wins over the project aggregate, and
// the project aggregate is consulted only when the credential entry carries no
// bucket for that family. A depleted or unknown fraction is heavily
// deprioritized (but kept eligible) so the availability layer — not load
// balancing — owns hard blocks.
func antigravityQuotaWeightMultiplier(projectID, authID, family string) float64 {
	f := 1.0
	switch {
	case AntigravityQuotaFractionForAuth != nil && strings.TrimSpace(authID) != "":
		if perCredential := AntigravityQuotaFractionForAuth(authID, family); perCredential >= 0 {
			f = perCredential
		} else if AntigravityQuotaFractionForProject != nil {
			f = AntigravityQuotaFractionForProject(projectID, family)
		}
	case AntigravityQuotaFractionForProject != nil:
		f = AntigravityQuotaFractionForProject(projectID, family)
	default:
		return 1
	}
	if f <= 0 {
		return 0.01
	}
	if f > 1 {
		f = 1
	}
	return f
}

// antigravitySchedulerMinFraction is the remaining 5h quota a credential must
// still hold before the scheduler will route a request to it. It is the
// scheduler's own floor and is deliberately independent of the credential
// breaker's threshold: the breaker is the hard stop that takes a drained
// credential out of rotation until its window resets, while this floor keeps
// near-empty credentials out of routing so the last few percent of a window are
// not burned on requests that would 429 their siblings.
const antigravitySchedulerMinFraction = 0.10

// antigravityQuotaFloorPassed reports whether a credential still has enough
// remaining quota for the requested family to be worth a request. Unknown quota
// (negative fraction, or no cache yet) passes: a missing measurement must never
// silently empty the pool.
func antigravityQuotaFloorPassed(meta *scheduledAuthMeta, family string) bool {
	if meta == nil {
		return true
	}
	if strings.ToLower(strings.TrimSpace(meta.providerKey)) != "antigravity" {
		return true
	}
	return antigravityQuotaFractionAboveFloor(meta.authID, family)
}

// antigravityQuotaFloorPassedForAuth is the auth-keyed form of the floor check,
// used by the fail-fast path which holds credentials rather than scheduler
// entries. It answers the same question with the same floor, so routing and the
// client-visible "no credential has quota" error can never disagree.
func antigravityQuotaFloorPassedForAuth(auth *Auth, family string) bool {
	if auth == nil {
		return true
	}
	if strings.ToLower(strings.TrimSpace(executorKeyFromAuth(auth))) != "antigravity" {
		return true
	}
	return antigravityQuotaFractionAboveFloor(strings.TrimSpace(auth.ID), family)
}

// antigravityQuotaFractionAboveFloor reports whether the credential's known
// remaining fraction for the family is at or above the scheduler floor.
func antigravityQuotaFractionAboveFloor(authID, family string) bool {
	if AntigravityQuotaFractionForAuth == nil || strings.TrimSpace(authID) == "" {
		return true
	}
	fraction := AntigravityQuotaFractionForAuth(authID, family)
	if fraction < 0 {
		return true
	}
	return fraction >= antigravitySchedulerMinFraction
}

// effectiveScheduledWeight returns the weight used for smooth weighted selection
// of a scheduled auth. For the antigravity provider it multiplies the static
// weight by the live remaining-quota fraction for the requested family, so
// traffic skews toward credentials with more quota. Other providers are
// unaffected.
func effectiveScheduledWeight(entry *scheduledAuth, family string) int64 {
	if entry == nil || entry.meta == nil {
		return 0
	}
	base := entry.meta.weight
	if base <= 0 {
		return base
	}
	if strings.ToLower(strings.TrimSpace(entry.meta.providerKey)) != "antigravity" {
		return base
	}
	scaled := int64(math.Round(float64(base) * antigravityQuotaWeightMultiplier(entry.meta.projectID, entry.meta.authID, family) * antigravityQuotaWeightScale))
	if scaled < 1 {
		return 1
	}
	return scaled
}
