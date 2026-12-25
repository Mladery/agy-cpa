package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// The public quota dashboard used to render one card per credential with its
// full 5h / weekly quota. That exposed every credential's mailbox and project id
// on an unauthenticated page, and the numbers it showed were the wrong thing to
// watch anyway: what actually decides whether the pool can serve traffic is how
// much of it has been killed upstream. This endpoint reports that instead, and
// the dashboard renders it next to the upstream queue pool (/api/quota/status).

const (
	// killRateCacheTTL bounds how often the auth directory is re-read. The
	// dashboard polls on a timer, and the pool is hundreds of files.
	killRateCacheTTL = 60 * time.Second

	// antigravityNotePrefix is the marker the executor writes when it disables a
	// credential after an upstream 403. The same predicate the management API
	// uses (authFileIs403DisableNote) keys off it.
	antigravityNotePrefix = "403"

	// antigravityReasonTOSViolation is the one upstream reason that means the
	// account was actually killed for breaking the terms. Measured on the live
	// pool on 2026-10-17: every credential carrying a 403 note was disabled, so
	// the note is a reliable proxy for "the proxy gave up on this credential".
	antigravityReasonTOSViolation = "TOS_VIOLATION"
	// antigravityReasonPermissionDenied is the reason code when the upstream
	// answers a bare "403 PERMISSION_DENIED" with no finer code. It reads as
	// "this account cannot use Antigravity" rather than "this account is banned",
	// so it is reported separately and never folded into the kill rate.
	antigravityReasonPermissionDenied = "PERMISSION_DENIED"
	// antigravityReasonValidationRequired means the account needs to be verified
	// again. Recoverable, so it is neither a ban nor a dead end.
	antigravityReasonValidationRequired = "VALIDATION_REQUIRED"
	// antigravityReasonSubscriptionRequired means the account has no usable
	// subscription for Antigravity.
	antigravityReasonSubscriptionRequired = "SUBSCRIPTION_REQUIRED"
)

// killRateReasonBucket is one row of the reason breakdown.
type killRateReasonBucket struct {
	Reason  string `json:"reason"`
	Total   int    `json:"total"`
	Dead    int    `json:"dead"`
	Alive   int    `json:"alive"`
	IsBan   bool   `json:"is_ban"`
	Explain string `json:"explain,omitempty"`
}

// killRateSnapshot is the cached payload served by /api/quota/killrate.
type killRateSnapshot struct {
	GeneratedAt string `json:"generated_at"`
	Total       int    `json:"total"`
	Alive       int    `json:"alive"`
	Dead        int    `json:"dead"`
	// DisabledRatio is the blunt "how much of the pool is switched off" number.
	DisabledRatio float64 `json:"disabled_ratio"`
	// RealKilled counts TOS_VIOLATION only: the accounts genuinely banned.
	RealKilled   int     `json:"real_killed"`
	RealKillRate float64 `json:"real_kill_rate"`
	// Unsupported counts the bare PERMISSION_DENIED bucket.
	Unsupported     int     `json:"unsupported"`
	UnsupportedRate float64 `json:"unsupported_rate"`
	// There is deliberately no breaker flag here. The pool level guard
	// (upstreamQuotaGuard) still averages the 5h remaining fraction, but nothing
	// in the request path reads it any more: traffic is gated per credential by
	// credentialBreakerTrippedForFamily, so a pool wide banner would claim that
	// upstream calls are being held back when none are.
	Reasons []killRateReasonBucket `json:"reasons"`
}

var (
	killRateMu       sync.Mutex
	killRateCached   killRateSnapshot
	killRateCachedAt time.Time
)

// antigravityAuthFileLite is the subset of an auth file the kill-rate accounting
// needs. It is deliberately separate from antigravityAuthFile: that one is for
// probing live quota and skips disabled credentials entirely, which is exactly
// the population this endpoint is about.
type antigravityAuthFileLite struct {
	Type     string `json:"type"`
	Disabled bool   `json:"disabled"`
	Note     string `json:"note"`
}

// antigravityNoteReason extracts the reason code from an executor 403 note.
//
// The notes the executors write have the shape
//
//	403 PERMISSION_DENIED TOS_VIOLATION: <detail>
//	403 PERMISSION_DENIED: <detail>
//
// so the reason is the last whitespace separated token before the colon, and the
// status word is the one after "403". Matching is exact on those tokens: the
// caller compares the result with equality, never with a substring test, because
// a note body can contain arbitrary upstream text.
func antigravityNoteReason(note string) (reason string, isDisableNote bool) {
	trimmed := strings.TrimSpace(note)
	if trimmed == "" {
		return "", false
	}
	head := trimmed
	if idx := strings.IndexByte(head, ':'); idx >= 0 {
		head = head[:idx]
	}
	fields := strings.Fields(head)
	if len(fields) == 0 || fields[0] != antigravityNotePrefix {
		// Not an auto-disable note: a region block, a free-text message, or a
		// note this build does not understand.
		return "", false
	}
	// Case-normalised, then compared with equality. Normalising keeps a note that
	// was written in another case classifiable; it does not turn the comparison
	// into a substring test, which is what the detail after the colon would
	// otherwise invite.
	switch len(fields) {
	case 1:
		return antigravityNotePrefix, true
	case 2:
		return strings.ToUpper(fields[1]), true
	default:
		return strings.ToUpper(fields[len(fields)-1]), true
	}
}

// collectKillRate walks the auth directory and tallies the Antigravity pool.
func (s *Server) collectKillRate() killRateSnapshot {
	snapshot := killRateSnapshot{
		GeneratedAt: time.Now().Format(time.RFC3339),
	}
	if s.cfg == nil {
		return snapshot
	}
	dir := s.cfg.AuthDir
	if strings.HasPrefix(dir, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, strings.TrimPrefix(dir, "~"))
		}
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Clean(dir), "*.json"))
	if err != nil {
		return snapshot
	}

	type tally struct{ total, dead int }
	buckets := map[string]*tally{}
	order := []string{}
	for _, path := range matches {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var lite antigravityAuthFileLite
		if err := json.Unmarshal(raw, &lite); err != nil {
			continue
		}
		// Only the Antigravity pool: the same field the rest of the proxy
		// resolves the provider from.
		if !strings.EqualFold(strings.TrimSpace(lite.Type), "antigravity") {
			continue
		}
		reason, isNote := antigravityNoteReason(lite.Note)
		if !isNote {
			reason = "none"
		}
		bucket, ok := buckets[reason]
		if !ok {
			bucket = &tally{}
			buckets[reason] = bucket
			order = append(order, reason)
		}
		bucket.total++
		snapshot.Total++
		if lite.Disabled {
			bucket.dead++
			snapshot.Dead++
		}
	}
	snapshot.Alive = snapshot.Total - snapshot.Dead

	// Stable, meaningful ordering: the ban bucket first, then the other named
	// reasons by size, then the un-noted remainder.
	rank := func(reason string) int {
		switch reason {
		case antigravityReasonTOSViolation:
			return 0
		case antigravityReasonPermissionDenied:
			return 1
		case "none":
			return 3
		default:
			return 2
		}
	}
	for i := 1; i < len(order); i++ {
		for j := i; j > 0; j-- {
			left, right := buckets[order[j-1]], buckets[order[j]]
			if rank(order[j-1]) < rank(order[j]) ||
				(rank(order[j-1]) == rank(order[j]) && left.total >= right.total) {
				break
			}
			order[j-1], order[j] = order[j], order[j-1]
		}
	}
	for _, reason := range order {
		bucket := buckets[reason]
		row := killRateReasonBucket{
			Reason: reason,
			Total:  bucket.total,
			Dead:   bucket.dead,
			Alive:  bucket.total - bucket.dead,
		}
		switch reason {
		case antigravityReasonTOSViolation:
			row.IsBan = true
			row.Explain = "上游判定违规封号（真杀号）"
			snapshot.RealKilled = bucket.total
		case antigravityReasonPermissionDenied:
			row.Explain = "账号不能使用 AGY，不是封号"
			snapshot.Unsupported = bucket.total
		case antigravityReasonValidationRequired:
			row.Explain = "需重新验证账号（可救）"
		case antigravityReasonSubscriptionRequired:
			row.Explain = "账号没有可用订阅"
		case "none":
			row.Explain = "没有 403 note"
		default:
			row.Explain = "其它 403 原因"
		}
		snapshot.Reasons = append(snapshot.Reasons, row)
	}

	if snapshot.Total > 0 {
		snapshot.DisabledRatio = float64(snapshot.Dead) / float64(snapshot.Total)
		snapshot.RealKillRate = float64(snapshot.RealKilled) / float64(snapshot.Total)
		snapshot.UnsupportedRate = float64(snapshot.Unsupported) / float64(snapshot.Total)
	}
	return snapshot
}

// handleQuotaKillRate reports how much of the Antigravity pool the upstream has
// killed. Public and unauthenticated, like the dashboard that renders it, so it
// carries aggregate counts only: no mailbox, no project id, no file name.
func (s *Server) handleQuotaKillRate(c *gin.Context) {
	force := c.Query("force") == "1"
	killRateMu.Lock()
	defer killRateMu.Unlock()
	if force || killRateCachedAt.IsZero() || time.Since(killRateCachedAt) >= killRateCacheTTL {
		killRateCached = s.collectKillRate()
		killRateCachedAt = time.Now()
	}
	c.JSON(http.StatusOK, killRateCached)
}
