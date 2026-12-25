package api

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

// Cache refund ("缓存返还"): when a Claude call's prompt hits the upstream prompt
// cache, part of what the user paid is given back as daily quota units.
//
// The rule is settled per Discord account, per Claude model, per half-hour
// bucket of wall clock:
//
//	refund = round( sum over the bucket's calls of (cache_read/input) * weight * 0.8 )
//
// Rounding happens PER MODEL, then the models are added up — never on the
// bucket total. The refund reduces the account's used counter for the Claude
// family (see effectiveUsed), exactly like a game-wager adjustment, so the
// portal's remaining count moves with it. Only the Claude family refunds: the
// Gemini backend does not prefix-cache (its budgets were raised separately).
//
// A bucket is settled as soon as its half-hour closes, so the refund is
// claimed at the first observation or read after the boundary and can never
// change afterwards. Buckets and the day's totals are persisted so a restart
// keeps the part of the day that has already been settled.
const (
	// cacheRefundFactor is the share of a cache hit handed back to the user.
	cacheRefundFactor = 0.8

	// cacheRefundBucket is the accumulation window. Buckets are aligned to the
	// wall clock (they start at :00 and :30 past every hour), which is exact
	// because 1800 seconds divides the Unix epoch evenly.
	cacheRefundBucket = 30 * time.Minute
)

// cacheRefundFlushInterval is how often dirty buckets are written to disk. A
// crash may lose at most one interval of accumulated hits. It is a var (not a
// const) so the test binary can park the persist loop — production never
// changes it.
var cacheRefundFlushInterval = 30 * time.Second

// cacheRefundFileEnv optionally overrides where the cache-refund ledger is
// persisted. Defaults to <log dir>/cache-refund.json.
const cacheRefundFileEnv = "CPA_CACHE_REFUND_FILE"

// cacheRefundBucket is the accumulation window expressed in seconds.
const cacheRefundBucketSeconds = int64(cacheRefundBucket / time.Second)

// cacheRefundBucketStart returns the wall-clock start of the bucket that
// contains t (in Unix seconds, aligned to 30-minute boundaries).
func cacheRefundBucketStart(t time.Time) int64 {
	unix := t.Unix()
	if unix < 0 {
		// Before the epoch the integer division would round towards zero and
		// break alignment; no live request can land there, but keep it exact.
		return ((unix - cacheRefundBucketSeconds + 1) / cacheRefundBucketSeconds) * cacheRefundBucketSeconds
	}
	return (unix / cacheRefundBucketSeconds) * cacheRefundBucketSeconds
}

// cacheRefundBucketKey identifies one user+model bucket: the window it belongs
// to plus the account and the model, which is the dimension the rule rounds on.
type cacheRefundBucketKey struct {
	Bucket int64
	UserID string
	Model  string
}

// cacheRefundAccum accumulates one window's contribution for one user+model:
// the sum of every call's cache-hit ratio (cache_read/input) plus a call count,
// so a bucket whose calls all missed the cache is distinguishable from one that
// never saw traffic.
type cacheRefundAccum struct {
	HitSum float64 `json:"hit_sum"`
	Calls  int64   `json:"calls"`
}

// cacheRefundJSONKey is the persisted key: "<bucket>|<userID>|<model>".
func cacheRefundJSONKey(bucket int64, userID, model string) string {
	return strconv.FormatInt(bucket, 10) + "|" + userID + "|" + model
}

// parseCacheRefundJSONKey splits a persisted bucket key back into its parts.
// The model may itself contain "|", so only the first two separators are cut.
func parseCacheRefundJSONKey(k string) (bucket int64, userID, model string, ok bool) {
	head, rest, ok := strings.Cut(k, "|")
	if !ok {
		return 0, "", "", false
	}
	userID, model, ok = strings.Cut(rest, "|")
	if !ok || userID == "" || model == "" {
		return 0, "", "", false
	}
	n, err := strconv.ParseInt(head, 10, 64)
	if err != nil {
		return 0, "", "", false
	}
	return n, userID, model, true
}

// cacheRefundDay holds one Beijing day of settled refund totals, keyed by the
// account's Discord user id. Only the Claude family refunds, so the day needs
// no family dimension.
type cacheRefundDay struct {
	// Refunds is the already-settled refund total per Discord account.
	Refunds map[string]int64 `json:"refunds"`
}

// cacheRefundStoreFile is the on-disk shape of the ledger.
type cacheRefundStoreFile struct {
	Days    map[string]*cacheRefundDay   `json:"days"`
	Buckets map[string]*cacheRefundAccum `json:"buckets"`
}

// cacheRefundStore accumulates prompt-cache hits and settles them into daily
// refund units. It is the exact analogue of gameWagerStore: a mutex, a JSON
// file resolved next to the other ledgers, a periodic flusher, and a day-keyed
// per-user total that effectiveUsed folds into the used counter.
type cacheRefundStore struct {
	mu      sync.Mutex
	path    string
	pathSet bool
	loaded  bool

	// enabled is the runtime switch. It is seeded from the config key
	// account-daily-quota.cache-refund-enabled at startup and updated in place
	// by the management endpoint, so flipping it needs no restart.
	enabled bool

	days    map[string]*cacheRefundDay
	buckets map[cacheRefundBucketKey]*cacheRefundAccum

	dirty   bool
	flushed bool
}

// cacheRefund is the process-wide ledger.
var cacheRefund = &cacheRefundStore{}

// cacheRefundClock is the store's time source. It exists so tests can pin the
// current bucket; production always uses the wall clock.
var cacheRefundClock = time.Now

// cacheRefundConfigOnce guards the one-time capture of the root config, so the
// usage plugin (registered by the process, long after startup) can locate the
// ledger file the same way accountQuotaStore does.
var (
	cacheRefundConfigOnce sync.Once
	cacheRefundConfig     *config.Config
)

// cacheRefundConfigRoot returns the config captured at install time (nil before
// installCacheRefundHook has run).
func cacheRefundConfigRoot() *config.Config { return cacheRefundConfig }

// resolvePathLocked returns the persistence file path, honouring
// CPA_CACHE_REFUND_FILE and falling back to <log dir>/cache-refund.json.
// Callers must hold st.mu.
func (st *cacheRefundStore) resolvePathLocked(cfg *config.Config) string {
	if st.pathSet {
		return st.path
	}
	st.pathSet = true
	if p := strings.TrimSpace(os.Getenv(cacheRefundFileEnv)); p != "" {
		st.path = p
	} else {
		st.path = filepath.Join(logging.ResolveLogDirectory(cfg), "cache-refund.json")
	}
	return st.path
}

// applyConfigEnabled sets the runtime switch from the config default. Called
// once at startup, before any request can be observed.
func (st *cacheRefundStore) applyConfigEnabled(cfg *config.Config) {
	enabled := false
	if cfg != nil {
		enabled = cfg.AccountDailyQuota.CacheRefundEnabled
	}
	st.mu.Lock()
	st.enabled = enabled
	st.mu.Unlock()
}

// setEnabled flips the switch at runtime and persists the ledger so a restart
// (which re-reads the config) reports the same state.
func (st *cacheRefundStore) setEnabled(cfg *config.Config, enabled bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.days == nil {
		st.loadLocked(cfg)
	}
	st.enabled = enabled
	st.dirty = true
	st.ensureFlusherLocked(cfg)
}

// isEnabled reports the current runtime switch.
func (st *cacheRefundStore) isEnabled() bool {
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.enabled
}

// loadLocked reads persisted buckets and day totals. Entries from any day but
// today are dropped: a new day starts empty.
func (st *cacheRefundStore) loadLocked(cfg *config.Config) {
	if st.loaded {
		return
	}
	st.loaded = true
	if st.days == nil {
		st.days = map[string]*cacheRefundDay{}
	}
	if st.buckets == nil {
		st.buckets = map[cacheRefundBucketKey]*cacheRefundAccum{}
	}
	path := st.resolvePathLocked(cfg)
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return // first run or missing file
	}
	var f cacheRefundStoreFile
	if err := json.Unmarshal(raw, &f); err != nil {
		log.Warnf("cache refund: ignoring unreadable ledger %s: %v", path, err)
		return
	}
	today := quotaDayKey(cacheRefundClock())
	for date, day := range f.Days {
		if date != today || day == nil {
			continue
		}
		if day.Refunds == nil {
			day.Refunds = map[string]int64{}
		}
		st.days[date] = day
	}
	for k, acc := range f.Buckets {
		if acc == nil || acc.Calls <= 0 {
			continue
		}
		bucket, userID, model, ok := parseCacheRefundJSONKey(k)
		if !ok {
			continue
		}
		if quotaDayKey(time.Unix(bucket, 0)) != today {
			continue
		}
		st.buckets[cacheRefundBucketKey{Bucket: bucket, UserID: userID, Model: model}] = acc
	}
}

// dayLocked returns (creating on demand) today's refund totals. Callers must
// hold st.mu.
func (st *cacheRefundStore) dayLocked() *cacheRefundDay {
	if st.days == nil {
		st.days = map[string]*cacheRefundDay{}
	}
	today := quotaDayKey(cacheRefundClock())
	day := st.days[today]
	if day == nil {
		day = &cacheRefundDay{Refunds: map[string]int64{}}
		st.days[today] = day
	}
	if day.Refunds == nil {
		day.Refunds = map[string]int64{}
	}
	return day
}

// bucketAccumLocked returns the accumulator of one user+model bucket, creating
// it on demand. Callers must hold st.mu.
func (st *cacheRefundStore) bucketAccumLocked(bucket int64, userID, model string) *cacheRefundAccum {
	if st.buckets == nil {
		st.buckets = map[cacheRefundBucketKey]*cacheRefundAccum{}
	}
	key := cacheRefundBucketKey{Bucket: bucket, UserID: userID, Model: model}
	acc := st.buckets[key]
	if acc == nil {
		acc = &cacheRefundAccum{}
		st.buckets[key] = acc
	}
	return acc
}

// settleAccum converts one closed bucket's accumulator into units: the
// cache-hit ratios are summed, scaled by the model's quota weight and the
// refund factor, and rounded. Callers must hold st.mu.
func settleAccum(acc *cacheRefundAccum, model string) int64 {
	if acc == nil || acc.Calls <= 0 || acc.HitSum <= 0 {
		return 0
	}
	units := acc.HitSum * float64(requestModelWeight(model)) * cacheRefundFactor
	if units <= 0 {
		return 0
	}
	return int64(math.Round(units))
}

// settleBeforeLocked claims every bucket whose window ended at or before
// `before` (a bucket start), adding each user+model's rounded refund to the
// day total. Rounding per model, then adding, is the specified rule. Callers
// must hold st.mu.
func (st *cacheRefundStore) settleBeforeLocked(before int64) {
	if len(st.buckets) == 0 {
		return
	}
	var day *cacheRefundDay
	for key, acc := range st.buckets {
		// A bucket is still open while the clock is inside it: it settles at
		// the first observation (or read) that lands at or after its end.
		if key.Bucket+cacheRefundBucketSeconds > before {
			continue
		}
		if units := settleAccum(acc, key.Model); units > 0 {
			if day == nil {
				day = st.dayLocked()
			}
			day.Refunds[key.UserID] += units
		}
		delete(st.buckets, key)
	}
	if day != nil {
		st.dirty = true
	}
}

// reapLocked drops buckets of past days (a day boundary crossed while the
// process was idle) so the ledger cannot grow across days. Callers must hold
// st.mu.
func (st *cacheRefundStore) reapLocked() {
	if len(st.buckets) == 0 {
		return
	}
	today := quotaDayKey(cacheRefundClock())
	for key := range st.buckets {
		if quotaDayKey(time.Unix(key.Bucket, 0)) == today {
			continue
		}
		// Claim nothing for a stale day: a new day starts empty.
		delete(st.buckets, key)
		st.dirty = true
	}
	for date := range st.days {
		if date != today {
			delete(st.days, date)
			st.dirty = true
		}
	}
}

// refundUnitsLocked returns the day's settled refund total for one account,
// claiming any bucket that has already closed. Callers must hold st.mu.
func (st *cacheRefundStore) refundUnitsLocked(userID string) int64 {
	st.settleBeforeLocked(cacheRefundBucketStart(cacheRefundClock()))
	if st.days == nil {
		return 0
	}
	day := st.days[quotaDayKey(cacheRefundClock())]
	if day == nil {
		return 0
	}
	return day.Refunds[userID]
}

// refundUnits returns how many units today's cache hits have already returned
// to one account. It is what effectiveUsed subtracts for the Claude family.
func (st *cacheRefundStore) refundUnits(cfg *config.Config, userID string) int64 {
	userID = strings.TrimSpace(userID)
	if st == nil || userID == "" || !st.isEnabled() {
		return 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked(cfg)
	}
	return st.refundUnitsLocked(userID)
}

// refundedToday returns every account's settled refund total for today, for the
// management endpoint. Accounts with nothing refunded are omitted.
func (st *cacheRefundStore) refundedToday(cfg *config.Config) map[string]int64 {
	out := map[string]int64{}
	if st == nil {
		return out
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked(cfg)
	}
	st.settleBeforeLocked(cacheRefundBucketStart(cacheRefundClock()))
	if st.days == nil {
		return out
	}
	day := st.days[quotaDayKey(cacheRefundClock())]
	if day == nil {
		return out
	}
	for userID, units := range day.Refunds {
		if units > 0 {
			out[userID] = units
		}
	}
	return out
}

// observe folds one usage record into the ledger. It runs on the usage
// dispatcher goroutine, so it does O(1) map work under a short lock and never
// touches the request path.
func (st *cacheRefundStore) observe(cfg *config.Config, record coreusage.Record) {
	if st == nil || !st.isEnabled() {
		return
	}
	model := strings.TrimSpace(record.Model)
	if model == "" {
		model = strings.TrimSpace(record.Alias)
	}
	// The Claude family only: the Gemini backend does not prefix-cache, so its
	// traffic must never earn a refund.
	if requestModelFamily(model) != "claude" {
		return
	}
	input := record.Detail.InputTokens
	if input <= 0 {
		return // no prompt to have hit a cache
	}
	userID := logging.DiscordUserIDForKey(record.APIKey)
	if userID == "" {
		return // not a gateway account
	}
	at := record.RequestedAt
	if at.IsZero() {
		at = cacheRefundClock()
	}
	bucket := cacheRefundBucketStart(at)
	hitSum := float64(record.Detail.CacheReadTokens) / float64(input)

	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked(cfg)
	}
	st.reapLocked()
	st.settleBeforeLocked(bucket)
	acc := st.bucketAccumLocked(bucket, userID, model)
	acc.HitSum += hitSum
	acc.Calls++
	st.dirty = true
	st.ensureFlusherLocked(cfg)
}

// resetUser clears today's refund ledger entries for one account (buckets that
// have not settled yet and the settled total) and persists immediately, so a
// quota reset genuinely frees the capacity the refund had granted. Other
// accounts are untouched. It reports whether anything moved.
func (st *cacheRefundStore) resetUser(cfg *config.Config, userID string) bool {
	userID = strings.TrimSpace(userID)
	if st == nil || userID == "" {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.loaded {
		st.loadLocked(cfg)
	}
	moved := false
	for key := range st.buckets {
		if key.UserID == userID {
			delete(st.buckets, key)
			moved = true
		}
	}
	if day := st.days[quotaDayKey(cacheRefundClock())]; day != nil && day.Refunds[userID] > 0 {
		delete(day.Refunds, userID)
		moved = true
	}
	if !moved {
		return false
	}
	st.dirty = true
	st.ensureFlusherLocked(cfg)
	st.flushLocked(cfg)
	return true
}

// ensureFlusherLocked starts the background persist loop once, mirroring the
// game-wager store. Callers must hold st.mu.
func (st *cacheRefundStore) ensureFlusherLocked(cfg *config.Config) {
	if st.flushed {
		return
	}
	st.flushed = true
	go func() {
		ticker := time.NewTicker(cacheRefundFlushInterval)
		defer ticker.Stop()
		for range ticker.C {
			st.mu.Lock()
			st.reapLocked()
			st.flushLocked(cfg)
			st.mu.Unlock()
		}
	}()
}

// flushLocked persists today's buckets and settled totals atomically
// (tmp + rename). Only today's data is written, so the file cannot grow across
// days and a restart keeps exactly the part of the day that is still live.
func (st *cacheRefundStore) flushLocked(cfg *config.Config) {
	if !st.dirty || st.path == "" {
		return
	}
	today := quotaDayKey(cacheRefundClock())
	out := cacheRefundStoreFile{
		Days:    map[string]*cacheRefundDay{},
		Buckets: map[string]*cacheRefundAccum{},
	}
	if day := st.days[today]; day != nil && len(day.Refunds) > 0 {
		out.Days[today] = day
	}
	for key, acc := range st.buckets {
		if acc == nil || acc.Calls <= 0 {
			continue
		}
		if quotaDayKey(time.Unix(key.Bucket, 0)) != today {
			continue
		}
		out.Buckets[cacheRefundJSONKey(key.Bucket, key.UserID, key.Model)] = acc
	}
	data, err := json.Marshal(out)
	if err != nil {
		return
	}
	if dir := filepath.Dir(st.path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
	}
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Warnf("cache refund: failed to write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, st.path); err != nil {
		log.Warnf("cache refund: failed to persist %s: %v", st.path, err)
		return
	}
	st.dirty = false
}

// cacheRefundStatus is the management-facing view of the feature: whether the
// switch is on plus the units already refunded today, per Discord account. It
// is the management package's CacheRefundStatusView, aliased so the two sides
// can never drift.
type cacheRefundStatus = management.CacheRefundStatusView

// cacheRefundStatusFor builds the status payload, settling every bucket that
// has already closed so the numbers are current.
func cacheRefundStatusFor(cfg *config.Config) cacheRefundStatus {
	if cfg == nil {
		cfg = cacheRefundConfigRoot()
	}
	return cacheRefundStatus{
		Enabled:       cacheRefund.isEnabled(),
		Date:          quotaDayKey(cacheRefundClock()),
		BucketSeconds: cacheRefundBucketSeconds,
		Factor:        cacheRefundFactor,
		RefundedToday: cacheRefund.refundedToday(cfg),
	}
}

// cacheRefundUsagePlugin folds every upstream usage record into the ledger. It
// is registered on the usage manager, the same place probesUsagePlugin hooks in.
type cacheRefundUsagePlugin struct{}

func (cacheRefundUsagePlugin) HandleUsage(_ context.Context, record coreusage.Record) {
	cacheRefund.observe(cacheRefundConfigRoot(), record)
}

// installCacheRefundHook publishes the ledger implementation to the management
// package, which serves GET/POST /v0/management/quota/cache-refund. The
// indirection exists for the same reason as installResetAccountQuotaHook: this
// package already imports internal/api/handlers/management, so a direct call
// from there would be an import cycle.
func installCacheRefundHook(cfg *config.Config) {
	cacheRefundConfigOnce.Do(func() { cacheRefundConfig = cfg })
	cacheRefund.applyConfigEnabled(cfg)
	coreusage.RegisterNamedPlugin("cache-refund", cacheRefundUsagePlugin{})
	management.CacheRefundStatus = cacheRefundStatusFor
	management.CacheRefundConstants = func() (float64, int64) {
		return cacheRefundFactor, cacheRefundBucketSeconds
	}
	management.CacheRefundSetEnabled = func(target *config.Config, enabled bool) error {
		cacheRefund.setEnabled(target, enabled)
		log.Infof("cache refund: switch set to %v", enabled)
		return nil
	}
	// Resolve the ledger path at startup so a restart keeps today's refunds
	// instead of being unable to flush them.
	cacheRefund.mu.Lock()
	cacheRefund.resolvePathLocked(cfg)
	cacheRefund.mu.Unlock()
}
