package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	log "github.com/sirupsen/logrus"
)

// The upstream Antigravity quota is published only as a remaining fraction per
// credential, model family and window (5h / weekly); there is no absolute token
// budget anywhere in the response. To answer "how many tokens is 1% of a Pro 5h
// window worth" the proxy therefore has to measure it: it samples every
// credential's remaining fraction and pairs each observed drop with the tokens
// that credential served in the same interval.
//
// Sampling runs on the same 15 minute cadence as the upstream quota collector,
// so one sample interval spans exactly one quota refresh.
const (
	probesQuotaSampleInterval = 15 * time.Minute
	// probesCalibrationMaxRatios caps the retained per-interval ratios per row;
	// the pooled estimate only needs the distribution for a spread hint.
	probesCalibrationMaxRatios = 240
	// probesCalibrationWindows are the upstream quota windows, both of which
	// count against the same family budget.
	probesCalibrationWeekly = "weekly"
	probesCalibrationFiveH  = "5h"
)

// probeCalibrationFamilies are the two upstream quota groups. Gemini models
// draw from the "gemini-*" buckets, Claude/GPT models from the "3p-*" buckets.
var probeCalibrationFamilies = []string{"gemini", "claude"}

// probeQuotaSampleState is the last remaining fraction seen for one credential
// family window, used to compute the drop since the previous sample.
type probeQuotaSampleState struct {
	Fraction float64   `json:"fraction"`
	Reset    string    `json:"reset"`
	At       time.Time `json:"at"`
}

// probeCalibrationRow accumulates the tokens-per-percentage-point evidence for
// one tier / family / window combination.
type probeCalibrationRow struct {
	TokensObserved  int64     `json:"tokens_observed"`
	FractionDropPct float64   `json:"fraction_drop_pct"`
	IntervalRatios  []float64 `json:"interval_ratios,omitempty"`
	Samples         int       `json:"samples"`
	Credentials     int       `json:"credentials"`
	SkippedResets   int       `json:"skipped_resets"`
}

// probeCalibration is the persisted calibration state: the learned rows plus the
// last sample seen for every credential family window.
type probeCalibration struct {
	LastSampleAt time.Time                       `json:"last_sample_at"`
	Samples      int                             `json:"samples"`
	Rows         map[string]*probeCalibrationRow `json:"rows"`
}

func (c *probeCalibration) normalize() {
	if c == nil {
		return
	}
	if c.Rows == nil {
		c.Rows = map[string]*probeCalibrationRow{}
	}
}

func (c *probeCalibration) row(key string) *probeCalibrationRow {
	c.normalize()
	if row, ok := c.Rows[key]; ok && row != nil {
		return row
	}
	row := &probeCalibrationRow{}
	c.Rows[key] = row
	return row
}

// probeQuotaSample is one credential's family window as seen at sample time.
type probeQuotaSample struct {
	Credential string
	Tier       string
	Family     string
	Window     string
	Fraction   float64
	Reset      string
}

func (s probeQuotaSample) key() string {
	return s.Credential + "|" + s.Family + "|" + s.Window
}

func (s probeQuotaSample) state(at time.Time) *probeQuotaSampleState {
	return &probeQuotaSampleState{Fraction: s.Fraction, Reset: s.Reset, At: at}
}

// probeCredentialFile is the subset of an Antigravity auth file the calibration
// needs: its identity (so tokens can be attributed) and its project.
type probeCredentialFile struct {
	Name      string
	Type      string `json:"type"`
	Email     string `json:"email"`
	ProjectID string `json:"project_id"`
	Disabled  bool   `json:"disabled"`
}

// normalizeProbeTier folds the raw account type recorded for a credential into
// the free/pro split the quota question is asked in. Everything that is not
// explicitly a free account counts as paid.
func normalizeProbeTier(tier string) string {
	t := strings.ToLower(strings.TrimSpace(tier))
	switch {
	case t == "" || t == "unknown":
		return "unknown"
	case strings.Contains(t, "free"):
		return "free"
	default:
		return "pro"
	}
}

// copyProbeBuckets snapshots a bucket map so callers can read it without
// holding the store lock.
func copyProbeBuckets(src map[string]*probeBucket) map[string]probeBucket {
	out := make(map[string]probeBucket, len(src))
	for key, bucket := range src {
		if bucket == nil {
			continue
		}
		out[key] = *bucket
	}
	return out
}

// credentialTotals returns a copy of the per-credential counters ("authID|family").
func (st *probesStore) credentialTotals() map[string]probeBucket {
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return copyProbeBuckets(st.credTotals)
}

// calibrationSnapshot returns a copy of the learned calibration rows and the
// number of credentials currently being tracked.
func (st *probesStore) calibrationSnapshot() (*probeCalibration, int) {
	if st == nil {
		return nil, 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	credentials := map[string]struct{}{}
	for key := range st.quotaSamples {
		if idx := strings.Index(key, "|"); idx > 0 {
			credentials[key[:idx]] = struct{}{}
		}
	}
	if st.calibration == nil {
		return nil, len(credentials)
	}
	out := &probeCalibration{
		LastSampleAt: st.calibration.LastSampleAt,
		Samples:      st.calibration.Samples,
		Rows:         make(map[string]*probeCalibrationRow, len(st.calibration.Rows)),
	}
	for key, row := range st.calibration.Rows {
		if row == nil {
			continue
		}
		clone := *row
		if len(row.IntervalRatios) > 0 {
			clone.IntervalRatios = append([]float64(nil), row.IntervalRatios...)
		}
		out.Rows[key] = &clone
	}
	return out, len(credentials)
}

// sampleCalibration folds one quota sample into the calibration. samples holds
// the current fraction of every credential family window, tokensByKey the
// monotonic token totals keyed "credential|family" for *all* credentials (so the
// baseline advances even for windows without a quota bucket).
//
// A sample only contributes when the window did not reset, the fraction actually
// dropped, and the credential itself served traffic in between; a drop without
// local traffic means somebody else drained the account and would poison the
// estimate.
func (st *probesStore) sampleCalibration(samples []probeQuotaSample, tokensByKey map[string]probeBucket, now time.Time) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.calibration == nil {
		st.calibration = &probeCalibration{}
	}
	st.calibration.normalize()
	if st.quotaSamples == nil {
		st.quotaSamples = map[string]*probeQuotaSampleState{}
	}
	cal := st.calibration
	cal.Samples++
	cal.LastSampleAt = now

	deltas := map[string]int64{}
	for key, current := range tokensByKey {
		previous := st.lastTokens[key]
		if delta := current.Tokens.Total - previous.Tokens.Total; delta > 0 {
			deltas[key] = delta
		}
	}
	primed := st.tokensPrimed
	st.lastTokens = tokensByKey
	st.tokensPrimed = true
	st.dirty = true

	if !primed {
		// Baseline only: without a previous counter every delta would be the
		// whole total since process start.
		for _, sample := range samples {
			st.quotaSamples[sample.key()] = sample.state(now)
		}
		return
	}

	contributors := map[string]map[string]struct{}{}
	for _, sample := range samples {
		key := sample.key()
		previous, seen := st.quotaSamples[key]
		st.quotaSamples[key] = sample.state(now)
		if !seen || previous == nil {
			continue
		}
		rowKey := sample.Tier + "|" + sample.Family + "|" + sample.Window
		// Rows are only materialised once a sample actually contributes, so a
		// window that never yields evidence stays out of the payload.
		row := cal.Rows[rowKey]
		if previous.Reset != sample.Reset {
			// The window rolled over between samples: the fractions are not
			// comparable and the counter went back to full.
			if row != nil {
				row.SkippedResets++
			}
			continue
		}
		drop := previous.Fraction - sample.Fraction
		if drop <= 0 {
			continue
		}
		tokens := deltas[sample.Credential+"|"+sample.Family]
		if tokens <= 0 {
			if row != nil {
				row.SkippedResets++
			}
			continue
		}
		if row == nil {
			row = cal.row(rowKey)
		}
		dropPct := drop * 100
		row.TokensObserved += tokens
		row.FractionDropPct += dropPct
		if len(row.IntervalRatios) < probesCalibrationMaxRatios {
			row.IntervalRatios = append(row.IntervalRatios, float64(tokens)/dropPct)
		}
		row.Samples++
		set := contributors[rowKey]
		if set == nil {
			set = map[string]struct{}{}
			contributors[rowKey] = set
		}
		set[sample.Credential] = struct{}{}
	}
	for rowKey, set := range contributors {
		if row := cal.Rows[rowKey]; row != nil && len(set) > row.Credentials {
			row.Credentials = len(set)
		}
	}
}

// probeCredentialKeyCandidates returns the identifiers a usage record may have
// used for this credential: the auth file name, its stem and its email.
func probeCredentialKeyCandidates(file probeCredentialFile) []string {
	out := make([]string, 0, 3)
	base := strings.TrimSpace(file.Name)
	if base != "" {
		out = append(out, base)
		if stem := strings.TrimSuffix(base, filepath.Ext(base)); stem != base && stem != "" {
			out = append(out, stem)
		}
	}
	if email := strings.TrimSpace(file.Email); email != "" {
		out = append(out, email)
	}
	return out
}

// listProbeCredentialFiles reads the Antigravity auth files (the same set the
// quota collector probes) so credentials can be mapped to tiers.
func (s *Server) listProbeCredentialFiles() []probeCredentialFile {
	if s == nil || s.cfg == nil {
		return nil
	}
	dir := strings.TrimSpace(s.cfg.AuthDir)
	if strings.HasPrefix(dir, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, strings.TrimPrefix(dir, "~"))
		}
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Clean(dir), "*.json"))
	if err != nil {
		return nil
	}
	out := make([]probeCredentialFile, 0, len(matches))
	for _, path := range matches {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var file probeCredentialFile
		if err := json.Unmarshal(raw, &file); err != nil {
			continue
		}
		if !strings.EqualFold(file.Type, "antigravity") || strings.TrimSpace(file.ProjectID) == "" || file.Disabled {
			continue
		}
		file.Name = filepath.Base(path)
		out = append(out, file)
	}
	return out
}

// probeCalibrationInputs builds the current quota sample and the token totals the
// sampler diffs against. Sampling is per credential: credentials sharing one
// upstream project drain their own quota windows, so each one gets its own
// sample and its own token attribution instead of a project-wide aggregate (a
// single dead credential of a shared project used to mask the rest).
func (s *Server) probeCalibrationInputs() ([]probeQuotaSample, map[string]probeBucket) {
	files := s.listProbeCredentialFiles()
	if len(files) == 0 {
		return nil, nil
	}
	totals := stationProbes.credentialTotals()
	samples := make([]probeQuotaSample, 0, len(files)*2)
	tokensByKey := make(map[string]probeBucket, len(files)*2)
	for _, file := range files {
		// The quota cache identifies credentials exactly the way the collector
		// does, so a sample reads the same entry the probe wrote.
		credentialKey := antigravityQuotaCredentialCacheKey(file.Name, file.Email)
		if credentialKey == "" {
			continue
		}
		// Usage records may identify a credential by file name, stem or email.
		tokens := map[string]int64{}
		for _, candidate := range probeCredentialKeyCandidates(file) {
			for _, family := range probeCalibrationFamilies {
				if bucket, ok := totals[candidate+"|"+family]; ok {
					tokens[family] += bucket.Tokens.Total
				}
			}
		}
		tier := normalizeProbeTier(probeTierForAuth(file.Name))
		for _, family := range probeCalibrationFamilies {
			// Key the token baseline per credential so it advances even for
			// credentials whose family has no readable quota bucket.
			tokensByKey[credentialKey+"|"+family] = probeBucket{Tokens: probeTokens{Total: tokens[family]}}
			fiveH, weekly, have := quotaStateForCredentialFamily(credentialKey, family)
			if !have {
				continue
			}
			windows := []struct {
				name string
				win  helps.AntigravityQuotaWindow
			}{
				{probesCalibrationFiveH, fiveH},
				{probesCalibrationWeekly, weekly},
			}
			for _, window := range windows {
				if !window.win.Exists {
					continue
				}
				reset := ""
				if !window.win.ResetTime.IsZero() {
					reset = window.win.ResetTime.UTC().Format(time.RFC3339)
				}
				samples = append(samples, probeQuotaSample{
					Credential: credentialKey,
					Tier:       tier,
					Family:     family,
					Window:     window.name,
					Fraction:   window.win.Remaining,
					Reset:      reset,
				})
			}
		}
	}
	return samples, tokensByKey
}

// sampleProbeCalibration takes one calibration sample from the live quota cache.
func (s *Server) sampleProbeCalibration() {
	samples, tokens := s.probeCalibrationInputs()
	if len(samples) == 0 && len(tokens) == 0 {
		return
	}
	stationProbes.sampleCalibration(samples, tokens, time.Now())
}

// startProbeCalibrationSampler starts the calibration ticker once per process.
func (s *Server) startProbeCalibrationSampler() {
	if s == nil {
		return
	}
	probeCalibrationOnce.Do(func() {
		go func() {
			// An early baseline sample, then one sample per quota refresh cycle.
			timer := time.NewTimer(probesQuotaSampleInterval / 3)
			defer timer.Stop()
			<-timer.C
			s.sampleProbeCalibration()

			ticker := time.NewTicker(probesQuotaSampleInterval)
			defer ticker.Stop()
			for range ticker.C {
				s.sampleProbeCalibration()
			}
		}()
		log.Infof("probes: quota calibration sampler started (every %s)", probesQuotaSampleInterval)
	})
}

var probeCalibrationOnce sync.Once

// probeCalibrationRowView is one published calibration row.
type probeCalibrationRowView struct {
	Tier   string `json:"tier"`
	Family string `json:"family"`
	Window string `json:"window"`
	// TokensPerPercent is the measured token cost of one percentage point of the
	// upstream window.
	TokensPerPercent float64 `json:"tokens_per_percent"`
	// TokensPerSuccess / TokensPerAttempt are the window averages used to turn
	// the token estimate into a call count.
	TokensPerSuccess    float64 `json:"tokens_per_success"`
	TokensPerAttempt    float64 `json:"tokens_per_attempt"`
	SuccessesPerPercent float64 `json:"successes_per_percent"`
	AttemptsPerPercent  float64 `json:"attempts_per_percent"`
	TokensObserved      int64   `json:"tokens_observed"`
	FractionDropPct     float64 `json:"fraction_drop_pct"`
	RatioP25            float64 `json:"ratio_p25"`
	RatioP75            float64 `json:"ratio_p75"`
	IntervalSamples     int     `json:"interval_samples"`
	Credentials         int     `json:"credentials"`
	SkippedResets       int     `json:"skipped_resets"`
}

type probeCalibrationView struct {
	SampleIntervalSeconds int                       `json:"sample_interval_seconds"`
	LastSampleAt          string                    `json:"last_sample_at"`
	Samples               int                       `json:"samples"`
	TrackedCredentials    int                       `json:"tracked_credentials"`
	Rows                  []probeCalibrationRowView `json:"rows"`
}

// probeQuantile returns the p-th quantile of a copy-free sorted view of values.
func probeQuantile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[len(sorted)-1]
	}
	idx := int(p * float64(len(sorted)-1))
	return sorted[idx]
}

// probeTierFamilyAverage returns the average tokens of one tier/family row of a
// window aggregate, split into per-success and per-attempt averages.
func probeTierFamilyAverage(window probeWindowView, tier, family string) (perSuccess, perAttempt float64) {
	key := tier + "|" + family
	for _, bucket := range window.TierFamilies {
		if bucket.Key != key {
			continue
		}
		if bucket.Success > 0 {
			perSuccess = float64(bucket.Tokens.Total) / float64(bucket.Success)
		}
		if bucket.Requests > 0 {
			perAttempt = float64(bucket.Tokens.Total) / float64(bucket.Requests)
		}
		return
	}
	return
}

// buildProbeCalibration publishes the learned calibration together with the
// window averages needed to convert tokens into call counts.
func buildProbeCalibration(store *probesStore, window probeWindowView) probeCalibrationView {
	view := probeCalibrationView{
		SampleIntervalSeconds: int(probesQuotaSampleInterval / time.Second),
		Rows:                  []probeCalibrationRowView{},
	}
	cal, tracked := store.calibrationSnapshot()
	view.TrackedCredentials = tracked
	if cal == nil {
		return view
	}
	view.Samples = cal.Samples
	if !cal.LastSampleAt.IsZero() {
		view.LastSampleAt = cal.LastSampleAt.Format(time.RFC3339)
	}
	keys := make([]string, 0, len(cal.Rows))
	for key := range cal.Rows {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		row := cal.Rows[key]
		if row == nil {
			continue
		}
		parts := strings.Split(key, "|")
		if len(parts) != 3 {
			continue
		}
		item := probeCalibrationRowView{
			Tier:            parts[0],
			Family:          parts[1],
			Window:          parts[2],
			TokensObserved:  row.TokensObserved,
			FractionDropPct: row.FractionDropPct,
			IntervalSamples: row.Samples,
			Credentials:     row.Credentials,
			SkippedResets:   row.SkippedResets,
		}
		if row.FractionDropPct > 0 {
			item.TokensPerPercent = float64(row.TokensObserved) / row.FractionDropPct
		}
		item.RatioP25 = probeQuantile(row.IntervalRatios, 0.25)
		item.RatioP75 = probeQuantile(row.IntervalRatios, 0.75)
		item.TokensPerSuccess, item.TokensPerAttempt = probeTierFamilyAverage(window, item.Tier, item.Family)
		if item.TokensPerSuccess > 0 {
			item.SuccessesPerPercent = item.TokensPerPercent / item.TokensPerSuccess
		}
		if item.TokensPerAttempt > 0 {
			item.AttemptsPerPercent = item.TokensPerPercent / item.TokensPerAttempt
		}
		view.Rows = append(view.Rows, item)
	}
	return view
}
