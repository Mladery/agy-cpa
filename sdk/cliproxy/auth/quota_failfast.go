package auth

import (
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// ErrorCodeModelQuotaUnavailable marks the fail-fast rejection of a request
// whose model family no Antigravity credential can serve: every candidate is
// held back by quota state this process already knows about (the quota breaker
// or the executor's reactive 429 ban). It is deliberately a client error so
// clients stop retrying instead of burning a 429 storm, and it is raised only
// on positive knowledge — missing quota data keeps the previous behaviour.
const ErrorCodeModelQuotaUnavailable = "model_quota_unavailable"

// antigravityPoolQuotaFailFastDisabled disables the fail-fast rejection for
// model families the credential pool cannot serve. Default false: the feature
// is on unless an operator turns it off (see config.QuotaUnavailableConfig).
var antigravityPoolQuotaFailFastDisabled atomic.Bool

// SetAntigravityPoolQuotaFailFastDisabled toggles the fail-fast rejection of
// requests for model families the whole credential pool cannot serve. The
// config layer pushes the operator's setting here, mirroring
// SetQuotaCooldownDisabled.
func SetAntigravityPoolQuotaFailFastDisabled(disabled bool) {
	antigravityPoolQuotaFailFastDisabled.Store(disabled)
}

// AntigravityPoolQuotaFailFastDisabled reports whether the fail-fast rejection
// is currently disabled.
func AntigravityPoolQuotaFailFastDisabled() bool {
	return antigravityPoolQuotaFailFastDisabled.Load()
}

// antigravityCredentialQuotaBreaker reports whether this credential's own
// cached quota for the family is at/below the configured breaker threshold, and
// when it recovers. The credential-keyed hook is authoritative; the
// project-keyed hook is consulted only as a fallback for credentials whose own
// cache row carries no bucket for the family (or when no credential-keyed hook
// is registered). Nothing is known -> not tripped with known=false, so selection
// behaves exactly as before.
func antigravityCredentialQuotaBreaker(auth *Auth, family string) (tripped bool, until time.Time, known bool) {
	if auth == nil {
		return false, time.Time{}, false
	}
	authID := strings.TrimSpace(auth.ID)
	if AntigravityBreakerStateForAuth != nil && authID != "" {
		tripped, until = AntigravityBreakerStateForAuth(authID, family)
		return tripped, until, true
	}
	if AntigravityBreakerStateForProject == nil {
		return false, time.Time{}, false
	}
	projectID := antigravityProjectIDFromAuth(auth)
	if projectID == "" {
		return false, time.Time{}, false
	}
	tripped, until = AntigravityBreakerStateForProject(projectID, family)
	return tripped, until, true
}

// antigravityQuotaBanStateFor resolves the executor's reactive quota ban either
// credential-keyed (when the credential has its own cache row) or project-keyed.
func antigravityQuotaBanStateFor(auth *Auth, family string, credentialKeyed bool) (bool, time.Time) {
	if auth == nil {
		return false, time.Time{}
	}
	if AntigravityQuotaBanStateForAuth == nil {
		return false, time.Time{}
	}
	key := strings.TrimSpace(auth.ID)
	if !credentialKeyed {
		if key = antigravityProjectIDFromAuth(auth); key == "" {
			return false, time.Time{}
		}
	}
	return AntigravityQuotaBanStateForAuth(key, family)
}

// antigravityCredentialQuotaBlockedForFamily reports whether this credential is
// currently held back from the model family by quota state we hold, and the
// reset time that lifts it. The credential-keyed breaker and ban are
// authoritative because hundreds of credentials can share one upstream project
// id, so a project aggregate can hide a drained credential behind a healthy
// sibling. The project-keyed hooks remain the fallback for a credential whose
// own cache row carries no data for the family. A credential no hook classifies
// reports false, so the caller never claims an exhaustion it cannot prove.
func antigravityCredentialQuotaBlockedForFamily(auth *Auth, family string) (bool, time.Time) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return false, time.Time{}
	}
	tripped, until, known := antigravityCredentialQuotaBreaker(auth, family)
	if tripped {
		return true, until
	}
	if banned, until := antigravityQuotaBanStateFor(auth, family, known); banned {
		return true, until
	}
	if known {
		return false, time.Time{}
	}
	if AntigravityBreakerStateForProject == nil {
		return false, time.Time{}
	}
	projectID := antigravityProjectIDFromAuth(auth)
	if projectID == "" {
		return false, time.Time{}
	}
	if banned, until := AntigravityBreakerStateForProject(projectID, family); banned {
		return true, until
	}
	return false, time.Time{}
}

// noServiceableAuthForFamilyError returns the fail-fast error for a request
// whose model family no candidate can serve, or nil when the previous
// behaviour must be kept. It fires only on positive knowledge: every candidate
// for this provider is held back by quota state we hold, the pool is not empty,
// and no candidate is merely rate-limited, disabled, unknown to the quota cache,
// or blocked for another reason. A single cooling credential must never turn
// into a station-wide failure, so any candidate that is not quota-blocked keeps
// the request on the normal retry path.
func noServiceableAuthForFamilyError(auths []*Auth, provider, model string) error {
	if AntigravityPoolQuotaFailFastDisabled() || model == "" {
		return nil
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" || provider == "mixed" {
		return nil
	}
	family := antigravityQuotaFamily(canonicalModelKey(model))
	candidates := 0
	serviceable := false
	floorLimited := false
	var earliest time.Time
	for _, candidate := range auths {
		if candidate == nil || candidate.Disabled || candidate.Status == StatusDisabled {
			continue
		}
		if strings.ToLower(strings.TrimSpace(candidate.Provider)) != provider {
			continue
		}
		candidates++
		blocked, until := antigravityCredentialQuotaBlockedForFamily(candidate, family)
		if !blocked && !antigravityQuotaFloorPassedForAuth(candidate, family) {
			// Below the scheduler's routing floor: no request will be routed to
			// this credential, so for the caller it is exactly as unusable as an
			// exhausted one. Reporting the pool as empty here is what stops a
			// client from hammering a family nobody can serve.
			blocked = true
			floorLimited = true
			until = time.Time{}
		}
		if !blocked {
			serviceable = true
			continue
		}
		if !until.IsZero() && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	if candidates == 0 || serviceable {
		return nil
	}
	message := "model " + canonicalModelKey(model) + " is unavailable: every credential with " +
		antigravityQuotaFamilyLabel(family) + " is exhausted"
	if earliest.IsZero() && floorLimited {
		message = "model " + canonicalModelKey(model) + " is unavailable: every credential with " +
			antigravityQuotaFamilyLabel(family) + " is below the " +
			strconv.FormatFloat(antigravitySchedulerMinFraction*100, 'f', -1, 64) + "% routing floor"
	}
	if !earliest.IsZero() {
		message += " until " + earliest.UTC().Format(time.RFC3339)
	}
	return &Error{
		Code:       ErrorCodeModelQuotaUnavailable,
		Message:    message,
		HTTPStatus: http.StatusBadRequest,
	}
}

// noServiceableModelFamilyError is the Mixed-provider counterpart of
// noServiceableAuthForFamilyError: it inspects every provider in the request and
// fires only when that provider's whole candidate set is quota-blocked.
func noServiceableModelFamilyError(auths []*Auth, providers []string, model string) error {
	if AntigravityPoolQuotaFailFastDisabled() || model == "" {
		return nil
	}
	for _, provider := range providers {
		provider = strings.ToLower(strings.TrimSpace(provider))
		if provider == "" || provider == "mixed" {
			continue
		}
		if err := noServiceableAuthForFamilyError(auths, provider, model); err != nil {
			return err
		}
	}
	return nil
}

// antigravityQuotaFamilyLabel renders a quota family for the fail-fast message.
// The claude family covers the upstream "Claude and GPT models" group.
func antigravityQuotaFamilyLabel(family string) string {
	switch family {
	case "gemini":
		return "Gemini quota"
	case "claude":
		return "Claude quota"
	default:
		return "shared quota"
	}
}
