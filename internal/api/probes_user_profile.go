package api

import (
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
)

// Per-user usage profile: the probes payload answers "how much traffic does the
// station serve", this file answers "who uses it, and how much of it comes from
// pro-tier accounts". The unit of analysis is the Discord user, not the
// credential: requests are attributed to the owner of the API key they were
// made with, so a user with several credentials is counted once.
//
// The data is folded into the same store, under the same lock and the same daily
// pruning/flush cycle as the rest of the probe ledger, straight from the usage
// records the endpoint already consumes: no extra ledger scan, no poller. Days
// are UTC here (the panel renders plain dates and the trailing window must be
// the complete, finished days), unlike the Beijing-keyed traffic buckets of the
// rest of the payload.

const (
	probeUserProfileDayLayout = "2006-01-02"

	// probeUserUnattributedKey buckets the ledger rows whose API key is not in
	// the gateway user registry (rotated or revoked keys). Discord ids are
	// numeric, so this sentinel cannot collide with a real user.
	probeUserUnattributedKey = "unattributed"

	// probeUserProfileRecentMinutes is the trailing steady-state window of the
	// recent block. A fixed hour stays readable even while a retry storm or a
	// rerun of a long conversation distorts the multi-day averages.
	probeUserProfileRecentMinutes = 60

	// probeRecentRetentionMinutes bounds the in-memory minute buckets that back
	// the recent block. They are intentionally not persisted: a restart simply
	// has no recent block until traffic arrives again.
	probeRecentRetentionMinutes = 180

	// probeUserProfileDayStartGrace is how far past UTC midnight the first
	// request of a day may arrive and still let that day count as complete.
	// Without it, the day the ledger started mid-way through would be folded
	// into every per-day average at a fraction of its real length.
	probeUserProfileDayStartGrace = 5 * time.Minute
)

// probeUserProfilePaidTiers is the account_type allow-list that makes a user a
// pro-segment user. A user holding any credential of another type counts as
// free, and a user without credentials counts as none.
var probeUserProfilePaidTiers = map[string]struct{}{
	"pro":           {},
	"elite":         {},
	"pro-tier":      {},
	"g1-pro-tier":   {},
	"g1-elite-tier": {},
	"g1-plus-tier":  {},
}

// probeUserBucket counts one user's requests and successes on one UTC day (or in
// one minute window).
type probeUserBucket struct {
	Requests int64 `json:"requests"`
	Success  int64 `json:"success"`
}

// probeUserDay is one UTC calendar day of per-user station traffic, keyed by
// Discord user id (plus the unattributed bucket).
type probeUserDay struct {
	Date string `json:"date"`
	// FirstUnix is the earliest request timestamp seen for this day.
	FirstUnix int64                      `json:"first_unix"`
	Users     map[string]probeUserBucket `json:"users"`
}

// observeUserProfileLocked folds one live usage record into the per-user daily
// buckets and the trailing recent window. Callers must hold st.mu.
func (st *probesStore) observeUserProfileLocked(apiKey string, at time.Time, success bool) {
	user, unix, ok := st.observeUserDayLocked(apiKey, at, success)
	if !ok {
		return
	}
	st.observeRecentLocked(user, unix, success)
}

// observeUserDayLocked folds one record into the per-user bucket of its UTC day
// and reports the resolved user and timestamp. Callers must hold st.mu.
func (st *probesStore) observeUserDayLocked(apiKey string, at time.Time, success bool) (string, int64, bool) {
	if st == nil {
		return "", 0, false
	}
	utc := at.UTC()
	date := utc.Format(probeUserProfileDayLayout)
	if st.userDays == nil {
		st.userDays = map[string]*probeUserDay{}
	}
	day := st.userDays[date]
	if day == nil {
		day = &probeUserDay{Date: date, Users: map[string]probeUserBucket{}}
		st.userDays[date] = day
	}
	unix := utc.Unix()
	if day.FirstUnix == 0 || unix < day.FirstUnix {
		day.FirstUnix = unix
	}
	// Unknown keys are counted, not dropped: the operator must be able to see
	// how much traffic a rotated or revoked key still generates.
	user := logging.DiscordUserIDForKey(apiKey)
	if user == "" {
		user = probeUserUnattributedKey
	}
	bucket := day.Users[user]
	bucket.Requests++
	if success {
		bucket.Success++
	}
	day.Users[user] = bucket
	return user, unix, true
}

// heldUserProfileDays snapshots the UTC days the store already recorded, in the
// durable store or in this process. A replay uses it to decide once, up front,
// which days it may fill: deciding per row would stop a day after its first row
// and silently truncate it to a single request.
func (st *probesStore) heldUserProfileDays() map[string]struct{} {
	out := map[string]struct{}{}
	if st == nil {
		return out
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	for date := range st.userDays {
		out[date] = struct{}{}
	}
	return out
}

// appendUserProfileRow folds one replayed ledger row into the per-user daily
// buckets. The caller must have established that the row's day is not already
// recorded, so a replay never double-counts a day the live observer owns. The
// trailing recent window is deliberately not fed: it stays a live measurement.
func (st *probesStore) appendUserProfileRow(apiKey string, at time.Time, success bool) bool {
	if st == nil || at.IsZero() {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if _, _, ok := st.observeUserDayLocked(apiKey, at, success); !ok {
		return false
	}
	st.dirty = true
	st.ensureFlusherLocked()
	return true
}

// observeRecentLocked maintains the rolling minute buckets and the last-seen
// stamp per user that back the recent block. Callers must hold st.mu.
func (st *probesStore) observeRecentLocked(user string, unix int64, success bool) {
	minute := unix / 60
	if st.recentMinutes == nil {
		st.recentMinutes = map[int64]*probeUserBucket{}
	}
	bucket := st.recentMinutes[minute]
	if bucket == nil {
		bucket = &probeUserBucket{}
		st.recentMinutes[minute] = bucket
		// A new minute is the natural moment to drop expired history, so the
		// sweep cost is paid once a minute instead of once per request.
		st.pruneRecentLocked(minute)
	}
	bucket.Requests++
	if success {
		bucket.Success++
	}
	if user != "" && user != probeUserUnattributedKey {
		if st.recentUsers == nil {
			st.recentUsers = map[string]int64{}
		}
		if unix > st.recentUsers[user] {
			st.recentUsers[user] = unix
		}
	}
}

// pruneRecentLocked drops recent-window state that fell out of the retention
// horizon. Callers must hold st.mu.
func (st *probesStore) pruneRecentLocked(nowMinute int64) {
	cutoff := nowMinute - probeRecentRetentionMinutes
	for minute := range st.recentMinutes {
		if minute < cutoff {
			delete(st.recentMinutes, minute)
		}
	}
	cutoffUnix := cutoff * 60
	for user, last := range st.recentUsers {
		if last < cutoffUnix {
			delete(st.recentUsers, user)
		}
	}
}

// probeUserProfileInputs is the lock-free copy of the per-user state the view
// builder works on.
type probeUserProfileInputs struct {
	Days          map[string]*probeUserDay
	RecentMinutes map[int64]probeUserBucket
	RecentUsers   map[string]int64
}

// snapshotUserProfileInputs copies the per-user state so the payload can be
// assembled without holding the store lock while the user registries are read.
func (st *probesStore) snapshotUserProfileInputs() probeUserProfileInputs {
	out := probeUserProfileInputs{}
	if st == nil {
		return out
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	out.Days = make(map[string]*probeUserDay, len(st.userDays))
	for date, day := range st.userDays {
		if day == nil {
			continue
		}
		users := make(map[string]probeUserBucket, len(day.Users))
		for user, bucket := range day.Users {
			users[user] = bucket
		}
		out.Days[date] = &probeUserDay{Date: day.Date, FirstUnix: day.FirstUnix, Users: users}
	}
	out.RecentMinutes = make(map[int64]probeUserBucket, len(st.recentMinutes))
	for minute, bucket := range st.recentMinutes {
		if bucket == nil {
			continue
		}
		out.RecentMinutes[minute] = *bucket
	}
	out.RecentUsers = make(map[string]int64, len(st.recentUsers))
	for user, last := range st.recentUsers {
		out.RecentUsers[user] = last
	}
	return out
}

// pruneUserDaysLocked drops per-user days beyond the retention window. Callers
// must hold st.mu.
func (st *probesStore) pruneUserDaysLocked(now time.Time) {
	cutoff := now.UTC().AddDate(0, 0, -probesRetentionDays).Format(probeUserProfileDayLayout)
	for date := range st.userDays {
		if date < cutoff {
			delete(st.userDays, date)
			st.dirty = true
		}
	}
}

// normalizeUserDays repairs days restored from disk or written by an older
// build.
func normalizeUserDays(days map[string]*probeUserDay) {
	for date, day := range days {
		if day == nil {
			delete(days, date)
			continue
		}
		if day.Date == "" {
			day.Date = date
		}
		if day.Users == nil {
			day.Users = map[string]probeUserBucket{}
		}
	}
}

// probeUserSegmentView is one credential-tier segment of the active user base.
type probeUserSegmentView struct {
	Key                      string  `json:"key"`
	Users                    int     `json:"users"`
	ActiveUsersPerDay        float64 `json:"active_users_per_day"`
	Requests                 int64   `json:"requests"`
	Success                  int64   `json:"success"`
	RequestsPerUserDay       float64 `json:"requests_per_user_day"`
	MedianRequestsPerUserDay float64 `json:"median_requests_per_user_day"`
	SuccessPerUserDay        float64 `json:"success_per_user_day"`
}

// probeUserAllView is the whole active user base, independent of segments.
type probeUserAllView struct {
	Users                        int     `json:"users"`
	Requests                     int64   `json:"requests"`
	RequestsPerUserDay           float64 `json:"requests_per_user_day"`
	MedianRequestsPerUserDay     float64 `json:"median_requests_per_user_day"`
	RequestsPerRegisteredUserDay float64 `json:"requests_per_registered_user_day"`
}

// probeUserCredentialsView audits how the segments were derived: it is the raw
// registry histogram plus the credential spread per holder.
type probeUserCredentialsView struct {
	Holders          int            `json:"holders"`
	WithMultiple     int            `json:"with_multiple"`
	MaxPerHolder     int            `json:"max_per_holder"`
	MixedTierHolders int            `json:"mixed_tier_holders"`
	Tiers            map[string]int `json:"tiers"`
}

// probeUserRecentView is the trailing steady-state window: a fixed number of
// minutes up to now, all users, unaffected by the multi-day window's retry
// storms.
type probeUserRecentView struct {
	WindowMinutes       int     `json:"window_minutes"`
	Requests            int64   `json:"requests"`
	Success             int64   `json:"success"`
	SuccessRate         float64 `json:"success_rate"`
	ActiveUsers         int     `json:"active_users"`
	RequestsPerUserHour float64 `json:"requests_per_user_hour"`
	SuccessPerUserHour  float64 `json:"success_per_user_hour"`
}

// probeUserProfileView is the panel's per-user usage profile.
type probeUserProfileView struct {
	GeneratedAt          string                   `json:"generated_at"`
	WindowDays           int                      `json:"window_days"`
	Days                 []string                 `json:"days"`
	RegisteredUsers      int                      `json:"registered_users"`
	AttributedRequests   int64                    `json:"attributed_requests"`
	UnattributedRequests int64                    `json:"unattributed_requests"`
	ActiveUsers          int                      `json:"active_users"`
	ActiveUsersPerDay    float64                  `json:"active_users_per_day"`
	Segments             []probeUserSegmentView   `json:"segments"`
	All                  probeUserAllView         `json:"all"`
	Credentials          probeUserCredentialsView `json:"credentials"`
	Recent               *probeUserRecentView     `json:"recent,omitempty"`
}

// buildProbeUserProfile assembles the per-user profile from the store's per-user
// daily buckets and the gateway's registries.
func buildProbeUserProfile(windowDays int, now time.Time) probeUserProfileView {
	inputs := stationProbes.snapshotUserProfileInputs()
	view := probeUserProfileView{
		GeneratedAt: now.UTC().Format(time.RFC3339),
		Days:        probeUserProfileDays(inputs.Days, windowDays, now),
		Segments:    make([]probeUserSegmentView, 0, len(probeUserSegmentKeys)),
		Credentials: probeUserCredentialsView{Tiers: map[string]int{}},
	}
	view.WindowDays = len(view.Days)

	segments, userRequests := probeUserProfileSegments(inputs.Days, view.Days)
	view.Segments = segments
	perUserAll := make([]float64, 0, len(userRequests))
	for _, requests := range userRequests {
		view.AttributedRequests += requests
		perUserAll = append(perUserAll, float64(requests))
	}
	view.ActiveUsers = len(userRequests)

	registered := len(logging.ListUserKeyIdentities())
	view.RegisteredUsers = registered
	view.All = probeUserAllView{
		Users:                        view.ActiveUsers,
		Requests:                     view.AttributedRequests,
		RequestsPerUserDay:           probeUserRate(view.AttributedRequests, view.ActiveUsers, view.WindowDays),
		MedianRequestsPerUserDay:     probeUserMedianPerDay(perUserAll, view.WindowDays),
		RequestsPerRegisteredUserDay: probeUserRate(view.AttributedRequests, registered, view.WindowDays),
	}
	daysPerDay := probeUserPerDay(probeUsersPerDay(inputs.Days, view.Days))
	view.ActiveUsersPerDay = probeUserRound1(probeUserRatio(daysPerDay, int64(view.WindowDays)))
	view.UnattributedRequests = probeUserUnattributed(inputs.Days, view.Days)
	view.Credentials = probeUserCredentials()
	view.Recent = probeUserRecent(inputs, now)
	return view
}

// probeUserProfileDays returns the days the profile is computed over: the days
// the source actually covers, inside the requested window and below the in-flight
// day. A day is covered when the ledger has rows for it, so the range starts at
// the ledger's own first day, and a day in the middle with no rows at all is not
// a data point and is left out. The panel divides every per-day figure by
// len(days), so listing uncovered days would silently deflate them.
func probeUserProfileDays(days map[string]*probeUserDay, windowDays int, now time.Time) []string {
	if windowDays <= 0 {
		windowDays = probesDefaultWindowDays
	}
	if windowDays > probesRetentionDays {
		windowDays = probesRetentionDays
	}
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	oldest := ""
	for date := range days {
		if oldest == "" || date < oldest {
			oldest = date
		}
	}
	start := today.AddDate(0, 0, -windowDays)
	if oldest != "" {
		if parsed, err := time.Parse(probeUserProfileDayLayout, oldest); err == nil && parsed.After(start) {
			start = parsed
		}
	}
	// Only the ledger's own first day can be truncated: a day in the middle that
	// happens to start quietly is a complete day with a quiet morning, so it
	// stays in the window.
	if start.Format(probeUserProfileDayLayout) == oldest && probeUserDayIsPartial(days[oldest]) {
		start = start.AddDate(0, 0, 1)
	}
	out := make([]string, 0, windowDays)
	for day := start; day.Before(today); day = day.AddDate(0, 0, 1) {
		date := day.Format(probeUserProfileDayLayout)
		if counted := days[date]; counted == nil || len(counted.Users) == 0 {
			continue
		}
		out = append(out, date)
	}
	return out
}

// probeUserDayIsPartial reports whether a day's ledger coverage starts well
// after midnight UTC.
func probeUserDayIsPartial(day *probeUserDay) bool {
	if day == nil || day.FirstUnix <= 0 {
		return false
	}
	first := time.Unix(day.FirstUnix, 0).UTC()
	start := time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, time.UTC)
	return first.Sub(start) > probeUserProfileDayStartGrace
}

// probeUserProfileSegments folds every user of the window into its credential
// segment and returns the per-segment rows plus the per-user request totals.
func probeUserProfileSegments(days map[string]*probeUserDay, window []string) ([]probeUserSegmentView, map[string]int64) {
	tiers := probeUserOwnerSegments()
	type agg struct {
		users        map[string]struct{}
		requests     int64
		success      int64
		activePerDay int64
	}
	aggs := map[string]*agg{}
	for _, key := range probeUserSegmentKeys {
		aggs[key] = &agg{users: map[string]struct{}{}}
	}
	userRequests := map[string]int64{}
	userSegment := map[string]string{}
	for _, date := range window {
		day := days[date]
		if day == nil {
			continue
		}
		for user, bucket := range day.Users {
			if user == probeUserUnattributedKey {
				continue
			}
			key := userSegment[user]
			if key == "" {
				key = tiers[user]
				if key == "" {
					key = probeUserSegmentNone
				}
				userSegment[user] = key
			}
			target := aggs[key]
			target.users[user] = struct{}{}
			target.requests += bucket.Requests
			target.success += bucket.Success
			target.activePerDay++
			userRequests[user] += bucket.Requests
		}
	}

	out := make([]probeUserSegmentView, 0, len(probeUserSegmentKeys))
	for _, key := range probeUserSegmentKeys {
		target := aggs[key]
		perUser := make([]float64, 0, len(target.users))
		for user := range target.users {
			perUser = append(perUser, float64(userRequests[user]))
		}
		out = append(out, probeUserSegmentView{
			Key:                      key,
			Users:                    len(target.users),
			ActiveUsersPerDay:        probeUserRound1(probeUserRatio(target.activePerDay, int64(len(window)))),
			Requests:                 target.requests,
			Success:                  target.success,
			RequestsPerUserDay:       probeUserRate(target.requests, len(target.users), len(window)),
			MedianRequestsPerUserDay: probeUserMedianPerDay(perUser, len(window)),
			SuccessPerUserDay:        probeUserRate(target.success, len(target.users), len(window)),
		})
	}
	return out, userRequests
}

// probeUserSegmentKeys is the fixed segment order the panel renders.
var probeUserSegmentKeys = []string{probeUserSegmentNone, probeUserSegmentFree, probeUserSegmentPro}

const (
	probeUserSegmentNone = "none"
	probeUserSegmentFree = "free"
	probeUserSegmentPro  = "pro"
)

// probeUserOwnerSegments classifies every credentialed Discord user by the BEST
// credential they hold: pro when any credential is paid, otherwise free. Users
// without credentials are absent and fall back to the none segment.
func probeUserOwnerSegments() map[string]string {
	summaries, _ := logging.ListUserCredentialSummaries()
	out := make(map[string]string, len(summaries))
	for _, summary := range summaries {
		paid := false
		for _, accountType := range summary.AccountTypes {
			if _, ok := probeUserProfilePaidTiers[strings.ToLower(strings.TrimSpace(accountType))]; ok {
				paid = true
				break
			}
		}
		if paid {
			out[summary.OwnerID] = probeUserSegmentPro
			continue
		}
		out[summary.OwnerID] = probeUserSegmentFree
	}
	return out
}

// probeUserCredentials audits the credential registry the segments are derived
// from.
func probeUserCredentials() probeUserCredentialsView {
	summaries, tiers := logging.ListUserCredentialSummaries()
	view := probeUserCredentialsView{Holders: len(summaries), Tiers: map[string]int{}}
	for _, summary := range summaries {
		if len(summary.AccountTypes) > 1 {
			view.WithMultiple++
		}
		if len(summary.AccountTypes) > view.MaxPerHolder {
			view.MaxPerHolder = len(summary.AccountTypes)
		}
		paid, free := false, false
		for _, accountType := range summary.AccountTypes {
			if _, ok := probeUserProfilePaidTiers[strings.ToLower(strings.TrimSpace(accountType))]; ok {
				paid = true
				continue
			}
			free = true
		}
		if paid && free {
			view.MixedTierHolders++
		}
	}
	for accountType, count := range tiers {
		key := strings.ToLower(strings.TrimSpace(accountType))
		if key == "" {
			key = "unknown"
		}
		view.Tiers[key] += count
	}
	return view
}

// probeUsersPerDay counts distinct users per day across the window.
func probeUsersPerDay(days map[string]*probeUserDay, window []string) map[string]int {
	out := make(map[string]int, len(window))
	for _, date := range window {
		day := days[date]
		if day == nil {
			continue
		}
		count := 0
		for user := range day.Users {
			if user == probeUserUnattributedKey {
				continue
			}
			count++
		}
		out[date] = count
	}
	return out
}

// probeUserPerDay sums the per-day distinct-user counts, i.e. the numerator of
// active_users_per_day.
func probeUserPerDay(counts map[string]int) int64 {
	var total int64
	for _, count := range counts {
		total += int64(count)
	}
	return total
}

// probeUserUnattributed counts the rows in the window that could not be mapped
// to a user.
func probeUserUnattributed(days map[string]*probeUserDay, window []string) int64 {
	var total int64
	for _, date := range window {
		day := days[date]
		if day == nil {
			continue
		}
		total += day.Users[probeUserUnattributedKey].Requests
	}
	return total
}

// probeUserRecent builds the trailing steady-state block. It is omitted when the
// window holds no traffic (e.g. right after a restart).
func probeUserRecent(inputs probeUserProfileInputs, now time.Time) *probeUserRecentView {
	cutoff := now.UTC().Unix() - probeUserProfileRecentMinutes*60
	var requests, success int64
	for minute, bucket := range inputs.RecentMinutes {
		if minute*60 < cutoff {
			continue
		}
		requests += bucket.Requests
		success += bucket.Success
	}
	if requests == 0 {
		return nil
	}
	active := 0
	for _, last := range inputs.RecentUsers {
		if last >= cutoff {
			active++
		}
	}
	view := &probeUserRecentView{
		WindowMinutes: probeUserProfileRecentMinutes,
		Requests:      requests,
		Success:       success,
		SuccessRate:   probeUserRound3(probeUserRatio(success, requests)),
		ActiveUsers:   active,
	}
	view.RequestsPerUserHour = probeUserRound1(probeUserRatio(requests, int64(active)))
	view.SuccessPerUserHour = probeUserRound1(probeUserRatio(success, int64(active)))
	return view
}

// probeUserRate divides requests by users and days, returning 0 when either
// denominator is empty.
func probeUserRate(requests int64, users, days int) float64 {
	if users <= 0 || days <= 0 {
		return 0
	}
	return probeUserRound2(float64(requests) / float64(users) / float64(days))
}

// probeUserMedianPerDay is the median of the per-user request counts, converted
// to a per-day rate.
func probeUserMedianPerDay(perUser []float64, days int) float64 {
	if len(perUser) == 0 || days <= 0 {
		return 0
	}
	values := append([]float64(nil), perUser...)
	sort.Float64s(values)
	mid := len(values) / 2
	median := values[mid]
	if len(values)%2 == 0 {
		median = (values[mid-1] + values[mid]) / 2
	}
	return probeUserRound2(median / float64(days))
}

// probeUserRatio is a division that tolerates an empty denominator.
func probeUserRatio(numerator, denominator int64) float64 {
	if denominator <= 0 {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

func probeUserRound1(value float64) float64 { return probeUserRound(value, 1) }
func probeUserRound2(value float64) float64 { return probeUserRound(value, 2) }
func probeUserRound3(value float64) float64 { return probeUserRound(value, 3) }

// probeUserRound keeps the payload readable and stable for the panel.
func probeUserRound(value float64, digits int) float64 {
	scale := 1.0
	for i := 0; i < digits; i++ {
		scale *= 10
	}
	return float64(int64(value*scale+probeUserRoundSign(value)*0.5)) / scale
}

func probeUserRoundSign(value float64) float64 {
	if value < 0 {
		return -1
	}
	return 1
}
