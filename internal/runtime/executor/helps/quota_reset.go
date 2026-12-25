package helps

import "time"

// AntigravityQuotaWindow is the per-family quota state for a single window
// (5h or weekly). Exhausted reports whether the upstream remaining fraction has
// hit zero; ResetTime is the upstream-reported refill moment. Exists is false
// when the upstream quota summary carried no such window for the family (so a
// zero-valued window is not mistaken for a depleted one).
type AntigravityQuotaWindow struct {
	Exists    bool
	Exhausted bool
	ResetTime time.Time
	Remaining float64
}

// QuotaResetTimeLookup resolves a credential's per-family (gemini / claude /
// other) 5-hour quota reset time. The credKey is the Antigravity project_id
// (the stable key used by both the quota cache and the executor auth metadata).
// It is registered by the API layer (internal/api), which owns the Antigravity
// quota cache, and stays nil until that layer initializes. When non-nil, the
// Antigravity executor uses the resolved upstream reset time as the exact
// un-ban moment instead of a fixed default window, so a ban lifts precisely when
// the real quota refills.
var QuotaResetTimeLookup func(credKey, family string) (time.Time, bool)

// QuotaStateForFamily resolves the per-family (gemini / claude / other) quota
// windows from the upstream quota cache owned by the API layer. The credKey is
// the Antigravity project_id. It stays nil until the API layer initializes. The
// executor uses it to confirm whether a 429 "Resource has been exhausted" truly
// corresponds to a depleted 5h or weekly quota before banning a credential.
var QuotaStateForFamily func(credKey, family string) (fiveH, weekly AntigravityQuotaWindow, have bool)

// QuotaStateForCredentialFamily resolves the per-family (gemini / claude / other)
// quota windows of ONE credential from its own cache row, keyed by the auth ID
// (the auth file name for file-backed Antigravity credentials). The executor
// consults it before QuotaStateForFamily when confirming a 429, because hundreds
// of credentials can share one upstream project and the project entry is an
// aggregate that hides a single drained credential behind a healthy sibling.
// It is registered by the API layer and stays nil until then; a credential with
// no own row reports have=false so the caller falls back to the aggregate. It
// takes plain strings because the executor may call it while the conductor holds
// its own lock, so it must never re-enter the auth manager.
var QuotaStateForCredentialFamily func(authID, family string) (fiveH, weekly AntigravityQuotaWindow, have bool)

// AntigravityBreakerState resolves the per-credential breaker state for a
// model family: whether the credential is currently tripped (its 5h or weekly
// remaining quota is at/below the configured threshold) and the exact moment it
// recovers (the next 5h / weekly window reset). The credKey is the Antigravity
// project_id. It stays nil until the API layer initializes; while nil the
// executor treats the credential as untripped and behaves as before.
var AntigravityBreakerState func(credKey, family string) (tripped bool, until time.Time, have bool)
