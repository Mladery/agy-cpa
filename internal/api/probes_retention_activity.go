package api

import (
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
)

// Per-account model-call activity, for the retention view on the portal.
//
// The weekly sweep decides retention once per cycle and writes its verdict to the
// gateway's retention registry. Between two runs that verdict is stale by design:
// an account that calls a model the day after a sweep keeps showing the previous
// cycle's answer (「未留存」) until the next sweep runs, which is exactly the bug
// users reported. The sweep cannot be run per request, so the portal needs a live
// signal instead.
//
// This endpoint publishes that signal: for every gateway account, the last day it
// completed a successful model call, taken from the same per-user daily buckets
// the usage profile already folds out of the usage ledger. The gateway merges it
// with the sweep's registry.
//
// Retention parity with the sweep is deliberate and must be kept:
//   - the sweep retains an account whose exact API key served a request inside the
//     current cycle, so the signal here can only ever ADD a retention, never take
//     one away — the registry's verdict still wins whenever it says retained;
//   - only *successful* calls count (the buckets count requests and successes
//     separately), because a failed call is not usage;
//   - the window matches the sweep's cycle: an account with no successful call
//     inside it is not reported as active.
//
// Only the call signal is published, on purpose. The sweep's other retention
// reason — a working contributed credential — is judged against the credential
// liveness watermark inside the management handler; re-deriving that here would
// mean two implementations of one rule, and a stale badge for an account that
// merely holds a healthy credential is not the reported problem.

// probeAccountActivityView is one account's recent model-call activity.
type probeAccountActivityView struct {
	UserID string `json:"user_id"`
	// LastSuccessDay is the most recent UTC day (YYYY-MM-DD) with at least one
	// successful model call, empty when the account has none inside the window.
	LastSuccessDay string `json:"last_success_day,omitempty"`
	// SuccessDays counts how many days inside the window carried a successful
	// call, so the gateway can render "called on N days" without extra state.
	SuccessDays int `json:"success_days"`
	// Successes is the total number of successful calls inside the window.
	Successes int64 `json:"successes"`
}

// probeRetentionActivity is the payload served to the gateway.
type probeRetentionActivity struct {
	GeneratedAt string                              `json:"generated_at"`
	WindowDays  int                                 `json:"window_days"`
	Day         string                              `json:"day"`
	Accounts    map[string]probeAccountActivityView `json:"accounts"`
}

// retentionActivityWindowDays bounds the activity window. It matches the weekly
// retention cycle: a call older than this cannot retain an account anyway, so
// reading further back would only cost memory. The window is inclusive of today,
// so it spans exactly this many calendar days.
const retentionActivityWindowDays = 7

// buildProbeRetentionActivity assembles the per-account activity view. It walks
// the same per-user daily buckets the usage profile uses, so the numbers cannot
// disagree with the panel's own usage view.
func buildProbeRetentionActivity(now time.Time) probeRetentionActivity {
	inputs := stationProbes.snapshotUserProfileInputs()
	day := quotaDayKey(now)
	today := now.UTC().Format(probeUserProfileDayLayout)
	// today is included, so the oldest day in the window is window-1 days back:
	// subtracting the full window would report one day too many.
	cutoff := now.UTC().AddDate(0, 0, -(retentionActivityWindowDays - 1)).Format(probeUserProfileDayLayout)

	view := probeRetentionActivity{
		GeneratedAt: now.UTC().Format(time.RFC3339),
		Day:         day,
		Accounts:    make(map[string]probeAccountActivityView),
	}
	days := make([]string, 0, len(inputs.Days))
	for date, bucket := range inputs.Days {
		if bucket == nil || date < cutoff || date > today {
			continue
		}
		days = append(days, date)
	}
	sort.Strings(days)
	// The window is a property of the retention cycle, not of how many days happen
	// to hold data, so it is reported as the constant: a reviewer comparing this
	// signal with the sweep must see the same number the sweep uses.
	view.WindowDays = retentionActivityWindowDays

	for _, date := range days {
		bucket := inputs.Days[date]
		for user, counts := range bucket.Users {
			if user == "" || user == probeUserUnattributedKey || counts.Success <= 0 {
				continue
			}
			row := view.Accounts[user]
			row.UserID = user
			row.SuccessDays++
			row.Successes += counts.Success
			if date > row.LastSuccessDay {
				row.LastSuccessDay = date
			}
			view.Accounts[user] = row
		}
	}
	return view
}

// GetProbeRetentionActivity serves GET /v0/management/probe-retention-activity:
// the live per-account activity the gateway's retention card needs, so a model
// call is reflected on the portal immediately instead of at the next sweep.
func (s *Server) GetProbeRetentionActivity(c *gin.Context) {
	view := buildProbeRetentionActivity(time.Now())
	c.JSON(http.StatusOK, gin.H{"probe_retention_activity": view})
}
