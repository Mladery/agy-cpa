package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

// profileTestNow is a fixed instant whose UTC day is 2026-09-11, so the complete
// days of a three-day window are 09-09 and 09-10.
var profileTestNow = time.Date(2026, 9, 11, 4, 0, 0, 0, time.UTC)

// configureProfileRegistries points both gateway registries at temporary files.
// keyByUser maps a Discord id to the API key the gateway registered for it; creds
// maps a credential registry key (file name, path or email) to its JSON body.
func configureProfileRegistries(t *testing.T, keyByUser map[string]string, creds map[string]string) {
	t.Helper()
	keys := map[string]map[string]string{}
	for userID, key := range keyByUser {
		keys[userID] = map[string]string{"key": key, "username": "user-" + userID}
	}
	keysJSON, err := json.Marshal(keys)
	if err != nil {
		t.Fatalf("encode user keys: %v", err)
	}
	keysPath := filepath.Join(t.TempDir(), "user-keys.json")
	if err := os.WriteFile(keysPath, keysJSON, 0o600); err != nil {
		t.Fatalf("write user keys: %v", err)
	}
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })

	registry := map[string]map[string]any{}
	for name, body := range creds {
		var entry map[string]any
		if err := json.Unmarshal([]byte(body), &entry); err != nil {
			t.Fatalf("bad credential fixture %q: %v", name, err)
		}
		registry[name] = entry
	}
	credsJSON, err := json.Marshal(registry)
	if err != nil {
		t.Fatalf("encode user creds: %v", err)
	}
	credsPath := filepath.Join(t.TempDir(), "user-creds.json")
	if err := os.WriteFile(credsPath, credsJSON, 0o600); err != nil {
		t.Fatalf("write user creds: %v", err)
	}
	logging.ConfigureUserCredsFile(credsPath)
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })
}

// resetProfileStore clears the global probe store and restores it afterwards.
//
// The clock is frozen at profileTestNow for the whole test: loadLocked() drops
// days older than probesRetentionDays measured against nowFunc(), so fixtures
// written relative to profileTestNow would be discarded on every reload once
// the wall clock drifts more than 31 days past it. Tests that rebuild a store
// by hand must pass the same clock (see probes_test.go / probes_calibration_test.go).
func resetProfileStore(t *testing.T) *probesStore {
	t.Helper()
	t.Setenv(probesFileEnv, filepath.Join(t.TempDir(), "probes.json"))
	previous := stationProbes.now
	stationProbes.now = func() time.Time { return profileTestNow }
	stationProbes.reset()
	t.Cleanup(func() {
		stationProbes.reset()
		stationProbes.now = previous
	})
	return stationProbes
}

// observeProfileRequest records one request for the given API key.
func observeProfileRequest(store *probesStore, apiKey string, at time.Time, success bool) {
	store.observe(coreusage.Record{
		Model:       "gemini-3.7-flash-high",
		Provider:    "antigravity",
		APIKey:      apiKey,
		RequestedAt: at,
		Detail:      coreusage.Detail{InputTokens: 100, OutputTokens: 50, TotalTokens: 150},
		Failed:      !success,
	})
}

// profileDayStart is the first request of a ledged day: just after UTC midnight,
// i.e. a day the window must count as complete.
func profileDayStart(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 30, 0, time.UTC)
}

func profileSegment(t *testing.T, view probeUserProfileView, key string) probeUserSegmentView {
	t.Helper()
	for _, segment := range view.Segments {
		if segment.Key == key {
			return segment
		}
	}
	t.Fatalf("segment %q missing from %+v", key, view.Segments)
	return probeUserSegmentView{}
}

// A user is classified by the best credential they hold and counted once, even
// when several credentials (of different tiers) are bound to them.
func TestProbeUserProfileBestCredentialWins(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{
			"111111111111111111": "sk-pro-user",
			"222222222222222222": "sk-free-user",
			"333333333333333333": "sk-no-cred-user",
		},
		map[string]string{
			"agy_pro.json":  `{"owner_id":"111111111111111111","account_type":"pro"}`,
			"agy_free.json": `{"owner_id":"111111111111111111","account_type":"free-tier"}`,
			"other.json":    `{"owner_id":"222222222222222222","account_type":"free-tier"}`,
		})

	for _, day := range []time.Time{
		profileDayStart(2026, 9, 9),
		profileDayStart(2026, 9, 10),
	} {
		observeProfileRequest(store, "sk-pro-user", day, true)
		observeProfileRequest(store, "sk-pro-user", day.Add(time.Minute), false)
		observeProfileRequest(store, "sk-pro-user", day.Add(2*time.Minute), true)
		observeProfileRequest(store, "sk-free-user", day, true)
		observeProfileRequest(store, "sk-no-cred-user", day, false)
	}

	view := buildProbeUserProfile(3, profileTestNow)
	if view.WindowDays != 2 {
		t.Fatalf("window_days = %d, want 2 (09-08 is partial, 09-11 is incomplete)", view.WindowDays)
	}
	if view.ActiveUsers != 3 {
		t.Fatalf("active_users = %d, want 3", view.ActiveUsers)
	}

	pro := profileSegment(t, view, "pro")
	if pro.Users != 1 || pro.Requests != 6 || pro.Success != 4 {
		t.Fatalf("pro segment = %+v, want one user with 6 requests / 4 successes", pro)
	}
	if pro.RequestsPerUserDay != 3 || pro.SuccessPerUserDay != 2 {
		t.Fatalf("pro per-day rates = %v / %v, want 3 / 2", pro.RequestsPerUserDay, pro.SuccessPerUserDay)
	}
	free := profileSegment(t, view, "free")
	if free.Users != 1 || free.Requests != 2 {
		t.Fatalf("free segment = %+v, want one user with 2 requests", free)
	}
	none := profileSegment(t, view, "none")
	if none.Users != 1 || none.Requests != 2 {
		t.Fatalf("none segment = %+v, want one user with 2 requests", none)
	}
	// The pro user holds both a free and a pro credential: still exactly one
	// user, in exactly one segment.
	if pro.Users+free.Users+none.Users != view.ActiveUsers {
		t.Fatalf("segments double-count a user: %+v", view.Segments)
	}
	if view.AttributedRequests != 10 {
		t.Fatalf("attributed_requests = %d, want 10", view.AttributedRequests)
	}
	if view.ActiveUsersPerDay != 3 {
		t.Fatalf("active_users_per_day = %v, want 3", view.ActiveUsersPerDay)
	}
	if view.All.Requests != 10 || view.All.Users != 3 {
		t.Fatalf("all = %+v", view.All)
	}
	if view.RegisteredUsers != 3 {
		t.Fatalf("registered_users = %d, want 3", view.RegisteredUsers)
	}

	creds := view.Credentials
	if creds.Holders != 2 || creds.WithMultiple != 1 || creds.MaxPerHolder != 2 || creds.MixedTierHolders != 1 {
		t.Fatalf("credentials = %+v, want 2 holders / 1 multi / max 2 / 1 mixed", creds)
	}
	if creds.Tiers["pro"] != 1 || creds.Tiers["free-tier"] != 2 {
		t.Fatalf("tier histogram = %+v, want the raw registry types", creds.Tiers)
	}
}

// The window holds only complete days: the in-flight current day and the day the
// ledger started mid-way through are both excluded.
func TestProbeUserProfileExcludesPartialDays(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{"111111111111111111": "sk-user"},
		map[string]string{"agy.json": `{"owner_id":"111111111111111111","account_type":"pro"}`})

	ledgerStart := time.Date(2026, 9, 8, 15, 25, 0, 0, time.UTC) // partial first day
	observeProfileRequest(store, "sk-user", ledgerStart, true)
	observeProfileRequest(store, "sk-user", time.Date(2026, 9, 9, 8, 0, 0, 0, time.UTC), true)
	observeProfileRequest(store, "sk-user", time.Date(2026, 9, 10, 8, 0, 0, 0, time.UTC), true)
	observeProfileRequest(store, "sk-user", time.Date(2026, 9, 11, 1, 0, 0, 0, time.UTC), true) // current UTC day

	view := buildProbeUserProfile(5, profileTestNow)
	want := []string{"2026-09-09", "2026-09-10"}
	if len(view.Days) != len(want) {
		t.Fatalf("days = %v, want %v", view.Days, want)
	}
	for i, date := range want {
		if view.Days[i] != date {
			t.Fatalf("days = %v, want %v", view.Days, want)
		}
	}
	if view.WindowDays != 2 {
		t.Fatalf("window_days = %d, want 2", view.WindowDays)
	}
	// Only the two complete days count, so the rate is 1 request/user/day and not
	// the 0.5 a four-day window would report.
	if view.AttributedRequests != 2 {
		t.Fatalf("attributed_requests = %d, want the two complete days only", view.AttributedRequests)
	}
	if view.All.RequestsPerUserDay != 1 {
		t.Fatalf("requests_per_user_day = %v, want 1", view.All.RequestsPerUserDay)
	}
	// A day whose first request lands just after midnight is complete.
	grace := &probeUserDay{Date: "2026-09-09", FirstUnix: time.Date(2026, 9, 9, 0, 0, 30, 0, time.UTC).Unix()}
	if probeUserDayIsPartial(grace) {
		t.Fatalf("a day starting 30s after midnight must not count as partial")
	}
	late := &probeUserDay{Date: "2026-09-08", FirstUnix: ledgerStart.Unix()}
	if !probeUserDayIsPartial(late) {
		t.Fatalf("a day starting at 15:25 must count as partial")
	}
}

// The medians are computed per user, then converted to a per-day rate.
func TestProbeUserProfileMedians(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{
			"111111111111111111": "sk-a",
			"222222222222222222": "sk-b",
			"333333333333333333": "sk-c",
		},
		map[string]string{
			"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`,
			"b.json": `{"owner_id":"222222222222222222","account_type":"pro"}`,
			"c.json": `{"owner_id":"333333333333333333","account_type":"pro"}`,
		})

	day := profileDayStart(2026, 9, 10)
	observeN := func(key string, count int) {
		for i := 0; i < count; i++ {
			observeProfileRequest(store, key, day.Add(time.Duration(i)*time.Second), true)
		}
	}
	observeN("sk-a", 4)
	observeN("sk-b", 10)
	observeN("sk-c", 100)

	view := buildProbeUserProfile(1, profileTestNow)
	if view.WindowDays != 1 {
		t.Fatalf("window_days = %d, want 1", view.WindowDays)
	}
	pro := profileSegment(t, view, "pro")
	if pro.Users != 3 || pro.Requests != 114 {
		t.Fatalf("pro segment = %+v", pro)
	}
	// Per-user requests per day: 4, 10, 100 -> median 10.
	if pro.MedianRequestsPerUserDay != 10 {
		t.Fatalf("median_requests_per_user_day = %v, want 10", pro.MedianRequestsPerUserDay)
	}
	if pro.RequestsPerUserDay != 38 {
		t.Fatalf("requests_per_user_day = %v, want 38", pro.RequestsPerUserDay)
	}

	// An even user count averages the two middle values.
	even := probeUserMedianPerDay([]float64{1, 2, 3, 4}, 2)
	if even != 1.25 {
		t.Fatalf("even median = %v, want (2+3)/2/2 = 1.25", even)
	}
	if got := probeUserMedianPerDay(nil, 3); got != 0 {
		t.Fatalf("empty median = %v, want 0", got)
	}
}

// Rows whose API key is not in the registry are reported, never silently dropped.
func TestProbeUserProfileCountsUnattributedRequests(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{"111111111111111111": "sk-known"},
		map[string]string{"a.json": `{"owner_id":"111111111111111111","account_type":"free-tier"}`})

	day := profileDayStart(2026, 9, 10)
	observeProfileRequest(store, "sk-known", day, true)
	observeProfileRequest(store, "sk-rotated-away", day, true)
	observeProfileRequest(store, "", day, false)

	view := buildProbeUserProfile(1, profileTestNow)
	if view.AttributedRequests != 1 {
		t.Fatalf("attributed_requests = %d, want 1", view.AttributedRequests)
	}
	if view.UnattributedRequests != 2 {
		t.Fatalf("unattributed_requests = %d, want 2 (unknown and empty keys)", view.UnattributedRequests)
	}
	if view.ActiveUsers != 1 {
		t.Fatalf("active_users = %d, want 1 (unattributed rows are not users)", view.ActiveUsers)
	}
	if view.All.Requests != 1 {
		t.Fatalf("all.requests = %d, want the attributed traffic only", view.All.Requests)
	}
}

// Credentials are joined to their owner by the registry entry itself, so the key
// form does not matter: numeric file name, a path, or an email-like name.
func TestProbeUserProfileClassifiesCredentialsByFileNameOrEmail(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{
			"111111111111111111": "sk-email",
			"222222222222222222": "sk-path",
		},
		map[string]string{
			"probe@example.com":                          `{"owner_id":"111111111111111111","account_type":"g1-plus-tier"}`,
			"/opt/cli-proxy-api/auths/nested/other.json": `{"owner_id":"222222222222222222","account_type":"free-tier"}`,
			"orphan.json":                                `{"owner_id":"","account_type":"pro"}`,
		})

	day := profileDayStart(2026, 9, 10)
	observeProfileRequest(store, "sk-email", day, true)
	observeProfileRequest(store, "sk-path", day, true)

	view := buildProbeUserProfile(1, profileTestNow)
	if got := profileSegment(t, view, "pro").Users; got != 1 {
		t.Fatalf("email-named pro credential not classified as pro (users=%d)", got)
	}
	if got := profileSegment(t, view, "free").Users; got != 1 {
		t.Fatalf("path-keyed free credential not classified as free (users=%d)", got)
	}
	// The ownerless credential cannot be attributed to a holder, but the raw
	// histogram still accounts for it: holders + orphans = the registry size.
	if view.Credentials.Holders != 2 || view.Credentials.Tiers["g1-plus-tier"] != 1 {
		t.Fatalf("credentials = %+v, want both holders and the raw tier", view.Credentials)
	}
	if view.Credentials.Tiers["pro"] != 1 || view.Credentials.Tiers["free-tier"] != 1 {
		t.Fatalf("tier histogram = %+v, want the ownerless credential counted too", view.Credentials.Tiers)
	}
	total := 0
	for _, count := range view.Credentials.Tiers {
		total += count
	}
	if total != 3 {
		t.Fatalf("tier histogram total = %d, want the 3 registry entries", total)
	}
}

// The recent block covers a trailing hour and ignores the earlier traffic.
func TestProbeUserProfileRecentWindow(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{
			"111111111111111111": "sk-a",
			"222222222222222222": "sk-b",
		},
		map[string]string{
			"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`,
			"b.json": `{"owner_id":"222222222222222222","account_type":"free-tier"}`,
		})

	now := profileTestNow
	observeProfileRequest(store, "sk-a", now.Add(-10*time.Minute), true)
	observeProfileRequest(store, "sk-a", now.Add(-20*time.Minute), false)
	observeProfileRequest(store, "sk-b", now.Add(-30*time.Minute), true)
	observeProfileRequest(store, "sk-b", now.Add(-3*time.Hour), true) // outside the hour

	view := buildProbeUserProfile(1, now)
	if view.Recent == nil {
		t.Fatalf("recent block missing")
	}
	recent := view.Recent
	if recent.WindowMinutes != 60 || recent.Requests != 3 || recent.Success != 2 {
		t.Fatalf("recent = %+v, want 3 requests / 2 successes in 60 minutes", recent)
	}
	if recent.ActiveUsers != 2 {
		t.Fatalf("recent.active_users = %d, want 2", recent.ActiveUsers)
	}
	if recent.SuccessRate != 0.667 {
		t.Fatalf("recent.success_rate = %v, want 0.667", recent.SuccessRate)
	}
	if recent.RequestsPerUserHour != 1.5 || recent.SuccessPerUserHour != 1 {
		t.Fatalf("recent per-user = %v / %v, want 1.5 / 1", recent.RequestsPerUserHour, recent.SuccessPerUserHour)
	}

	// With no traffic inside the hour the block is omitted entirely.
	empty := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{"111111111111111111": "sk-a"},
		map[string]string{"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`})
	observeProfileRequest(empty, "sk-a", now.Add(-5*time.Hour), true)
	if got := buildProbeUserProfile(1, now).Recent; got != nil {
		t.Fatalf("recent = %+v, want it omitted without traffic in the hour", got)
	}
}

// The per-user profile survives a flush/reload cycle.
func TestProbeUserProfilePersistsAcrossReload(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{"111111111111111111": "sk-a"},
		map[string]string{"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`})
	observeProfileRequest(store, "sk-a", time.Date(2026, 9, 10, 6, 0, 0, 0, time.UTC), true)
	store.flushNow()

	reloaded := &probesStore{now: func() time.Time { return profileTestNow }}
	inputs := reloaded.snapshotUserProfileInputs()
	day := inputs.Days["2026-09-10"]
	if day == nil {
		t.Fatalf("per-user day missing after reload: %+v", inputs.Days)
	}
	if bucket := day.Users["111111111111111111"]; bucket.Requests != 1 || bucket.Success != 1 {
		t.Fatalf("reloaded user bucket = %+v", bucket)
	}
}

// A fresh install (no traffic, no complete days of history) still produces a
// well-formed payload: no days, zeroed rates, and no NaN/Inf that would break
// the panel.
func TestProbeUserProfileEmptyStoreStaysFinite(t *testing.T) {
	resetProfileStore(t)
	configureProfileRegistries(t, nil, nil)

	view := buildProbeUserProfile(probesDefaultWindowDays, profileTestNow)
	// Days with no traffic behind them are not data points: listing them would
	// divide every per-day figure by days the ledger never covered.
	if view.WindowDays != 0 || len(view.Days) != 0 {
		t.Fatalf("window = %d days / %v, want none", view.WindowDays, view.Days)
	}
	if view.ActiveUsers != 0 || view.AttributedRequests != 0 || view.UnattributedRequests != 0 ||
		view.ActiveUsersPerDay != 0 || view.RegisteredUsers != 0 {
		t.Fatalf("counters = %+v, want zeroes", view)
	}
	if view.Recent != nil {
		t.Fatalf("recent = %+v, want it omitted without traffic", view.Recent)
	}
	if len(view.Segments) != 3 {
		t.Fatalf("segments = %+v, want the three empty rows", view.Segments)
	}
	for _, segment := range view.Segments {
		if segment.Users != 0 || segment.Requests != 0 || segment.RequestsPerUserDay != 0 ||
			segment.MedianRequestsPerUserDay != 0 || segment.SuccessPerUserDay != 0 ||
			segment.ActiveUsersPerDay != 0 {
			t.Fatalf("segment %q = %+v, want zeroes", segment.Key, segment)
		}
	}
	// json.Marshal rejects NaN and Inf, so a successful round trip proves the
	// payload stays numeric.
	if _, err := json.Marshal(view); err != nil {
		t.Fatalf("marshal empty profile: %v", err)
	}
}

// The JSON field names are the panel contract.
func TestProbeUserProfileJSONContract(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{"111111111111111111": "sk-a"},
		map[string]string{"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`})
	now := profileTestNow
	observeProfileRequest(store, "sk-a", time.Date(2026, 9, 10, 6, 0, 0, 0, time.UTC), true)
	observeProfileRequest(store, "sk-a", now.Add(-5*time.Minute), true)

	raw, err := json.Marshal(buildProbeUserProfile(2, now))
	if err != nil {
		t.Fatalf("marshal profile: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal profile: %v", err)
	}
	requireKeys := func(label string, obj map[string]any, keys ...string) {
		t.Helper()
		for _, key := range keys {
			if _, ok := obj[key]; !ok {
				t.Fatalf("%s is missing %q: %v", label, key, obj)
			}
		}
	}
	requireKeys("user_profile", payload,
		"generated_at", "window_days", "days", "registered_users", "attributed_requests",
		"unattributed_requests", "active_users", "active_users_per_day", "segments", "all",
		"credentials", "recent")
	segments, ok := payload["segments"].([]any)
	if !ok || len(segments) != 3 {
		t.Fatalf("segments = %v, want the three segment rows", payload["segments"])
	}
	first, _ := segments[0].(map[string]any)
	requireKeys("segments[0]", first,
		"key", "users", "active_users_per_day", "requests", "success",
		"requests_per_user_day", "median_requests_per_user_day", "success_per_user_day")
	all, _ := payload["all"].(map[string]any)
	requireKeys("all", all,
		"users", "requests", "requests_per_user_day", "median_requests_per_user_day",
		"requests_per_registered_user_day")
	creds, _ := payload["credentials"].(map[string]any)
	requireKeys("credentials", creds, "holders", "with_multiple", "max_per_holder", "mixed_tier_holders", "tiers")
	recent, _ := payload["recent"].(map[string]any)
	requireKeys("recent", recent,
		"window_minutes", "requests", "success", "success_rate", "active_users",
		"requests_per_user_hour", "success_per_user_hour")

	// The segment order is fixed for the panel.
	for i, want := range []string{"none", "free", "pro"} {
		row, _ := segments[i].(map[string]any)
		if row["key"] != want {
			t.Fatalf("segment %d = %v, want %q", i, row["key"], want)
		}
	}
}
