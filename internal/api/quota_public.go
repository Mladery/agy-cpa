package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

const (
	quotaAntigravityBaseURL      = "https://daily-cloudcode-pa.googleapis.com"
	quotaAntigravityClientID     = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	quotaAntigravityClientSecret = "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"
	quotaCacheTTL                = 5 * time.Minute

	// quotaCacheFileName is the on-disk snapshot of the Antigravity quota
	// cache. It lets the dashboard and quota hooks serve the last known quota
	// right after a restart instead of re-probing every credential upstream.
	quotaCacheFileName = "quota_cache.json"

	// antigravityQuotaUnknownFraction is reported by the credential-keyed quota
	// fraction hook when the cache holds no row (or no bucket) for that
	// credential and family. Remaining fractions are always 0..1, so a negative
	// value is unambiguous and tells the scheduler to fall back to the project
	// aggregate instead of deprioritizing an unknown credential.
	antigravityQuotaUnknownFraction = -1.0
)

type antigravityAuthFile struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Email        string `json:"email"`
	ProjectID    string `json:"project_id"`
	Type         string `json:"type"`
	Disabled     bool   `json:"disabled"`

	// Name is the auth file basename, filled in by listAntigravityAuthFiles. It
	// identifies the credential itself rather than the upstream project, which
	// many credentials can share.
	Name string `json:"-"`
}

type quotaBucket struct {
	BucketID    string  `json:"bucket_id"`
	DisplayName string  `json:"display_name"`
	Window      string  `json:"window"`
	ResetTime   string  `json:"reset_time"`
	Fraction    float64 `json:"remaining_fraction"`
	Description string  `json:"description"`
}

type quotaGroup struct {
	DisplayName string        `json:"display_name"`
	Description string        `json:"description"`
	Buckets     []quotaBucket `json:"buckets"`
}

type antigravityQuotaEntry struct {
	Email     string       `json:"email"`
	ProjectID string       `json:"project_id"`
	Status    string       `json:"status"` // ok | exhausted | error | unknown
	HTTPCode  int          `json:"http_code"`
	Message   string       `json:"message,omitempty"`
	Groups    []quotaGroup `json:"groups"`
	UpdatedAt string       `json:"updated_at"`
}

type quotaCacheItem struct {
	entry antigravityQuotaEntry
	ts    time.Time
}

// quotaCacheRecord is one persisted cache row together with the cache key it was
// stored under: a per-credential key for a single credential's own quota, or a
// bare project id for the project aggregate the breaker/quota hooks read.
type quotaCacheRecord struct {
	Key   string                `json:"key"`
	Entry antigravityQuotaEntry `json:"entry"`
}

// quotaCacheFile is the persisted shape of antigravityQuotaCache.
type quotaCacheFile struct {
	SavedAt string             `json:"saved_at"`
	Entries []quotaCacheRecord `json:"entries"`
}

// UnmarshalJSON accepts both the current row shape ({"key":...,"entry":{...}})
// and the legacy bare-entry shape written before per-credential caching.
func (r *quotaCacheRecord) UnmarshalJSON(raw []byte) error {
	var shaped struct {
		Key   string                 `json:"key"`
		Entry *antigravityQuotaEntry `json:"entry"`
	}
	if err := json.Unmarshal(raw, &shaped); err != nil {
		return err
	}
	if shaped.Entry != nil {
		r.Key = shaped.Key
		r.Entry = *shaped.Entry
		return nil
	}
	// Legacy row: a bare quota entry whose cache key was its project id.
	return json.Unmarshal(raw, &r.Entry)
}

// antigravityQuotaCredentialPrefix namespaces per-credential cache keys. The
// cache also holds the bare project ids the breaker and quota hooks look up, and
// project ids are arbitrary upstream strings, so credential keys must not be
// able to collide with them.
const antigravityQuotaCredentialPrefix = "credential:"

// antigravityQuotaCredentialCacheKey is the cache key of one credential's own
// quota entry. Credential identity comes from the auth file name and falls back
// to the email when the name is unknown; it is never the project id, because
// hundreds of credentials can share one upstream project.
func antigravityQuotaCredentialCacheKey(name, email string) string {
	id := strings.TrimSpace(name)
	if id == "" {
		id = strings.TrimSpace(email)
	}
	if id == "" {
		return ""
	}
	return antigravityQuotaCredentialPrefix + id
}

// loadQuotaCacheItem reads one cache row, reporting false for an unknown or
// empty key.
func loadQuotaCacheItem(key string) (quotaCacheItem, bool) {
	if strings.TrimSpace(key) == "" {
		return quotaCacheItem{}, false
	}
	v, ok := antigravityQuotaCache.Load(key)
	if !ok {
		return quotaCacheItem{}, false
	}
	item, ok := v.(quotaCacheItem)
	if !ok {
		return quotaCacheItem{}, false
	}
	return item, true
}

var antigravityQuotaCache sync.Map // key: credential key or project id -> quotaCacheItem

// persistQuotaCache writes a snapshot of the in-memory Antigravity quota cache
// to disk so a restart can serve the last known quota without re-probing every
// credential. Both the per-credential rows and the project aggregates are
// stored, each under its own key, so per-credential continuity survives a
// restart. Writes go through a temp file + rename so a crash mid-write never
// corrupts the previous snapshot.
func persistQuotaCache(path string) error {
	if path == "" {
		return nil
	}
	var entries []quotaCacheRecord
	antigravityQuotaCache.Range(func(k, v any) bool {
		item, ok := v.(quotaCacheItem)
		if !ok {
			return true
		}
		key, _ := k.(string)
		entries = append(entries, quotaCacheRecord{Key: key, Entry: item.entry})
		return true
	})
	if len(entries) == 0 {
		return nil
	}
	raw, err := json.Marshal(quotaCacheFile{SavedAt: time.Now().Format(time.RFC3339), Entries: entries})
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// loadQuotaCache restores the in-memory Antigravity quota cache from a
// previously persisted snapshot. Loaded entries are timestamped as fresh so a
// restart does not immediately re-probe every credential upstream; the
// background collector refreshes them on its own schedule.
func loadQuotaCache(path string) {
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var cf quotaCacheFile
	if err := json.Unmarshal(raw, &cf); err != nil {
		log.Warnf("quota: ignoring unparsable cache file %s: %v", path, err)
		return
	}
	now := time.Now()
	loaded := 0
	for _, record := range cf.Entries {
		key := strings.TrimSpace(record.Key)
		if key == "" {
			// Legacy snapshot: rows were keyed by project id, which is still the
			// key the project-level hooks read.
			key = strings.TrimSpace(record.Entry.ProjectID)
		}
		if key == "" || strings.TrimSpace(record.Entry.Status) == "" {
			continue
		}
		antigravityQuotaCache.Store(key, quotaCacheItem{entry: record.Entry, ts: now})
		loaded++
	}
	if loaded > 0 {
		log.Infof("quota: restored %d cached quota entries from %s", loaded, path)
	}
}

// quotaCachePath returns the on-disk quota cache path next to the config file.
func (s *Server) quotaCachePath() string {
	if s == nil || s.configFilePath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(s.configFilePath), quotaCacheFileName)
}

// quotaProbeLimiter is a token-bucket rate limiter shared by every quota probe.
// A 500-credential pool refreshing all at once trips the upstream per-egress
// rate limit (RPX), which surfaces as intermittent 403 HTML responses. Pacing
// the probes globally keeps the aggregate under the upstream floor even when a
// single egress carries the traffic.
type quotaProbeLimiter struct {
	mu     sync.Mutex
	qps    float64
	burst  float64
	tokens float64
	last   time.Time
}

func newQuotaProbeLimiter(qps float64) *quotaProbeLimiter {
	if qps <= 0 {
		qps = 3.0
	}
	return &quotaProbeLimiter{qps: qps, burst: qps, tokens: qps}
}

// wait blocks until a token is available or ctx is done. The limiter is global
// across the whole process so concurrent collectors share one pacing budget.
func (l *quotaProbeLimiter) wait(ctx context.Context) error {
	if l == nil {
		return nil
	}
	for {
		l.mu.Lock()
		now := time.Now()
		if l.last.IsZero() {
			l.last = now
			l.tokens = l.burst
		}
		elapsed := now.Sub(l.last).Seconds()
		if elapsed > 0 {
			l.tokens += elapsed * l.qps
			if l.tokens > l.burst {
				l.tokens = l.burst
			}
			l.last = now
		}
		if l.tokens >= 1 {
			l.tokens--
			l.mu.Unlock()
			return nil
		}
		need := time.Duration((1 - l.tokens) / l.qps * float64(time.Second))
		if need <= 0 {
			need = time.Millisecond
		}
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(need):
		}
	}
}

var globalQuotaProbeLimiter = newQuotaProbeLimiter(3.0)

// quotaEmailDirectSplit decides deterministically whether a credential's quota
// probe goes out over the direct IP or through the configured proxy pool. The
// split key is the credential email so the same account always uses the same
// egress family (stable behaviour) while the pool is divided by DirectRatio.
func quotaEmailDirectSplit(email string, directRatio float64) bool {
	if directRatio <= 0 {
		return false
	}
	if directRatio >= 1 {
		return true
	}
	if email == "" {
		return false
	}
	h := crc32.ChecksumIEEE([]byte(email))
	return float64(h%1000)/1000.0 < directRatio
}

// quotaBreakerBaseThreshold is the 5-hour remaining fraction at/below which the
// breaker trips for a two-credential deployment.
const quotaBreakerBaseThreshold = 0.15

// quotaBreakerStepPerCredential raises the trip threshold by this fraction for
// each Antigravity credential beyond the first two (more accounts => trip
// earlier so any single account is less likely to be drained or flagged).
const quotaBreakerStepPerCredential = 0.07

// quotaBreakerMaxThreshold caps the dynamic threshold so it can never exceed 1.
const quotaBreakerMaxThreshold = 0.95

// quotaBreakerThresholdFor returns the dynamic trip threshold for n Antigravity
// credentials: 15% at two credentials, plus 7% per additional credential.
func quotaBreakerThresholdFor(n int) float64 {
	if n < 2 {
		n = 2
	}
	thr := quotaBreakerBaseThreshold + float64(n-2)*quotaBreakerStepPerCredential
	if thr > quotaBreakerMaxThreshold {
		thr = quotaBreakerMaxThreshold
	}
	return thr
}

// upstreamQuotaGuard tracks the combined (average) 5-hour remaining fraction
// across all Antigravity credentials and trips a circuit breaker when it drops
// to the threshold. It is updated by every quota fetch (and a background
// ticker) so the proxy can pause traffic before the accounts are fully drained.
type upstreamQuotaGuardState struct {
	mu                sync.RWMutex
	remainingFraction float64
	updatedAt         time.Time
	tripped           bool
	have              bool
	lastThreshold     float64
}

var upstreamQuotaGuard = &upstreamQuotaGuardState{}

func (g *upstreamQuotaGuardState) update(minFraction float64, credCount int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.have = true
	g.remainingFraction = minFraction
	g.updatedAt = time.Now()
	thr := quotaBreakerThresholdFor(credCount)
	g.lastThreshold = thr
	// trip when the combined remaining fraction drops to the threshold
	if minFraction <= thr {
		g.tripped = true
	}
	// recover with small hysteresis to avoid flapping
	if minFraction > thr+0.02 {
		g.tripped = false
	}
}

func (g *upstreamQuotaGuardState) snapshot() (tripped bool, minFraction float64, have bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.tripped, g.remainingFraction, g.have
}

func (g *upstreamQuotaGuardState) effectiveThreshold() float64 {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.lastThreshold
}

func (g *upstreamQuotaGuardState) isTripped() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.tripped
}

// computeAvgFiveHourFraction returns the average 5h remaining fraction across
// all groups/entries (i.e. the combined remaining quota when all credentials
// are pooled at equal capacity), or (1, false) when no 5h bucket was observed.
func computeAvgFiveHourFraction(entries []antigravityQuotaEntry) (float64, bool) {
	sum := 0.0
	count := 0
	for _, e := range entries {
		for _, grp := range e.Groups {
			for _, b := range grp.Buckets {
				if b.Window == "5h" {
					sum += b.Fraction
					count++
				}
			}
		}
	}
	if count == 0 {
		return 1.0, false
	}
	return sum / float64(count), true
}

// defaultCredentialBreakerFiveHourPercent is the 5h trip threshold used when
// the config value is unset (0), mirroring the user-facing default of 10%.
const defaultCredentialBreakerFiveHourPercent = 10.0

// defaultCredentialBreakerWeeklyPercent is the weekly (7d) trip threshold used
// when the config value is unset (0), mirroring the user-facing default of 10%.
const defaultCredentialBreakerWeeklyPercent = 10.0

// credentialBreakerThresholds returns the live effective 5h / weekly trip
// percentages (0..100) from the server config, applying the built-in defaults
// when unset.
func (s *Server) credentialBreakerThresholds() (fiveHourPercent, weeklyPercent float64, enabled bool) {
	if s == nil || s.cfg == nil {
		return defaultCredentialBreakerFiveHourPercent, defaultCredentialBreakerWeeklyPercent, false
	}
	cb := s.cfg.CredentialBreaker
	enabled = cb.Enabled
	fiveHourPercent = cb.FiveHourPercent
	if fiveHourPercent <= 0 {
		fiveHourPercent = defaultCredentialBreakerFiveHourPercent
	}
	if fiveHourPercent > 100 {
		fiveHourPercent = 100
	}
	weeklyPercent = cb.WeeklyPercent
	if weeklyPercent <= 0 {
		weeklyPercent = defaultCredentialBreakerWeeklyPercent
	}
	if weeklyPercent > 100 {
		weeklyPercent = 100
	}
	return fiveHourPercent, weeklyPercent, enabled
}

// credentialBreakerTrippedForProjectFamily decides whether a single credential
// is currently tripped for a model family, based purely on the cached upstream
// quota (5h and weekly windows). Weekly depletion dominates: a weekly window at
// or below its threshold trips the credential until the next weekly reset, even
// when the 5h window still looks healthy.
func (s *Server) credentialBreakerTrippedForProjectFamily(projectID, family string) (tripped bool, until time.Time, have bool) {
	fiveHourPct, weeklyPct, enabled := s.credentialBreakerThresholds()
	if !enabled {
		return false, time.Time{}, false
	}
	fiveH, weekly, ok := quotaStateForProjectFamily(projectID, family)
	if !ok {
		return false, time.Time{}, false
	}
	return tripForQuotaWindows(fiveH, weekly, fiveHourPct, weeklyPct)
}

// quotaCredentialRowProvesFamily reports whether a credential's own cached row
// can say anything about the requested family. A row whose probe failed (status
// other than ok: a 403 SUBSCRIPTION_REQUIRED, an expired token, any other
// upstream refusal) and a row without a bucket for that family both fail this
// test.
//
// Selection must not read such a row as "no quota problem": about half the pool
// on a busy station sits in exactly that state, and treating them as
// unconstrained is what kept a 429 storm cycling through every drained
// credential instead of holding the unusable ones out and failing fast once the
// healthy ones were gone too.
func quotaCredentialRowProvesFamily(item quotaCacheItem, family string) bool {
	if !strings.EqualFold(strings.TrimSpace(item.entry.Status), "ok") {
		return false
	}
	_, _, have := quotaWindowsForFamily(item.entry, family)
	return have
}

// quotaCredentialHoldUntil reports when a credential whose own row cannot prove
// quota for the family may be reconsidered: the earliest reset among the windows
// it does carry, so the hold never outlives the upstream window that is expected
// to refill first. A row that carries no usable reset is held for one 5h window,
// the shortest upstream quota period, which is also how long the collector takes
// to see the credential recover.
func quotaCredentialHoldUntil(item quotaCacheItem) time.Time {
	now := time.Now()
	var until time.Time
	for _, grp := range item.entry.Groups {
		for _, b := range grp.Buckets {
			reset, err := time.Parse(time.RFC3339, b.ResetTime)
			if err != nil || !reset.After(now) {
				continue
			}
			if until.IsZero() || reset.Before(until) {
				until = reset
			}
		}
	}
	if until.IsZero() {
		until = now.Add(5 * time.Hour)
	}
	return until
}

// credentialBreakerTrippedForFamily is the credential-keyed counterpart of
// credentialBreakerTrippedForProjectFamily. It evaluates the credential's own
// cache row and reports have=false only when that row is unknown to the cache, so
// the caller can fall back to the project aggregate. The row key is the auth file
// name, which is what the collector writes and what auth.ID is for file-backed
// Antigravity credentials.
//
// A row that exists but cannot prove quota for the family is not "unknown": the
// credential is held out (tripped) until its own windows reset, because a
// credential we cannot clear is far more likely to burn an upstream 429 than to
// serve the request.
func (s *Server) credentialBreakerTrippedForFamily(authID, family string) (tripped bool, until time.Time, have bool) {
	fiveHourPct, weeklyPct, enabled := s.credentialBreakerThresholds()
	if !enabled {
		return false, time.Time{}, false
	}
	item, ok := loadQuotaCacheItem(antigravityQuotaCredentialCacheKey(authID, ""))
	if !ok {
		return false, time.Time{}, false
	}
	if !quotaCredentialRowProvesFamily(item, family) {
		return true, quotaCredentialHoldUntil(item), true
	}
	fiveH, weekly, have := quotaStateForCredentialFamily(antigravityQuotaCredentialCacheKey(authID, ""), family)
	if !have {
		return false, time.Time{}, false
	}
	return tripForQuotaWindows(fiveH, weekly, fiveHourPct, weeklyPct)
}

// tripForQuotaWindows applies the 5h / weekly trip thresholds (percent, 0..100)
// to one credential's cached quota windows. Weekly depletion dominates: a weekly
// window at or below its threshold trips the credential until the next weekly
// reset, even when the 5h window still looks healthy.
func tripForQuotaWindows(fiveH, weekly helps.AntigravityQuotaWindow, fiveHourPct, weeklyPct float64) (tripped bool, until time.Time, have bool) {
	now := time.Now()
	if weekly.Exists && weekly.Remaining >= 0 && weekly.Remaining*100 <= weeklyPct {
		until := weekly.ResetTime
		if until.IsZero() || !until.After(now) {
			until = now.Add(7 * 24 * time.Hour)
		}
		return true, until, true
	}
	if fiveH.Exists && fiveH.Remaining >= 0 && fiveH.Remaining*100 <= fiveHourPct {
		until := fiveH.ResetTime
		if until.IsZero() || !until.After(now) {
			until = now.Add(5 * time.Hour)
		}
		return true, until, true
	}
	return false, time.Time{}, true
}

// credentialQuotaFractionForFamily returns the live 5h remaining fraction
// (0..1) of one credential for a model family, or
// antigravityQuotaUnknownFraction when the credential has no own cache row for
// that family so the caller can fall back to the project aggregate. A row that
// exists but cannot prove quota for the family reports 0: the credential is held
// out by the breaker, and the soft weight must agree with that instead of
// borrowing a healthy fraction from a project aggregate that cannot see this
// credential's own state.
func credentialQuotaFractionForFamily(authID, family string) float64 {
	item, ok := loadQuotaCacheItem(antigravityQuotaCredentialCacheKey(authID, ""))
	if !ok {
		return antigravityQuotaUnknownFraction
	}
	if !quotaCredentialRowProvesFamily(item, family) {
		return 0
	}
	fiveH, _, have := quotaWindowsForFamily(item.entry, family)
	if !have || !fiveH.Exists {
		return antigravityQuotaUnknownFraction
	}
	return fiveH.Remaining
}

// registerQuotaPublicRoutes adds the open (non-management) quota dashboard
// routes. These are intentionally outside the /v0/management secret-key gate so
// they can be exposed through the public Cloudflare tunnel.
func (s *Server) registerQuotaPublicRoutes() {
	if s == nil || s.engine == nil {
		return
	}
	// Expose the per-family 5h quota reset time to the Antigravity executor so a
	// credential ban lifts exactly when the upstream quota window refills.
	helps.QuotaResetTimeLookup = quotaResetTimeForProjectFamily
	// Expose the per-family 5h/weekly quota exhaustion state so the executor can
	// confirm a "Resource has been exhausted" 429 against the real upstream
	// quota before banning a credential.
	helps.QuotaStateForFamily = quotaStateForProjectFamily
	// The same confirmation, but resolved against the credential that actually
	// served the request: hundreds of credentials share one upstream project, so
	// the project row is an aggregate that can hide a drained credential behind a
	// healthy sibling and leave the 429 unconfirmed. The credential key is the
	// auth file name, which is what the collector writes.
	helps.QuotaStateForCredentialFamily = quotaStateForCredentialLocalFamily
	// Expose the per-credential breaker state to the Antigravity executor so it
	// can refuse requests proactively (before hitting upstream) when a
	// credential's 5h/weekly remaining quota is at/below its threshold.
	helps.AntigravityBreakerState = func(projectID, family string) (bool, time.Time, bool) {
		return s.credentialBreakerTrippedForProjectFamily(projectID, family)
	}
	// Expose the same breaker state to the credential scheduler so tripped
	// credentials are excluded from the rotation pool before selection.
	cliproxyauth.AntigravityBreakerStateForProject = func(projectID, family string) (bool, time.Time) {
		tripped, until, _ := s.credentialBreakerTrippedForProjectFamily(projectID, family)
		return tripped, until
	}
	// Expose the credential-keyed breaker state to the credential scheduler.
	// It is authoritative over the project aggregate: hundreds of credentials
	// can share one project id, so a project-keyed state is an aggregate that a
	// healthy sibling can keep looking healthy while one credential's Claude
	// quota is already drained. The auth ID of a file-backed credential is its
	// auth file name, which is exactly the cache row key built by
	// antigravityQuotaCredentialCacheKey.
	cliproxyauth.AntigravityBreakerStateForAuth = func(authID, family string) (bool, time.Time) {
		tripped, until, _ := s.credentialBreakerTrippedForFamily(authID, family)
		return tripped, until
	}
	// Expose the executor's reactive quota-ban state to the credential scheduler
	// so a credential whose upstream 5h quota for a family was exhausted is
	// excluded before selection instead of being re-picked and 429ing (which
	// burned attempts and inflated the dashboard failure counter).
	cliproxyauth.AntigravityQuotaBanStateForAuth = executor.AntigravityQuotaBanStateForAuth
	// Expose the live per-family 5h remaining fraction to the scheduler so load
	// balancing skews traffic toward the credential with more quota. The hook
	// takes a project id and reads only the quota cache: the scheduler invokes it
	// while holding its own lock, so it must never re-enter the auth manager
	// (that deadlocks on the manager RWMutex).
	cliproxyauth.AntigravityQuotaFractionForProject = func(projectID, family string) float64 {
		return quotaFractionForProjectFamily(projectID, family)
	}
	// Expose the credential-keyed live fraction so load balancing skews traffic
	// away from the specific drained credential instead of away from its whole
	// project. It reports antigravityQuotaUnknownFraction when the credential has
	// no own cache row for the family, which makes the scheduler fall back to the
	// project aggregate (or to the static weight when nobody knows).
	cliproxyauth.AntigravityQuotaFractionForAuth = func(authID, family string) float64 {
		return credentialQuotaFractionForFamily(authID, family)
	}
	// Restore the persisted quota snapshot so the dashboard and quota hooks
	// have data immediately after a restart instead of re-probing every
	// credential upstream, then populate eagerly and keep refreshing on a
	// timer. The dashboard itself only ever reads the cache (see
	// handleQuotaAntigravity), so opening it never triggers upstream probes.
	loadQuotaCache(s.quotaCachePath())
	go s.collectAntigravityQuota(false)
	s.engine.GET("/quota", s.serveQuotaPage)
	s.engine.GET("/api/quota/antigravity", s.handleQuotaAntigravity)
	s.engine.GET("/api/quota/status", s.handleQuotaStatus)
	// The dashboard's primary panel: how much of the Antigravity pool the
	// upstream has killed, next to the queue pool it shares the page with.
	s.engine.GET("/api/quota/killrate", s.handleQuotaKillRate)

	go func() {
		ticker := time.NewTicker(15 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			entries := s.collectAntigravityQuota(false)
			if minFrac, ok := computeAvgFiveHourFraction(entries); ok {
				upstreamQuotaGuard.update(minFrac, len(entries))
			}
		}
	}()
}

func (s *Server) serveQuotaPage(c *gin.Context) {
	htmlPath := filepath.Join(filepath.Dir(s.configFilePath), "quota.html")
	data, err := os.ReadFile(htmlPath)
	if err != nil {
		c.Data(http.StatusNotFound, "text/html; charset=utf-8", []byte("quota.html not found"))
		return
	}
	c.Data(http.StatusOK, "text/html; charset=utf-8", data)
}

func (s *Server) handleQuotaAntigravity(c *gin.Context) {
	force := c.Query("force") == "1"
	if !force {
		// Default path: serve the cached snapshot without touching upstream.
		// The background collector refreshes the cache on a timer, so opening
		// the dashboard never triggers a full re-probe of every credential.
		entries := s.quotaCachedEntries()
		tripped, minFrac, have := upstreamQuotaGuard.snapshot()
		c.JSON(http.StatusOK, gin.H{
			"generated_at":       time.Now().Format(time.RFC3339),
			"breaker_tripped":    tripped,
			"remaining_fraction": minFrac,
			"breaker_have":       have,
			"breaker_threshold":  quotaBreakerThresholdFor(len(entries)),
			"entries":            entries,
		})
		return
	}
	// When force-async is enabled, a forced refresh is kicked to a background
	// goroutine and the handler returns the current cached entries immediately.
	// Synchronously probing every credential on a large pool can stall the HTTP
	// request for minutes and burst the upstream RPX limit, which the pacing in
	// collectAntigravityQuota now prevents.
	if enabled, _, _, forceAsync := config.EffectiveQuotaProbe(s.cfg.QuotaProbe); enabled && forceAsync {
		go s.collectAntigravityQuota(true)
		c.JSON(http.StatusOK, gin.H{
			"generated_at":      time.Now().Format(time.RFC3339),
			"async_refresh":     true,
			"breaker_tripped":   s.quotaBreakerTripped(),
			"breaker_threshold": quotaBreakerThresholdFor(0),
			"entries":           s.quotaCachedEntries(),
		})
		return
	}
	entries := s.collectAntigravityQuota(true)
	tripped, minFrac, have := upstreamQuotaGuard.snapshot()
	c.JSON(http.StatusOK, gin.H{
		"generated_at":       time.Now().Format(time.RFC3339),
		"breaker_tripped":    tripped,
		"remaining_fraction": minFrac,
		"breaker_have":       have,
		"breaker_threshold":  quotaBreakerThresholdFor(len(entries)),
		"entries":            entries,
	})
}

// quotaBreakerTripped returns whether the upstream quota guard is currently
// tripped (used by the async refresh response).
func (s *Server) quotaBreakerTripped() bool {
	t, _, _ := upstreamQuotaGuard.snapshot()
	return t
}

// quotaCachedEntries builds the quota dashboard rows from the cache alone,
// without probing upstream. Used by the async refresh path so the UI can render
// immediately while the background collector refreshes in the background.
func (s *Server) quotaCachedEntries() []antigravityQuotaEntry {
	auths := s.listAntigravityAuthFiles()
	out := make([]antigravityQuotaEntry, 0, len(auths))
	for _, a := range auths {
		// Each credential has its own row, fed by its own cache entry. Before the
		// per-credential split every file of a shared project rendered the same
		// project-keyed entry.
		item, ok := loadQuotaCacheItem(antigravityQuotaCredentialCacheKey(a.Name, a.Email))
		if !ok {
			// Fall back to the project aggregate so a dashboard opened right
			// after a restart still shows the last known project quota while the
			// per-credential rows are being refreshed.
			item, ok = loadQuotaCacheItem(a.ProjectID)
		}
		var entry antigravityQuotaEntry
		if ok {
			entry = item.entry
		} else {
			entry = antigravityQuotaEntry{Status: "unknown", UpdatedAt: time.Now().Format(time.RFC3339)}
		}
		if a.Email != "" {
			entry.Email = a.Email
		}
		if a.ProjectID != "" {
			entry.ProjectID = a.ProjectID
		}
		out = append(out, entry)
	}
	return out
}

// aggregateProjectQuotaEntry folds the per-credential entries of one upstream
// project into the single project-level view the breaker and quota hooks ask
// for. A project counts as readable when at least one of its credentials is
// readable, and each family/bucket keeps the highest remaining fraction seen on
// the project: one drained account must never make its healthy siblings look
// drained.
func aggregateProjectQuotaEntry(projectID string, members []antigravityQuotaEntry) antigravityQuotaEntry {
	agg := antigravityQuotaEntry{
		ProjectID: projectID,
		Status:    "unknown",
		UpdatedAt: time.Now().Format(time.RFC3339),
	}
	type bucketKey struct {
		group  string
		bucket string
	}
	type groupState struct {
		description string
		order       []bucketKey
	}
	groups := map[string]*groupState{}
	groupOrder := make([]string, 0, 2)
	buckets := map[bucketKey]quotaBucket{}
	for _, member := range members {
		if member.Status != "ok" {
			// Keep the failure visible while no sibling has a readable quota.
			if agg.Status == "unknown" && member.Status != "" {
				agg.Status = member.Status
				agg.HTTPCode = member.HTTPCode
				agg.Message = member.Message
			}
			continue
		}
		if agg.Status != "ok" {
			agg.Status = "ok"
			agg.HTTPCode = member.HTTPCode
			agg.Message = ""
		}
		for _, group := range member.Groups {
			name := strings.TrimSpace(group.DisplayName)
			if name == "" {
				continue
			}
			state := groups[name]
			if state == nil {
				state = &groupState{description: group.Description}
				groups[name] = state
				groupOrder = append(groupOrder, name)
			}
			for _, bucket := range group.Buckets {
				id := strings.TrimSpace(bucket.BucketID)
				if id == "" {
					id = bucket.Window
				}
				key := bucketKey{group: name, bucket: id}
				best, seen := buckets[key]
				if !seen {
					buckets[key] = bucket
					state.order = append(state.order, key)
					continue
				}
				if bucket.Fraction > best.Fraction {
					// Best case wins, and the reset time travels with the bucket
					// that owns the highest remaining fraction.
					buckets[key] = bucket
				}
			}
		}
	}
	agg.Groups = make([]quotaGroup, 0, len(groupOrder))
	for _, name := range groupOrder {
		state := groups[name]
		group := quotaGroup{DisplayName: name, Description: state.description}
		for _, key := range state.order {
			if bucket, ok := buckets[key]; ok {
				group.Buckets = append(group.Buckets, bucket)
			}
		}
		if len(group.Buckets) == 0 {
			continue
		}
		agg.Groups = append(agg.Groups, group)
	}
	return agg
}

func (s *Server) collectAntigravityQuota(force bool) []antigravityQuotaEntry {
	auths := s.listAntigravityAuthFiles()
	// Resolve the live quota-probe policy once per collection.
	probeEnabled, qps, directRatio, _ := config.EffectiveQuotaProbe(s.cfg.QuotaProbe)
	if probeEnabled {
		globalQuotaProbeLimiter.mu.Lock()
		if globalQuotaProbeLimiter.qps != qps {
			globalQuotaProbeLimiter.qps = qps
			globalQuotaProbeLimiter.burst = qps
			if globalQuotaProbeLimiter.tokens > globalQuotaProbeLimiter.burst {
				globalQuotaProbeLimiter.tokens = globalQuotaProbeLimiter.burst
			}
		}
		globalQuotaProbeLimiter.mu.Unlock()
	}
	out := make([]antigravityQuotaEntry, 0, len(auths))
	byProject := make(map[string][]antigravityQuotaEntry, len(auths))
	for _, a := range auths {
		// Key and de-duplicate per credential, never per project: hundreds of
		// auth files share one upstream project, and keying them together meant
		// whichever file the glob returned first answered for all of them (a dead
		// one poisoned the whole project).
		key := antigravityQuotaCredentialCacheKey(a.Name, a.Email)
		var entry antigravityQuotaEntry
		if !force {
			if item, ok := loadQuotaCacheItem(key); ok && time.Since(item.ts) < quotaCacheTTL {
				entry = item.entry
			}
		}
		if entry.Status == "" {
			if probeEnabled {
				// Pace every probe against the shared token bucket so the whole
				// batch is spread out instead of burst-firing at one egress.
				waitCtx, cancelWait := context.WithTimeout(context.Background(), 30*time.Second)
				errWait := globalQuotaProbeLimiter.wait(waitCtx)
				cancelWait()
				if errWait != nil {
					entry = antigravityQuotaEntry{
						Email:     a.Email,
						ProjectID: a.ProjectID,
						Status:    "error",
						HTTPCode:  0,
						Message:   "quota probe rate limit wait timeout: " + errWait.Error(),
						UpdatedAt: time.Now().Format(time.RFC3339),
					}
					if key != "" {
						antigravityQuotaCache.Store(key, quotaCacheItem{entry: entry, ts: time.Now()})
					}
					out = append(out, entry)
					if pid := strings.TrimSpace(a.ProjectID); pid != "" {
						byProject[pid] = append(byProject[pid], entry)
					}
					continue
				}
			}
			// Split probes deterministically across the direct IP and the
			// configured proxy pool so a single egress does not carry the whole
			// RPX pressure.
			useDirect := quotaEmailDirectSplit(a.Email, directRatio)
			entry = s.fetchAntigravityQuota(a, useDirect)
			if key != "" {
				antigravityQuotaCache.Store(key, quotaCacheItem{entry: entry, ts: time.Now()})
			}
		}
		// Every output row carries the credential file's own identity.
		if a.Email != "" {
			entry.Email = a.Email
		}
		if a.ProjectID != "" {
			entry.ProjectID = a.ProjectID
		}
		out = append(out, entry)
		if pid := strings.TrimSpace(a.ProjectID); pid != "" {
			byProject[pid] = append(byProject[pid], entry)
		}
	}
	// Keep the project-level view the breaker and quota hooks ask for, derived
	// from the per-credential probes above.
	for projectID, members := range byProject {
		antigravityQuotaCache.Store(projectID, quotaCacheItem{
			entry: aggregateProjectQuotaEntry(projectID, members),
			ts:    time.Now(),
		})
	}
	if minFrac, ok := computeAvgFiveHourFraction(out); ok {
		upstreamQuotaGuard.update(minFrac, len(auths))
	}
	// Persist the refreshed snapshot so a restart can serve the last known
	// quota immediately instead of re-probing every credential upstream.
	if err := persistQuotaCache(s.quotaCachePath()); err != nil {
		log.Debugf("quota: persist cache: %v", err)
	}
	return out
}

func (s *Server) listAntigravityAuthFiles() []antigravityAuthFile {
	if s.cfg == nil {
		return nil
	}
	dir := s.cfg.AuthDir
	if strings.HasPrefix(dir, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, strings.TrimPrefix(dir, "~"))
		}
	}
	dir = filepath.Clean(dir)
	matches, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil
	}
	out := make([]antigravityAuthFile, 0)
	for _, path := range matches {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var af antigravityAuthFile
		if err := json.Unmarshal(raw, &af); err != nil {
			continue
		}
		if strings.EqualFold(af.Type, "antigravity") && af.ProjectID != "" && !af.Disabled {
			// The basename is the credential's identity: project ids are shared
			// by many auth files and cannot tell two credentials apart.
			af.Name = filepath.Base(path)
			out = append(out, af)
		}
	}
	return out
}

func (s *Server) fetchAntigravityQuota(af antigravityAuthFile, useDirect bool) antigravityQuotaEntry {
	entry := antigravityQuotaEntry{
		Email:     af.Email,
		ProjectID: af.ProjectID,
		Status:    "unknown",
		UpdatedAt: time.Now().Format(time.RFC3339),
	}
	token := strings.TrimSpace(af.AccessToken)
	status, body, err := s.callRetrieveUserQuotaSummary(af.ProjectID, token, useDirect)
	entry.HTTPCode = status
	if err != nil {
		entry.Status = "error"
		entry.Message = err.Error()
		return entry
	}
	if status == http.StatusUnauthorized {
		newTok, rerr := refreshAntigravityToken(af.RefreshToken, af.ClientID, af.ClientSecret)
		if rerr != nil {
			entry.Status = "error"
			entry.Message = "token refresh failed: " + rerr.Error()
			return entry
		}
		status, body, err = s.callRetrieveUserQuotaSummary(af.ProjectID, newTok, useDirect)
		entry.HTTPCode = status
		if err != nil {
			entry.Status = "error"
			entry.Message = err.Error()
			return entry
		}
	}
	switch status {
	case http.StatusOK:
		entry.Status = "ok"
		entry.Groups = parseQuotaGroups(body)
		_ = os.WriteFile(filepath.Join(filepath.Dir(s.configFilePath), "quota_last_ok.json"), body, 0o644)
	case http.StatusTooManyRequests:
		entry.Status = "exhausted"
		entry.Message = "RESOURCE_EXHAUSTED / rate limited"
	default:
		entry.Status = "error"
		entry.Message = fmt.Sprintf("unexpected status %d", status)
	}
	return entry
}

func (s *Server) callRetrieveUserQuotaSummary(projectID, token string, useDirect bool) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// With quota-probe egress splitting enabled, a subset of credentials probe
	// over the direct IP (bypassing the global proxy) so a single proxy pool
	// egress does not carry the whole RPX pressure. Without the feature the
	// legacy behaviour is kept: every probe goes through the configured proxy.
	client := helps.NewProxyAwareHTTPClient(ctx, s.cfg, nil, 20*time.Second)
	if useDirect {
		directTransport := proxyutil.NewDirectTransport()
		if directTransport != nil {
			client.Transport = directTransport
		}
	}
	body := []byte(fmt.Sprintf(`{"project":%q}`, projectID))
	url := quotaAntigravityBaseURL + "/v1internal:retrieveUserQuotaSummary"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", misc.AntigravityAidevUserAgent())
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := readAllLimited(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, respBody, nil
}

func refreshAntigravityToken(refreshToken, clientID, clientSecret string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if clientID == "" || clientSecret == "" {
		// Fall back to the proxy's own Antigravity OAuth client for credentials
		// that were issued by it (no embedded client metadata).
		clientID = quotaAntigravityClientID
		clientSecret = quotaAntigravityClientSecret
	}
	form := "client_id=" + clientID +
		"&client_secret=" + clientSecret +
		"&refresh_token=" + refreshToken +
		"&grant_type=refresh_token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token",
		bytes.NewReader([]byte(form)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := readAllLimited(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("refresh status %d", resp.StatusCode)
	}
	return gjson.GetBytes(b, "access_token").String(), nil
}

// parseQuotaGroups extracts the group/bucket structure from the
// retrieveUserQuotaSummary response. Each group contains weekly and 5h buckets
// expressed as a remaining fraction (0..1) plus a reset time.
func parseQuotaGroups(body []byte) []quotaGroup {
	if !gjson.ValidBytes(body) {
		return nil
	}
	var parsed struct {
		Groups []struct {
			DisplayName string `json:"displayName"`
			Description string `json:"description"`
			Buckets     []struct {
				BucketID    string  `json:"bucketId"`
				DisplayName string  `json:"displayName"`
				Window      string  `json:"window"`
				ResetTime   string  `json:"resetTime"`
				Fraction    float64 `json:"remainingFraction"`
				Description string  `json:"description"`
			} `json:"buckets"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		log.Debugf("quota: failed to parse groups: %v", err)
		return nil
	}
	out := make([]quotaGroup, 0, len(parsed.Groups))
	for _, g := range parsed.Groups {
		grp := quotaGroup{DisplayName: g.DisplayName, Description: g.Description}
		for _, b := range g.Buckets {
			grp.Buckets = append(grp.Buckets, quotaBucket{
				BucketID:    b.BucketID,
				DisplayName: b.DisplayName,
				Window:      b.Window,
				ResetTime:   b.ResetTime,
				Fraction:    b.Fraction,
				Description: b.Description,
			})
		}
		out = append(out, grp)
	}
	return out
}

func readAllLimited(r interface{ Read([]byte) (int, error) }) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(4096)
	_, err := buf.ReadFrom(r)
	return buf.Bytes(), err
}

// quotaResetTimeForProjectFamily returns the 5-hour quota reset time for a
// specific model family of the project identified by projectID. gemini maps to
// the "Gemini Models" group's 5h bucket; claude/other map to the "Claude and
// GPT models" group's 5h bucket. The reset time comes straight from the
// upstream retrieveUserQuotaSummary response, aggregated over the project's
// credentials, so it reflects the real moment the quota window refills.
func quotaResetTimeForProjectFamily(projectID, family string) (time.Time, bool) {
	entry, ok := loadQuotaCacheItem(projectID)
	if !ok {
		return time.Time{}, false
	}
	wantGemini := family == "gemini"
	for _, g := range entry.entry.Groups {
		isGemini := strings.Contains(strings.ToLower(g.DisplayName), "gemini")
		if wantGemini != isGemini {
			continue
		}
		for _, b := range g.Buckets {
			if b.Window != "5h" || b.ResetTime == "" {
				continue
			}
			if t, err := time.Parse(time.RFC3339, b.ResetTime); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

// quotaWindowsForFamily splits one cached quota entry into the 5h and weekly
// windows of a model family. gemini maps to the "Gemini Models" group;
// claude/other map to the "Claude and GPT models" group. Each window reports
// whether its upstream remaining fraction has hit zero and the refill time.
func quotaWindowsForFamily(entry antigravityQuotaEntry, family string) (fiveH, weekly helps.AntigravityQuotaWindow, have bool) {
	wantGemini := family == "gemini"
	for _, g := range entry.Groups {
		isGemini := strings.Contains(strings.ToLower(g.DisplayName), "gemini")
		if wantGemini != isGemini {
			continue
		}
		have = true
		for _, b := range g.Buckets {
			win := helps.AntigravityQuotaWindow{Exists: true, Remaining: b.Fraction}
			if t, err := time.Parse(time.RFC3339, b.ResetTime); err == nil {
				win.ResetTime = t
			}
			switch b.Window {
			case "5h":
				win.Exhausted = b.Fraction <= 0
				fiveH = win
			case "weekly":
				win.Exhausted = b.Fraction <= 0
				weekly = win
			}
		}
		break
	}
	return
}

// quotaStateForProjectFamily resolves the 5h and weekly quota windows for a
// specific model family of the project identified by projectID, reading the
// project aggregate the collector derives from every credential of that
// project. It lets the executor confirm a "Resource has been exhausted" 429
// against the real upstream quota before banning.
func quotaStateForProjectFamily(projectID, family string) (fiveH, weekly helps.AntigravityQuotaWindow, have bool) {
	item, ok := loadQuotaCacheItem(projectID)
	if !ok {
		return
	}
	return quotaWindowsForFamily(item.entry, family)
}

// quotaStateForCredentialFamily is the per-credential counterpart of
// quotaStateForProjectFamily: it reads one credential's own cache entry (keyed
// by antigravityQuotaCredentialCacheKey) instead of the project aggregate, so
// credentials sharing one upstream project are observed separately.
func quotaStateForCredentialFamily(credentialKey, family string) (fiveH, weekly helps.AntigravityQuotaWindow, have bool) {
	item, ok := loadQuotaCacheItem(credentialKey)
	if !ok {
		return
	}
	return quotaWindowsForFamily(item.entry, family)
}

// quotaStateForCredentialLocalFamily resolves the quota windows of one local
// credential for a model family. The credential identity is its auth file name
// (auth.ID for file-backed credentials), which is the per-credential cache key
// the collector writes, so no auth-manager lookup is needed on the scheduler
// path. Unknown credentials report have=false and are treated as unconstrained.
func quotaStateForCredentialLocalFamily(authID, family string) (fiveH, weekly helps.AntigravityQuotaWindow, have bool) {
	return quotaStateForCredentialFamily(antigravityQuotaCredentialCacheKey(authID, ""), family)
}

// quotaFractionForProjectFamily returns the live 5h remaining fraction (0..1)
// for a project's model family, taken from the cached upstream
// retrieveUserQuotaSummary response. It returns 0 when the project or family is
// unknown (the scheduler treats 0 as "deprioritize but keep eligible").
func quotaFractionForProjectFamily(projectID, family string) float64 {
	item, ok := loadQuotaCacheItem(projectID)
	if !ok {
		return 0
	}
	fiveH, _, have := quotaWindowsForFamily(item.entry, family)
	if !have || !fiveH.Exists {
		return 0
	}
	return fiveH.Remaining
}
