package api

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

// Station probes: a rolling per-day ledger of upstream usage that feeds the
// control panel's probe page (request volume, token consumption, prompt-cache
// hit rate and the free/pro quota conversion of the whole station).
//
// Every upstream attempt emits a usage record (sdk/cliproxy/usage). This file
// registers a usage plugin that folds those records into per-day buckets keyed
// by the Beijing calendar day, i.e. the same day boundary the per-account daily
// quota uses, so the probe numbers and the portal's quota numbers always agree.
//
// Quota units are weighted exactly like the daily quota middleware: a
// successful call consumes requestModelWeight(model) units (Opus-class models
// cost 5, everything else 1), and failed attempts consume nothing.
const (
	// probesRetentionDays bounds how many daily buckets are kept (in memory and
	// on disk). Older buckets are dropped on flush.
	probesRetentionDays = 31
	// probesDefaultWindowDays is the window used when the caller passes no
	// ?days= query parameter.
	probesDefaultWindowDays = 14
	// probesTopEntries bounds how many dimension rows (models, keys, ...) are
	// kept per day, so long-running installations cannot grow the ledger file
	// without bound. Totals are never trimmed.
	probesTopEntries = 40
	// probesFileEnv overrides the ledger path; the default lives in the
	// process working directory (the service's /opt/cli-proxy-api).
	probesFileEnv     = "CPA_PROBES_FILE"
	probesDefaultFile = "probes.json"
	probesSchemaVer   = 1
)

// probesFlushInterval is how often dirty buckets are written to disk. It is a
// var (not a const) so the test binary can park the persist loop — production
// never changes it.
var probesFlushInterval = 60 * time.Second

// probesLatencyBoundsMs are the inclusive upper bounds of the latency
// histogram; anything slower falls into the last (overflow) bucket.
var probesLatencyBoundsMs = []int64{100, 250, 500, 1000, 2000, 4000, 8000, 16000, 32000, 64000}

// probeTokens is the token accounting of a bucket. Components follow the usage
// record semantics: CacheRead counts prompt-cache *reads* (tokens served from
// the upstream cache), CacheCreation counts prompt-cache writes and Cached is
// the provider-reported cached share.
type probeTokens struct {
	Input         int64 `json:"input"`
	Output        int64 `json:"output"`
	Reasoning     int64 `json:"reasoning"`
	CacheRead     int64 `json:"cache_read"`
	CacheCreation int64 `json:"cache_creation"`
	Cached        int64 `json:"cached"`
	Total         int64 `json:"total"`
}

func (t probeTokens) add(o probeTokens) probeTokens {
	return probeTokens{
		Input:         t.Input + o.Input,
		Output:        t.Output + o.Output,
		Reasoning:     t.Reasoning + o.Reasoning,
		CacheRead:     t.CacheRead + o.CacheRead,
		CacheCreation: t.CacheCreation + o.CacheCreation,
		Cached:        t.Cached + o.Cached,
		Total:         t.Total + o.Total,
	}
}

func (t probeTokens) isZero() bool {
	return t == probeTokens{}
}

// probeBucket accumulates requests, quota units and tokens for one dimension
// value (a model, a key, a provider, ...).
type probeBucket struct {
	Requests int64       `json:"requests"`
	Success  int64       `json:"success"`
	Failed   int64       `json:"failed"`
	Units    float64     `json:"units"`
	Tokens   probeTokens `json:"tokens"`
}

// observe folds one upstream attempt into the bucket. Units are only charged
// for successful attempts, mirroring the daily quota counter.
func (b *probeBucket) observe(success bool, units float64, tokens probeTokens) {
	b.Requests++
	if success {
		b.Success++
		b.Units += units
	} else {
		b.Failed++
	}
	b.Tokens = b.Tokens.add(tokens)
}

// probeLatency keeps a small histogram plus running sums so the panel can show
// average, p50 and p95 without keeping per-request samples.
type probeLatency struct {
	Count     int64   `json:"count"`
	SumMs     int64   `json:"sum_ms"`
	MaxMs     int64   `json:"max_ms"`
	TTFTCount int64   `json:"ttft_count"`
	TTFTSumMs int64   `json:"ttft_sum_ms"`
	Buckets   []int64 `json:"buckets"`
}

func newProbeLatency() probeLatency {
	return probeLatency{Buckets: make([]int64, len(probesLatencyBoundsMs)+1)}
}

func (l *probeLatency) observe(latency, ttft time.Duration) {
	ms := latency.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	l.Count++
	l.SumMs += ms
	if ms > l.MaxMs {
		l.MaxMs = ms
	}
	if ttft > 0 {
		l.TTFTCount++
		l.TTFTSumMs += ttft.Milliseconds()
	}
	if len(l.Buckets) != len(probesLatencyBoundsMs)+1 {
		l.Buckets = make([]int64, len(probesLatencyBoundsMs)+1)
	}
	for i, bound := range probesLatencyBoundsMs {
		if ms <= bound {
			l.Buckets[i]++
			return
		}
	}
	l.Buckets[len(l.Buckets)-1]++
}

func (l *probeLatency) merge(o probeLatency) {
	l.Count += o.Count
	l.SumMs += o.SumMs
	l.TTFTCount += o.TTFTCount
	l.TTFTSumMs += o.TTFTSumMs
	if o.MaxMs > l.MaxMs {
		l.MaxMs = o.MaxMs
	}
	if len(l.Buckets) != len(o.Buckets) {
		l.Buckets = make([]int64, len(probesLatencyBoundsMs)+1)
	}
	for i := range o.Buckets {
		if i < len(l.Buckets) {
			l.Buckets[i] += o.Buckets[i]
		}
	}
}

// quantileMs estimates a latency quantile from the histogram by returning the
// upper bound of the first bucket whose cumulative count reaches the quantile.
func (l probeLatency) quantileMs(q float64) int64 {
	if l.Count == 0 {
		return 0
	}
	target := int64(float64(l.Count)*q + 0.5)
	if target < 1 {
		target = 1
	}
	var cumulative int64
	for i, count := range l.Buckets {
		cumulative += count
		if cumulative >= target {
			if i < len(probesLatencyBoundsMs) {
				return probesLatencyBoundsMs[i]
			}
			return l.MaxMs
		}
	}
	return l.MaxMs
}

// probeDay is one Beijing calendar day of station traffic.
type probeDay struct {
	Date      string                  `json:"date"`
	Total     probeBucket             `json:"total"`
	Latency   probeLatency            `json:"latency"`
	Status    map[string]int64        `json:"status"`
	Models    map[string]*probeBucket `json:"models"`
	Providers map[string]*probeBucket `json:"providers"`
	Families  map[string]*probeBucket `json:"families"`
	Tiers     map[string]*probeBucket `json:"tiers"`
	// TierFamilies is keyed "free|gemini": the normalized tier crossed with the
	// model family, so the quota calibration can use an average tokens-per-call
	// that matches the family it is converting.
	TierFamilies map[string]*probeBucket `json:"tier_families"`
	Keys         map[string]*probeBucket `json:"keys"`
	Efforts      map[string]int64        `json:"efforts"`
}

func newProbeDay(date string) *probeDay {
	return &probeDay{
		Date:         date,
		Latency:      newProbeLatency(),
		Status:       map[string]int64{},
		Models:       map[string]*probeBucket{},
		Providers:    map[string]*probeBucket{},
		Families:     map[string]*probeBucket{},
		Tiers:        map[string]*probeBucket{},
		TierFamilies: map[string]*probeBucket{},
		Keys:         map[string]*probeBucket{},
		Efforts:      map[string]int64{},
	}
}

// probeLedger is the on-disk envelope, versioned so future changes can migrate.
type probeLedger struct {
	Version      int                               `json:"version"`
	Days         map[string]*probeDay              `json:"days"`
	Calibration  *probeCalibration                 `json:"calibration,omitempty"`
	QuotaSamples map[string]*probeQuotaSampleState `json:"quota_samples,omitempty"`
	// UserDays carries the per-user usage profile (UTC days, keyed by Discord
	// user id). Older ledgers simply have no such field.
	UserDays map[string]*probeUserDay `json:"user_days,omitempty"`
}

// probesStore keeps the daily ledger in memory and mirrors it to disk.
type probesStore struct {
	mu       sync.Mutex
	days     map[string]*probeDay
	loaded   bool
	flushed  bool
	dirty    bool
	path     string
	now      func() time.Time
	lastSeen time.Time

	// credTotals counts requests and tokens per credential ("authID|family")
	// since process start. The quota calibration diffs it between samples to
	// learn how many tokens one percentage point of an upstream quota window
	// buys. It is intentionally not persisted: absolute counters are meaningless
	// across restarts, so the first sample after a restart only primes the
	// baseline.
	credTotals map[string]*probeBucket
	// calibration accumulates the tokens-per-percent observations; quotaSamples
	// remembers the last remaining fraction seen per credential family window.
	calibration  *probeCalibration
	quotaSamples map[string]*probeQuotaSampleState
	lastTokens   map[string]probeBucket
	tokensPrimed bool

	// userDays holds the per-UTC-day per-user traffic that backs the per-user
	// usage profile. It is persisted with the rest of the ledger so the profile
	// survives a restart. recentMinutes / recentUsers are the rolling trailing
	// window of the same profile and are intentionally in-memory only: a restart
	// simply reports no recent block until traffic arrives again.
	userDays      map[string]*probeUserDay
	recentMinutes map[int64]*probeUserBucket
	recentUsers   map[string]int64
}

// stationProbes is the process-wide ledger used by the usage plugin.
var stationProbes = &probesStore{}

// probesUsagePlugin folds usage records into stationProbes.
type probesUsagePlugin struct{}

func init() {
	coreusage.RegisterPlugin(probesUsagePlugin{})
}

func (probesUsagePlugin) HandleUsage(_ context.Context, record coreusage.Record) {
	stationProbes.observe(record)
}

func (st *probesStore) nowFunc() time.Time {
	if st != nil && st.now != nil {
		return st.now()
	}
	return time.Now()
}

// probesFilePath resolves the ledger path, honouring CPA_PROBES_FILE.
func probesFilePath() string {
	if p := strings.TrimSpace(os.Getenv(probesFileEnv)); p != "" {
		return p
	}
	return probesDefaultFile
}

func (st *probesStore) loadLocked() {
	if st.loaded {
		return
	}
	st.loaded = true
	if st.days == nil {
		st.days = map[string]*probeDay{}
	}
	path := probesFilePath()
	st.path = path
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var ledger probeLedger
	if err := json.Unmarshal(raw, &ledger); err != nil {
		log.Warnf("probes: ignoring unreadable ledger %s: %v", path, err)
		return
	}
	cutoff := quotaDayKey(st.nowFunc().AddDate(0, 0, -probesRetentionDays))
	for date, day := range ledger.Days {
		if day == nil || date < cutoff {
			continue
		}
		st.normalizeDay(day)
		st.days[date] = day
	}
	if ledger.Calibration != nil {
		ledger.Calibration.normalize()
		st.calibration = ledger.Calibration
	}
	if len(ledger.QuotaSamples) > 0 {
		st.quotaSamples = ledger.QuotaSamples
	}
	if len(ledger.UserDays) > 0 {
		normalizeUserDays(ledger.UserDays)
		userCutoff := st.nowFunc().UTC().AddDate(0, 0, -probesRetentionDays).Format(probeUserProfileDayLayout)
		st.userDays = make(map[string]*probeUserDay, len(ledger.UserDays))
		for date, day := range ledger.UserDays {
			if date < userCutoff {
				continue
			}
			st.userDays[date] = day
		}
	}
}

// normalizeDay repairs maps and histogram sizes of a bucket loaded from disk or
// built by an older build.
func (st *probesStore) normalizeDay(day *probeDay) {
	if day.Status == nil {
		day.Status = map[string]int64{}
	}
	if day.Models == nil {
		day.Models = map[string]*probeBucket{}
	}
	if day.Providers == nil {
		day.Providers = map[string]*probeBucket{}
	}
	if day.Families == nil {
		day.Families = map[string]*probeBucket{}
	}
	if day.Tiers == nil {
		day.Tiers = map[string]*probeBucket{}
	}
	if day.TierFamilies == nil {
		day.TierFamilies = map[string]*probeBucket{}
	}
	if day.Keys == nil {
		day.Keys = map[string]*probeBucket{}
	}
	if day.Efforts == nil {
		day.Efforts = map[string]int64{}
	}
	if len(day.Latency.Buckets) != len(probesLatencyBoundsMs)+1 {
		buckets := make([]int64, len(probesLatencyBoundsMs)+1)
		copy(buckets, day.Latency.Buckets)
		day.Latency.Buckets = buckets
	}
}

func (st *probesStore) dayLocked(date string) *probeDay {
	if st.days == nil {
		st.days = map[string]*probeDay{}
	}
	if day, ok := st.days[date]; ok && day != nil {
		st.normalizeDay(day)
		return day
	}
	day := newProbeDay(date)
	st.days[date] = day
	return day
}

// bucketLocked returns (creating when needed) the bucket for one dimension row.
func bucketLocked(m map[string]*probeBucket, key string) *probeBucket {
	if key == "" {
		key = "unknown"
	}
	if b, ok := m[key]; ok && b != nil {
		return b
	}
	b := &probeBucket{}
	m[key] = b
	return b
}

// observe folds one usage record into the ledger. It runs on the usage
// dispatcher goroutine, so it only does O(1) map work.
func (st *probesStore) observe(record coreusage.Record) {
	if st == nil {
		return
	}
	at := record.RequestedAt
	if at.IsZero() {
		at = st.nowFunc()
	}
	success := !record.Failed
	model := strings.TrimSpace(record.Model)
	if model == "" {
		model = strings.TrimSpace(record.Alias)
	}
	if model == "" {
		model = "unknown"
	}
	family := requestModelFamily(model)
	if family == "" {
		family = "other"
	}
	units := 0.0
	if success {
		units = float64(requestModelWeight(model))
	}
	tokens := probeTokensFromDetail(record.Detail)

	provider := strings.TrimSpace(record.Provider)
	if provider == "" {
		provider = "unknown"
	}
	tier := probeTierForAuth(record.AuthID)
	status := "2xx"
	if !success {
		if record.Fail.StatusCode > 0 {
			status = strconv.Itoa(record.Fail.StatusCode)
		} else {
			status = "failed"
		}
	}
	effort := strings.TrimSpace(record.ReasoningEffort)
	if effort == "" {
		effort = "default"
	}

	date := quotaDayKey(at)

	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	day := st.dayLocked(date)
	day.Total.observe(success, units, tokens)
	if success {
		day.Latency.observe(record.Latency, record.TTFT)
	}
	day.Status[status]++
	bucketLocked(day.Models, model).observe(success, units, tokens)
	bucketLocked(day.Providers, provider).observe(success, units, tokens)
	bucketLocked(day.Families, family).observe(success, units, tokens)
	bucketLocked(day.Tiers, tier).observe(success, units, tokens)
	bucketLocked(day.TierFamilies, normalizeProbeTier(tier)+"|"+family).observe(success, units, tokens)
	if record.APIKey != "" {
		bucketLocked(day.Keys, maskProbeKey(record.APIKey)).observe(success, units, tokens)
	}
	day.Efforts[effort]++
	if authID := strings.TrimSpace(record.AuthID); authID != "" {
		if st.credTotals == nil {
			st.credTotals = map[string]*probeBucket{}
		}
		bucketLocked(st.credTotals, authID+"|"+family).observe(success, units, tokens)
	}
	// Per-user profile: attribute the request to the Discord account owning the
	// API key it was made with (empty for rotated or revoked keys, which are
	// counted as unattributed rather than dropped).
	st.observeUserProfileLocked(record.APIKey, at, success)
	st.lastSeen = at
	st.dirty = true
	st.ensureFlusherLocked()
}

// ensureFlusherLocked starts the periodic persist loop once. Callers must hold
// st.mu.
func (st *probesStore) ensureFlusherLocked() {
	if st.flushed {
		return
	}
	st.flushed = true
	go func() {
		ticker := time.NewTicker(probesFlushInterval)
		defer ticker.Stop()
		for range ticker.C {
			st.mu.Lock()
			st.pruneLocked()
			st.flushLocked()
			st.mu.Unlock()
		}
	}()
}

// pruneLocked drops days beyond the retention window and trims dimension maps
// to the top entries, keeping the ledger bounded.
func (st *probesStore) pruneLocked() {
	cutoff := quotaDayKey(st.nowFunc().AddDate(0, 0, -probesRetentionDays))
	for date := range st.days {
		if date < cutoff {
			delete(st.days, date)
			st.dirty = true
		}
	}
	for _, day := range st.days {
		if day == nil {
			continue
		}
		trimProbeBuckets(day.Models)
		trimProbeBuckets(day.Keys)
		trimProbeBuckets(day.Providers)
		trimProbeBuckets(day.Families)
		trimProbeBuckets(day.Tiers)
	}
	now := st.nowFunc()
	st.pruneUserDaysLocked(now)
	st.pruneRecentLocked(now.UTC().Unix() / 60)
}

func trimProbeBuckets(m map[string]*probeBucket) {
	if len(m) <= probesTopEntries {
		return
	}
	type entry struct {
		key      string
		requests int64
	}
	entries := make([]entry, 0, len(m))
	for key, bucket := range m {
		var requests int64
		if bucket != nil {
			requests = bucket.Requests
		}
		entries = append(entries, entry{key: key, requests: requests})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].requests != entries[j].requests {
			return entries[i].requests > entries[j].requests
		}
		return entries[i].key < entries[j].key
	})
	for _, e := range entries[probesTopEntries:] {
		delete(m, e.key)
	}
}

// flushLocked persists the ledger atomically (tmp + rename).
func (st *probesStore) flushLocked() {
	if !st.dirty {
		return
	}
	path := probesFilePath()
	if path == "" {
		st.dirty = false
		return
	}
	ledger := probeLedger{
		Version:      probesSchemaVer,
		Days:         st.days,
		Calibration:  st.calibration,
		QuotaSamples: st.quotaSamples,
		UserDays:     st.userDays,
	}
	data, err := json.Marshal(ledger)
	if err != nil {
		log.Warnf("probes: failed to encode ledger: %v", err)
		return
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			log.Warnf("probes: failed to prepare %s: %v", dir, err)
			return
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Warnf("probes: failed to write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Warnf("probes: failed to persist %s: %v", path, err)
		return
	}
	st.path = path
	st.dirty = false
}

// flushNow persists the ledger synchronously; used by tests and shutdown paths.
func (st *probesStore) flushNow() {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	st.flushLocked()
}

// snapshotDays returns a copy of the requested window, oldest day first,
// zero-filling days without traffic so charts keep a stable axis.
func (st *probesStore) snapshotDays(days int) []*probeDay {
	if days <= 0 {
		days = probesDefaultWindowDays
	}
	if days > probesRetentionDays {
		days = probesRetentionDays
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	out := make([]*probeDay, 0, days)
	now := st.nowFunc()
	for i := days - 1; i >= 0; i-- {
		date := quotaDayKey(now.AddDate(0, 0, -i))
		if day, ok := st.days[date]; ok && day != nil {
			st.normalizeDay(day)
			out = append(out, day)
			continue
		}
		out = append(out, newProbeDay(date))
	}
	return out
}

// reset clears the ledger (memory and disk) so a fresh measurement can start.
func (st *probesStore) reset() {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loaded = true
	st.days = map[string]*probeDay{}
	st.userDays = map[string]*probeUserDay{}
	st.recentMinutes = map[int64]*probeUserBucket{}
	st.recentUsers = map[string]int64{}
	st.dirty = true
	st.flushLocked()
}

// probeTokensFromDetail converts a usage detail into probe tokens, deriving the
// total when the provider reported components only.
func probeTokensFromDetail(detail coreusage.Detail) probeTokens {
	tokens := probeTokens{
		Input:         detail.InputTokens,
		Output:        detail.OutputTokens,
		Reasoning:     detail.ReasoningTokens,
		CacheRead:     detail.CacheReadTokens,
		CacheCreation: detail.CacheCreationTokens,
		Cached:        detail.CachedTokens,
		Total:         detail.TotalTokens,
	}
	if tokens.Total <= 0 {
		tokens.Total = tokens.Input + tokens.Output + tokens.Reasoning
	}
	return tokens
}

// probeTierForAuth maps a usage record's auth id to the account tier the
// gateway recorded for that credential (free / pro / elite / ...), falling back
// to "unknown" for credentials the ownership registry does not know.
func probeTierForAuth(authID string) string {
	name := strings.TrimSpace(authID)
	if name == "" {
		return "unknown"
	}
	if tier := logging.AccountTypeForCredential(name); tier != "" {
		return tier
	}
	base := name
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	if base != name {
		if tier := logging.AccountTypeForCredential(base); tier != "" {
			return tier
		}
	}
	if trimmed := strings.TrimSuffix(base, ".json"); trimmed != base && trimmed != "" {
		if tier := logging.AccountTypeForCredential(trimmed); tier != "" {
			return tier
		}
	}
	return "unknown"
}

// maskProbeKey keeps a key identifiable without storing it in the clear.
func maskProbeKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return "unknown"
	}
	if len(key) <= 10 {
		return key[:2] + "***"
	}
	return key[:6] + "***" + key[len(key)-4:]
}

// --- response views -------------------------------------------------------

type probeTokensView = probeTokens

type probeBucketView struct {
	Key      string      `json:"key"`
	Requests int64       `json:"requests"`
	Success  int64       `json:"success"`
	Failed   int64       `json:"failed"`
	Units    float64     `json:"units"`
	Tokens   probeTokens `json:"tokens"`
}

type probeStatusView struct {
	Status string `json:"status"`
	Count  int64  `json:"count"`
}

type probeCountView struct {
	Key   string `json:"key"`
	Count int64  `json:"count"`
}

// probeCacheView reports prompt-cache efficiency. HitRate is the share of
// input-side tokens served from the upstream cache: CacheRead /
// (CacheRead + Input).
type probeCacheView struct {
	ReadTokens     int64   `json:"read_tokens"`
	CreationTokens int64   `json:"creation_tokens"`
	CachedTokens   int64   `json:"cached_tokens"`
	InputTokens    int64   `json:"input_tokens"`
	HitRatePct     float64 `json:"hit_rate_pct"`
	SavedTokens    int64   `json:"saved_tokens"`
}

// probeLatencyView reports successful-request latency; percentiles are
// histogram estimates (the bucket upper bound).
type probeLatencyView struct {
	Count     int64   `json:"count"`
	AvgMs     float64 `json:"avg_ms"`
	P50Ms     int64   `json:"p50_ms"`
	P95Ms     int64   `json:"p95_ms"`
	MaxMs     int64   `json:"max_ms"`
	TTFTAvgMs float64 `json:"ttft_avg_ms"`
}

// probeAggregateView is one traffic aggregate (a day, or the whole window).
type probeAggregateView struct {
	Requests         int64             `json:"requests"`
	Success          int64             `json:"success"`
	Failed           int64             `json:"failed"`
	SuccessRatePct   float64           `json:"success_rate_pct"`
	Units            float64           `json:"units"`
	Tokens           probeTokens       `json:"tokens"`
	TokensPerRequest float64           `json:"tokens_per_request"`
	Cache            probeCacheView    `json:"cache"`
	Latency          probeLatencyView  `json:"latency"`
	Models           []probeBucketView `json:"models"`
	Providers        []probeBucketView `json:"providers"`
	Families         []probeBucketView `json:"families"`
	Tiers            []probeBucketView `json:"tiers"`
	TierFamilies     []probeBucketView `json:"tier_families"`
	Keys             []probeBucketView `json:"keys"`
	Status           []probeStatusView `json:"status"`
	Efforts          []probeCountView  `json:"efforts"`
}

type probeDayView struct {
	Date string `json:"date"`
	probeAggregateView
}

type probeWindowView struct {
	probeAggregateView
	Days       int `json:"days"`
	ActiveDays int `json:"active_days"`
}

// probeFamilyQuota is the free/pro quota conversion for one model family: the
// daily budget every account gets (Initial), plus the bonus each bound
// free-tier / pro-tier credential adds, plus (Deepseek only) the bonus each live
// bound Freebuff credential adds, aggregated over all registered accounts.
// UsedUnits is weighted like the quota middleware, so used/budget is directly
// comparable.
type probeFamilyQuota struct {
	Family              string  `json:"family"`
	Initial             int     `json:"initial"`
	FreeBonus           int     `json:"free_bonus"`
	ProBonus            int     `json:"pro_bonus"`
	FreebuffBonus       int     `json:"freebuff_bonus"`
	Accounts            int     `json:"accounts"`
	FreeCreds           int     `json:"free_creds"`
	ProCreds            int     `json:"pro_creds"`
	FreebuffCreds       int     `json:"freebuff_creds"`
	UsedUnits           int64   `json:"used_units"`
	BudgetUnits         int64   `json:"budget_units"`
	RemainingUnits      int64   `json:"remaining_units"`
	BaseUnits           int64   `json:"base_units"`
	FreeBonusUnits      int64   `json:"free_bonus_units"`
	ProBonusUnits       int64   `json:"pro_bonus_units"`
	FreebuffBonusUnits  int64   `json:"freebuff_bonus_units"`
	UnlimitedAccounts   int     `json:"unlimited_accounts"`
	UtilizationPct      float64 `json:"utilization_pct"`
	ProSharePct         float64 `json:"pro_share_pct"`
	ProEquivalentCreds  float64 `json:"pro_equivalent_creds"`
	FreeEquivalentCreds float64 `json:"free_equivalent_creds"`
}

// probeStationQuota is the whole-station daily quota ledger.
type probeStationQuota struct {
	Enabled  bool               `json:"enabled"`
	Day      string             `json:"day"`
	Families []probeFamilyQuota `json:"families"`
}

// probeStationView bundles the live station state that is not per-day traffic.
type probeStationView struct {
	Accounts int               `json:"accounts"`
	Quota    probeStationQuota `json:"quota"`
	Weights  probeWeightsView  `json:"weights"`
}

// probeWeightsView publishes the quota unit rule so the panel can explain how
// weighted units map back to plain calls.
type probeWeightsView struct {
	OpusUnits    int    `json:"opus_units"`
	DefaultUnits int    `json:"default_units"`
	Rule         string `json:"rule"`
}

type probeSnapshot struct {
	GeneratedAt   string           `json:"generated_at"`
	DayKey        string           `json:"day_key"`
	WindowDays    int              `json:"window_days"`
	RetentionDays int              `json:"retention_days"`
	PersistFile   bool             `json:"persist_file"`
	FirstDay      string           `json:"first_day"`
	Today         probeDayView     `json:"today"`
	Days          []probeDayView   `json:"days"`
	Window        probeWindowView  `json:"window"`
	Station       probeStationView `json:"station"`
	// Calibration answers "how many tokens is 1% of an upstream quota window
	// worth": it is measured from the credentials' remaining-fraction drops and
	// the tokens they served in between.
	Calibration probeCalibrationView `json:"calibration"`
	// UserProfile answers "who uses the station and how much": traffic is
	// attributed to the Discord user owning the API key, and each user is
	// classified by the best credential they hold.
	UserProfile probeUserProfileView `json:"user_profile"`
}

// buildProbesSnapshot assembles the panel payload from the ledger, the live
// daily quota counters and the configured quota bonuses.
func buildProbesSnapshot(s *Server, windowDays int) probeSnapshot {
	if windowDays <= 0 {
		windowDays = probesDefaultWindowDays
	}
	if windowDays > probesRetentionDays {
		windowDays = probesRetentionDays
	}
	days := stationProbes.snapshotDays(windowDays)
	now := time.Now()

	views := make([]probeDayView, 0, len(days))
	for _, day := range days {
		views = append(views, probeDayView{Date: day.Date, probeAggregateView: probeAggregateOf([]*probeDay{day})})
	}
	today := probeDayView{Date: quotaDayKey(now)}
	if len(views) > 0 {
		today = views[len(views)-1]
	}
	window := probeWindowView{Days: len(days), probeAggregateView: probeAggregateOf(days)}
	for _, day := range days {
		if day.Total.Requests > 0 {
			window.ActiveDays++
		}
	}

	firstDay := ""
	for _, day := range days {
		if day.Total.Requests > 0 {
			firstDay = day.Date
			break
		}
	}

	return probeSnapshot{
		GeneratedAt:   now.Format(time.RFC3339),
		DayKey:        quotaDayKey(now),
		WindowDays:    windowDays,
		RetentionDays: probesRetentionDays,
		PersistFile:   strings.TrimSpace(os.Getenv(probesFileEnv)) != "",
		FirstDay:      firstDay,
		Today:         today,
		Days:          views,
		Window:        window,
		Station:       buildProbeStation(s),
		Calibration:   buildProbeCalibration(stationProbes, window),
		UserProfile:   buildProbeUserProfile(windowDays, now),
	}
}

// probeAggregateOf merges one or more days into a single view.
func probeAggregateOf(days []*probeDay) probeAggregateView {
	view := probeAggregateView{
		Models:       []probeBucketView{},
		Providers:    []probeBucketView{},
		Families:     []probeBucketView{},
		Tiers:        []probeBucketView{},
		TierFamilies: []probeBucketView{},
		Keys:         []probeBucketView{},
		Status:       []probeStatusView{},
		Efforts:      []probeCountView{},
	}
	total := probeBucket{}
	latency := newProbeLatency()
	models := map[string]*probeBucket{}
	providers := map[string]*probeBucket{}
	families := map[string]*probeBucket{}
	tiers := map[string]*probeBucket{}
	tierFamilies := map[string]*probeBucket{}
	keys := map[string]*probeBucket{}
	status := map[string]int64{}
	efforts := map[string]int64{}

	for _, day := range days {
		if day == nil {
			continue
		}
		total.Requests += day.Total.Requests
		total.Success += day.Total.Success
		total.Failed += day.Total.Failed
		total.Units += day.Total.Units
		total.Tokens = total.Tokens.add(day.Total.Tokens)
		latency.merge(day.Latency)
		mergeProbeBuckets(models, day.Models)
		mergeProbeBuckets(providers, day.Providers)
		mergeProbeBuckets(families, day.Families)
		mergeProbeBuckets(tiers, day.Tiers)
		mergeProbeBuckets(tierFamilies, day.TierFamilies)
		mergeProbeBuckets(keys, day.Keys)
		for code, count := range day.Status {
			status[code] += count
		}
		for effort, count := range day.Efforts {
			efforts[effort] += count
		}
	}

	view.Requests = total.Requests
	view.Success = total.Success
	view.Failed = total.Failed
	if total.Requests > 0 {
		view.SuccessRatePct = float64(total.Success) / float64(total.Requests) * 100
	}
	view.Units = total.Units
	view.Tokens = total.Tokens
	if total.Success > 0 {
		view.TokensPerRequest = float64(total.Tokens.Total) / float64(total.Success)
	}
	view.Cache = probeCacheOf(total.Tokens)
	view.Latency = probeLatencyOf(latency)
	view.Models = probeTopBuckets(models, probesTopEntries)
	view.Providers = probeTopBuckets(providers, probesTopEntries)
	view.Families = probeTopBuckets(families, probesTopEntries)
	view.Tiers = probeTopBuckets(tiers, probesTopEntries)
	view.TierFamilies = probeTopBuckets(tierFamilies, probesTopEntries)
	view.Keys = probeTopBuckets(keys, probesTopEntries)
	view.Status = probeStatusOf(status)
	view.Efforts = probeCountsOf(efforts)
	return view
}

func mergeProbeBuckets(dst map[string]*probeBucket, src map[string]*probeBucket) {
	for key, bucket := range src {
		if bucket == nil {
			continue
		}
		target := bucketLocked(dst, key)
		target.Requests += bucket.Requests
		target.Success += bucket.Success
		target.Failed += bucket.Failed
		target.Units += bucket.Units
		target.Tokens = target.Tokens.add(bucket.Tokens)
	}
}

func probeCacheOf(tokens probeTokens) probeCacheView {
	view := probeCacheView{
		ReadTokens:     tokens.CacheRead,
		CreationTokens: tokens.CacheCreation,
		CachedTokens:   tokens.Cached,
		InputTokens:    tokens.Input,
		SavedTokens:    tokens.CacheRead,
	}
	if denominator := tokens.CacheRead + tokens.Input; denominator > 0 {
		view.HitRatePct = float64(tokens.CacheRead) / float64(denominator) * 100
	}
	return view
}

func probeLatencyOf(latency probeLatency) probeLatencyView {
	view := probeLatencyView{
		Count: latency.Count,
		MaxMs: latency.MaxMs,
		P50Ms: latency.quantileMs(0.50),
		P95Ms: latency.quantileMs(0.95),
	}
	if latency.Count > 0 {
		view.AvgMs = float64(latency.SumMs) / float64(latency.Count)
	}
	if latency.TTFTCount > 0 {
		view.TTFTAvgMs = float64(latency.TTFTSumMs) / float64(latency.TTFTCount)
	}
	return view
}

func probeTopBuckets(m map[string]*probeBucket, limit int) []probeBucketView {
	out := make([]probeBucketView, 0, len(m))
	for key, bucket := range m {
		if bucket == nil {
			continue
		}
		out = append(out, probeBucketView{
			Key:      key,
			Requests: bucket.Requests,
			Success:  bucket.Success,
			Failed:   bucket.Failed,
			Units:    bucket.Units,
			Tokens:   bucket.Tokens,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		if out[i].Units != out[j].Units {
			return out[i].Units > out[j].Units
		}
		return out[i].Key < out[j].Key
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func probeStatusOf(m map[string]int64) []probeStatusView {
	out := make([]probeStatusView, 0, len(m))
	for status, count := range m {
		out = append(out, probeStatusView{Status: status, Count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Status < out[j].Status
	})
	return out
}

func probeCountsOf(m map[string]int64) []probeCountView {
	out := make([]probeCountView, 0, len(m))
	for key, count := range m {
		out = append(out, probeCountView{Key: key, Count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// buildProbeStation aggregates the live station state: registered accounts, the
// free/pro quota conversion and the unit weights.
func buildProbeStation(s *Server) probeStationView {
	station := probeStationView{
		Accounts: len(logging.ListUserKeyIdentities()),
		Weights: probeWeightsView{
			OpusUnits:    requestModelWeight("claude-opus"),
			DefaultUnits: requestModelWeight("gemini-flash"),
			Rule:         "1 unit per successful call; claude-opus-class models cost 5 units",
		},
		Quota: buildProbeStationQuota(s),
	}
	return station
}

// buildProbeStationQuota aggregates the per-account daily budgets into one row
// per model family. Budgets use the same formula as accountQuotaBudget
// (Initial + free bonus per bound free credential + pro bonus per bound pro
// credential +, for Deepseek, a bonus per live Freebuff credential), so the
// panel's numbers match each account's own quota.
func buildProbeStationQuota(s *Server) probeStationQuota {
	quota := probeStationQuota{Day: quotaDayKey(time.Now()), Families: []probeFamilyQuota{}}
	var cfg *config.Config
	if s != nil {
		cfg = s.cfg
	}
	var q config.AccountDailyQuotaConfig
	if cfg != nil {
		q = cfg.AccountDailyQuota
	}
	quota.Enabled = q.Enabled

	identities := logging.ListUserKeyIdentities()
	used := accountQuotaStore.snapshot()
	known := make(map[string]bool, len(identities))
	for _, acct := range identities {
		known[acct.UserID] = true
	}

	for _, family := range config.QuotaFamilies {
		initial, freeBonus, proBonus := q.Initial, q.FreeBonus, q.ProBonus
		// Only the Deepseek family pays a provider-specific bonus. It is zero for
		// the others, which is exactly what keeps their formula unchanged.
		freebuffBonus := 0
		switch family {
		case config.QuotaFamilyClaude:
			initial, freeBonus, proBonus = q.ClaudeInitial, q.ClaudeFreeBonus, q.ClaudeProBonus
		case config.QuotaFamilyDeepseek:
			// The DeepSeek family pays no tier bonus: contributed credentials add
			// nothing through freeBonus/proBonus (both are 0 by default). Its
			// contribution bonus is provider-specific instead — see
			// freebuffBonus below, counted per live Freebuff credential.
			initial, freeBonus, proBonus = q.DeepseekInitial, q.DeepseekFreeBonus, q.DeepseekProBonus
			freebuffBonus = q.DeepseekFreebuffBonus
		}
		row := probeFamilyQuota{
			Family:        family,
			Initial:       initial,
			FreeBonus:     freeBonus,
			ProBonus:      proBonus,
			FreebuffBonus: freebuffBonus,
		}
		counters := func(userID string) (budget int, free, pro, freebuff int) {
			free, pro = logging.CountAvailableBoundCredsByTier(userID)
			freebuff = logging.CountAvailableBoundFreebuffCreds(userID)
			budget = initial + free*freeBonus + pro*proBonus + freebuff*freebuffBonus
			return budget, free, pro, freebuff
		}
		addAccount := func(userID string) {
			budget, free, pro, freebuff := counters(userID)
			row.Accounts++
			row.FreeCreds += free
			row.ProCreds += pro
			row.FreebuffCreds += freebuff
			row.BaseUnits += int64(initial)
			row.FreeBonusUnits += int64(free * freeBonus)
			row.ProBonusUnits += int64(pro * proBonus)
			row.FreebuffBonusUnits += int64(freebuff * freebuffBonus)
			// A zero budget is a hard zero for every family: it adds nothing to the
			// pool and is not "unlimited" either. UnlimitedAccounts therefore stays
			// at zero for every family — the field is kept because the panel reads
			// it, not because any account can still land in it.
			if budget > 0 {
				row.BudgetUnits += int64(budget)
			}
			if s != nil && q.Enabled {
				row.UsedUnits += s.effectiveUsed(userID, family)
				if cfg != nil {
					row.UsedUnits += int64(gameWager.frozenAmount(cfg, userID, family))
				}
			}
		}
		for _, acct := range identities {
			addAccount(acct.UserID)
		}
		// Accounts that accumulated usage today but are no longer registered
		// must still show up so the numbers are not silently dropped.
		for key := range used {
			userID, usedFamily, ok := strings.Cut(key, "|")
			if !ok || usedFamily != family || known[userID] {
				continue
			}
			addAccount(userID)
		}
		row.RemainingUnits = row.BudgetUnits - row.UsedUnits
		if row.RemainingUnits < 0 {
			row.RemainingUnits = 0
		}
		if row.BudgetUnits > 0 {
			row.UtilizationPct = float64(row.UsedUnits) / float64(row.BudgetUnits) * 100
			row.ProSharePct = float64(row.ProBonusUnits) / float64(row.BudgetUnits) * 100
			if proBonus > 0 {
				row.ProEquivalentCreds = float64(row.BudgetUnits) / float64(proBonus)
			}
			if freeBonus > 0 {
				row.FreeEquivalentCreds = float64(row.BudgetUnits) / float64(freeBonus)
			}
		}
		quota.Families = append(quota.Families, row)
	}
	return quota
}
