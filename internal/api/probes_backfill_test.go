package api

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ledgerLine renders one sink-shaped ledger row, including the fields the
// backfill does not need, so the fixtures match what the gateway writes.
func ledgerLine(at time.Time, apiKey, model string, failed bool) string {
	return fmt.Sprintf(
		`{"ts":%q,"api_key":%q,"discord":"someone","provider":"antigravity",`+
			`"executor_type":"GeminiExecutor","model":%q,"alias":%q,"auth_id":"gemini-interactions:apikey:abc",`+
			`"auth_type":"apikey","input_tokens":10,"output_tokens":5,"total_tokens":15,"failed":%t,"latency_ms":120}`,
		at.UTC().Format(time.RFC3339Nano), apiKey, model, model, failed)
}

// writeLedger writes a ledger file and returns its path.
func writeLedger(t *testing.T, name string, lines []string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	body := strings.Join(lines, "\n")
	if len(lines) > 0 {
		body += "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write ledger: %v", err)
	}
	return path
}

// profileBackfillFixture is two complete ledger days (09-06, 09-08) around a gap
// day (09-07) plus rows that must never be replayed: the partial first day
// (09-05), the in-flight day (09-11) and a row far outside the window (08-01).
func profileBackfillFixture(t *testing.T) string {
	t.Helper()
	lines := []string{
		ledgerLine(time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC), "sk-ancient", "gemini-3.7-flash", false),
		ledgerLine(time.Date(2026, 9, 5, 18, 0, 0, 0, time.UTC), "sk-a", "gemini-3.7-flash", false),
		// 09-06 is complete: sk-a is served twice (once failed) and sk-b once.
		ledgerLine(profileDayStart(2026, 9, 6), "sk-a", "gemini-3.7-flash", false),
		ledgerLine(time.Date(2026, 9, 6, 1, 0, 0, 0, time.UTC), "sk-b", "gemini-3.7-flash", false),
		ledgerLine(time.Date(2026, 9, 6, 2, 0, 0, 0, time.UTC), "sk-a", "gemini-3.7-flash", true),
		// 09-07 has no rows at all: a gap, not a data point.
		ledgerLine(profileDayStart(2026, 9, 8), "sk-a", "gemini-3.7-flash", false),
		ledgerLine(time.Date(2026, 9, 8, 5, 0, 0, 0, time.UTC), "sk-b", "gemini-3.7-flash", false),
		ledgerLine(time.Date(2026, 9, 8, 6, 0, 0, 0, time.UTC), "sk-rotated", "gemini-3.7-flash", false),
		// 09-11 is the in-flight day and must stay with the live observer.
		ledgerLine(time.Date(2026, 9, 11, 1, 0, 0, 0, time.UTC), "sk-a", "gemini-3.7-flash", true),
	}
	return writeLedger(t, "usage.jsonl", lines)
}

// The replay fills the days the store is missing and leaves everything else,
// including the in-flight day and out-of-window rows, alone.
func TestProbeBackfillReplaysLedgerDays(t *testing.T) {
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

	ledger := profileBackfillFixture(t)
	stats := replayProbeUserProfileLedger([]string{ledger}, profileTestNow, 7, probeBackfillLineBudget)
	if stats.Files != 1 || stats.Rows != 7 {
		t.Fatalf("stats = %+v, want 1 file and the 7 in-window complete-day rows", stats)
	}
	// The ancient row and the in-flight 09-11 row are out of range. 09-05 is in
	// range and is replayed, then dropped from the window as a truncated day.
	if stats.OutOfRange != 2 {
		t.Fatalf("out-of-range rows = %d, want the 08-01 and 09-11 rows", stats.OutOfRange)
	}
	if stats.Unparsable != 0 || stats.HeldDays != 0 {
		t.Fatalf("stats = %+v, want a clean replay", stats)
	}

	view := buildProbeUserProfile(7, profileTestNow)
	// 09-05 is the ledger's truncated first day and 09-07 has no rows at all, so
	// the window holds only the two days that are both complete and covered.
	wantDays := []string{"2026-09-06", "2026-09-08"}
	if fmt.Sprint(view.Days) != fmt.Sprint(wantDays) {
		t.Fatalf("days = %v, want %v", view.Days, wantDays)
	}
	if view.WindowDays != 2 {
		t.Fatalf("window_days = %d, want 2 (the days with data)", view.WindowDays)
	}
	if view.RegisteredUsers != 2 || view.ActiveUsers != 2 {
		t.Fatalf("registered/active = %d/%d, want 2/2", view.RegisteredUsers, view.ActiveUsers)
	}
	pro := profileSegment(t, view, "pro")
	free := profileSegment(t, view, "free")
	if pro.Users != 1 || pro.Requests != 3 || pro.Success != 2 {
		t.Fatalf("pro segment = %+v, want user sk-a with 3 requests / 2 successes", pro)
	}
	if free.Users != 1 || free.Requests != 2 {
		t.Fatalf("free segment = %+v, want user sk-b with 2 requests", free)
	}
	if view.AttributedRequests != 5 || view.UnattributedRequests != 1 {
		t.Fatalf("attributed/unattributed = %d/%d, want 5/1 (the rotated key)", view.AttributedRequests, view.UnattributedRequests)
	}
	if view.All.RequestsPerUserDay != 1.25 { // 5 / 2 users / 2 days
		t.Fatalf("requests_per_user_day = %v, want 1.25", view.All.RequestsPerUserDay)
	}
	// The replay must not touch the live trailing window.
	if view.Recent != nil {
		t.Fatalf("recent = %+v, want it untouched by the replay", view.Recent)
	}
	// The in-flight day stays out of the store, so live traffic still owns it.
	if _, held := store.snapshotUserProfileInputs().Days["2026-09-11"]; held {
		t.Fatalf("the in-flight day must not be replayed")
	}
}

// Replaying the same ledger again changes nothing, and neither does a replay
// after a restart: days already recorded are never folded in twice.
func TestProbeBackfillIsIdempotent(t *testing.T) {
	resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{
			"111111111111111111": "sk-a",
			"222222222222222222": "sk-b",
		},
		map[string]string{
			"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`,
			"b.json": `{"owner_id":"222222222222222222","account_type":"free-tier"}`,
		})
	ledger := profileBackfillFixture(t)

	first := replayProbeUserProfileLedger([]string{ledger}, profileTestNow, 7, probeBackfillLineBudget)
	if first.Rows == 0 {
		t.Fatalf("first replay folded nothing in: %+v", first)
	}
	before, err := json.Marshal(buildProbeUserProfile(7, profileTestNow))
	if err != nil {
		t.Fatalf("marshal first payload: %v", err)
	}

	second := replayProbeUserProfileLedger([]string{ledger}, profileTestNow, 7, probeBackfillLineBudget)
	if second.Rows != 0 || second.HeldDays != first.Rows {
		t.Fatalf("second replay = %+v, want every row skipped as already held", second)
	}
	after, err := json.Marshal(buildProbeUserProfile(7, profileTestNow))
	if err != nil {
		t.Fatalf("marshal second payload: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("payload changed after a repeated replay:\n%s\n%s", before, after)
	}

	// A restart reloads the durable store and must still not double-count.
	stationProbes.flushNow()
	stationProbes.mu.Lock()
	stationProbes.loaded = false
	stationProbes.days = nil
	stationProbes.userDays = nil
	stationProbes.mu.Unlock()
	third := replayProbeUserProfileLedger([]string{ledger}, profileTestNow, 7, probeBackfillLineBudget)
	if third.Rows != 0 {
		t.Fatalf("replay after restart folded %d rows in, want 0", third.Rows)
	}
	reloaded, err := json.Marshal(buildProbeUserProfile(7, profileTestNow))
	if err != nil {
		t.Fatalf("marshal reloaded payload: %v", err)
	}
	if string(before) != string(reloaded) {
		t.Fatalf("payload changed across a restart:\n%s\n%s", before, reloaded)
	}
}

// Live traffic and the replay share one store: a day the observer already
// recorded is left exactly as it is.
func TestProbeBackfillKeepsObservedDays(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{"111111111111111111": "sk-a"},
		map[string]string{"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`})

	// The ledger claims three requests on 09-10, the live observer saw one.
	ledger := writeLedger(t, "usage.jsonl", []string{
		ledgerLine(profileDayStart(2026, 9, 10), "sk-a", "gemini-3.7-flash", true),
		ledgerLine(time.Date(2026, 9, 10, 1, 0, 0, 0, time.UTC), "sk-a", "gemini-3.7-flash", true),
		ledgerLine(time.Date(2026, 9, 10, 2, 0, 0, 0, time.UTC), "sk-a", "gemini-3.7-flash", true),
	})
	observeProfileRequest(store, "sk-a", profileDayStart(2026, 9, 10), true)

	stats := replayProbeUserProfileLedger([]string{ledger}, profileTestNow, 7, probeBackfillLineBudget)
	if stats.Rows != 0 || stats.HeldDays != 3 {
		t.Fatalf("stats = %+v, want the held day to swallow all three rows", stats)
	}
	view := buildProbeUserProfile(7, profileTestNow)
	pro := profileSegment(t, view, "pro")
	if pro.Requests != 1 {
		t.Fatalf("pro requests = %d, want the single observed request", pro.Requests)
	}
}

// A missing, empty or corrupt ledger is not fatal: the live path keeps working.
func TestProbeBackfillToleratesBrokenLedger(t *testing.T) {
	resetProfileStore(t)
	configureProfileRegistries(t, nil, nil)

	if files := probeBackfillLedgerFiles(filepath.Join(t.TempDir(), "usage.jsonl")); len(files) != 0 {
		t.Fatalf("files = %v, want none for a directory without a ledger", files)
	}
	if files := probeBackfillLedgerFiles(""); len(files) != 0 {
		t.Fatalf("files = %v, want none for an empty path", files)
	}
	runProbeUserProfileBackfill(filepath.Join(t.TempDir(), "usage.jsonl")) // must not panic

	ledger := writeLedger(t, "usage.jsonl", []string{
		"",
		"not json at all",
		`{"ts":"nonsense","api_key":"sk-a","failed":false}`,
		`{"api_key":"sk-a","failed":false}`,
		ledgerLine(profileDayStart(2026, 9, 10), "sk-a", "gemini-3.7-flash", true),
	})
	stats := replayProbeUserProfileLedger([]string{ledger}, profileTestNow, 7, probeBackfillLineBudget)
	if stats.Rows != 1 || stats.Unparsable != 3 {
		t.Fatalf("stats = %+v, want one good row and three unparsable", stats)
	}
	if stats := replayProbeUserProfileLedger([]string{filepath.Join(t.TempDir(), "gone.jsonl")}, profileTestNow, 7, probeBackfillLineBudget); stats.Rows != 0 || stats.Files != 0 {
		t.Fatalf("missing file stats = %+v, want a silent no-op", stats)
	}
}

// Rotated siblings are part of the same history and are replayed oldest first.
func TestProbeBackfillReadsRotatedSiblings(t *testing.T) {
	resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{"111111111111111111": "sk-a"},
		map[string]string{"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`})

	dir := t.TempDir()
	older := filepath.Join(dir, "usage-20260908.jsonl")
	newer := filepath.Join(dir, "usage.jsonl")
	if err := os.WriteFile(older, []byte(ledgerLine(profileDayStart(2026, 9, 8), "sk-a", "gemini-3.7-flash", true)+"\n"), 0o600); err != nil {
		t.Fatalf("write older ledger: %v", err)
	}
	if err := os.WriteFile(newer, []byte(ledgerLine(profileDayStart(2026, 9, 10), "sk-a", "gemini-3.7-flash", true)+"\n"), 0o600); err != nil {
		t.Fatalf("write newer ledger: %v", err)
	}
	// Make the ordering assertion independent of filesystem timestamps.
	old := time.Date(2026, 9, 8, 1, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 9, 10, 1, 0, 0, 0, time.UTC)
	if err := os.Chtimes(older, old, old); err != nil {
		t.Fatalf("age the rotated ledger: %v", err)
	}
	if err := os.Chtimes(newer, recent, recent); err != nil {
		t.Fatalf("age the current ledger: %v", err)
	}
	// An unrelated sibling must not be replayed.
	if err := os.WriteFile(filepath.Join(dir, "usage-notes.txt"), []byte("ignore me\n"), 0o600); err != nil {
		t.Fatalf("write unrelated file: %v", err)
	}

	files := probeBackfillLedgerFiles(newer)
	if len(files) != 2 || filepath.Base(files[0]) != "usage-20260908.jsonl" || filepath.Base(files[1]) != "usage.jsonl" {
		t.Fatalf("files = %v, want the rotated ledger first and the current one second", files)
	}
	stats := replayProbeUserProfileLedger(files, profileTestNow, 7, probeBackfillLineBudget)
	if stats.Files != 2 || stats.Rows != 2 {
		t.Fatalf("stats = %+v, want both files replayed", stats)
	}
	view := buildProbeUserProfile(7, profileTestNow)
	if fmt.Sprint(view.Days) != fmt.Sprint([]string{"2026-09-08", "2026-09-10"}) {
		t.Fatalf("days = %v, want both replayed days", view.Days)
	}
}

// A day inside the window with no rows is not a data point: it is neither listed
// nor used as a divisor.
func TestProbeUserProfileDaysSkipsGapDays(t *testing.T) {
	now := profileTestNow
	days := map[string]*probeUserDay{
		"2026-09-06": {Date: "2026-09-06", FirstUnix: profileDayStart(2026, 9, 6).Unix(),
			Users: map[string]probeUserBucket{"1": {Requests: 4, Success: 4}}},
		// 09-07, 09-08 and 09-09 are absent (a gap, or days the ledger never saw).
		"2026-09-10": {Date: "2026-09-10", FirstUnix: profileDayStart(2026, 9, 10).Unix(),
			Users: map[string]probeUserBucket{"1": {Requests: 2, Success: 2}}},
		"2026-09-11": {Date: "2026-09-11", FirstUnix: profileDayStart(2026, 9, 11).Unix(),
			Users: map[string]probeUserBucket{"1": {Requests: 9, Success: 9}}},
	}
	got := probeUserProfileDays(days, 7, now)
	if fmt.Sprint(got) != fmt.Sprint([]string{"2026-09-06", "2026-09-10"}) {
		t.Fatalf("days = %v, want only the covered complete days", got)
	}
	// An explicit empty bucket is not covered either.
	days["2026-09-09"] = &probeUserDay{Date: "2026-09-09", FirstUnix: profileDayStart(2026, 9, 9).Unix()}
	if got := probeUserProfileDays(days, 7, now); len(got) != 2 {
		t.Fatalf("days = %v, want the empty day left out", got)
	}
	// The requested window still clamps the range from above.
	if got := probeUserProfileDays(days, 1, now); fmt.Sprint(got) != fmt.Sprint([]string{"2026-09-10"}) {
		t.Fatalf("days = %v, want only 09-10 for a one-day window", got)
	}
	// Nothing covered at all: no days, and therefore no divisor.
	if got := probeUserProfileDays(map[string]*probeUserDay{}, 7, now); len(got) != 0 {
		t.Fatalf("days = %v, want none", got)
	}
}

// A live-only install that never saw a complete day reports no days at all,
// instead of a window of empty days that would deflate every per-day figure.
func TestProbeUserProfileLiveOnlyReportsNoDays(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{"111111111111111111": "sk-a"},
		map[string]string{"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`})
	observeProfileRequest(store, "sk-a", profileTestNow.Add(-5*time.Minute), true)

	view := buildProbeUserProfile(7, profileTestNow)
	if view.WindowDays != 0 || len(view.Days) != 0 {
		t.Fatalf("window = %d / %v, want no days while only the in-flight day exists", view.WindowDays, view.Days)
	}
	if view.Recent == nil || view.Recent.Requests != 1 {
		t.Fatalf("recent = %+v, want the live request", view.Recent)
	}
	if _, err := json.Marshal(view); err != nil {
		t.Fatalf("marshal live-only profile: %v", err)
	}
}

// The backfill only ever fills days the store does not hold, so a day that the
// live observer owns keeps its own numbers.
func TestProbeBackfillNeverTouchesHeldDayBuckets(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{"111111111111111111": "sk-a"},
		map[string]string{"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`})
	observeProfileRequest(store, "sk-a", time.Date(2026, 9, 10, 4, 0, 0, 0, time.UTC), true)

	backfill := newProbeUserBackfill()
	if backfill.holds("2026-09-09") {
		t.Fatalf("a day the store does not hold must be fillable")
	}
	if !backfill.holds("2026-09-10") {
		t.Fatalf("a day the store already holds must be left alone")
	}
	// Every row of a fillable day is folded in, not just its first one.
	for i := 0; i < 3; i++ {
		if !backfill.feed("sk-a", time.Date(2026, 9, 9, 4, i, 0, 0, time.UTC), true) {
			t.Fatalf("row %d of a fillable day was rejected", i)
		}
	}
	inputs := stationProbes.snapshotUserProfileInputs()
	if got := inputs.Days["2026-09-10"].Users["111111111111111111"].Requests; got != 1 {
		t.Fatalf("held day requests = %d, want the observed 1", got)
	}
	if got := inputs.Days["2026-09-09"].Users["111111111111111111"].Requests; got != 3 {
		t.Fatalf("backfilled day requests = %d, want all 3 replayed rows", got)
	}
	// The snapshot governs the replay: a day filled during this run is not
	// re-read from the store mid-flight.
	if !backfill.holds("2026-09-10") || backfill.holds("2026-09-09") {
		t.Fatalf("the day set must be decided once, before the replay")
	}
}

// The replay must be bounded: a ledger longer than the line budget stops early
// instead of reading forever.
func TestProbeBackfillStopsAtLineBudget(t *testing.T) {
	resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{"111111111111111111": "sk-a"},
		map[string]string{"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`})

	const budget = 32
	lines := make([]string, 0, budget+8)
	for i := 0; i < budget+8; i++ {
		lines = append(lines, `{"ts":"2026-09-10T00:00:00Z"}`)
	}
	ledger := writeLedger(t, "usage.jsonl", lines)
	stats := replayProbeUserProfileLedger([]string{ledger}, profileTestNow, 7, budget)
	if !stats.Capped {
		t.Fatalf("stats = %+v, want the replay to report hitting the budget", stats)
	}
	if stats.Lines != budget+1 {
		t.Fatalf("lines = %d, want the scan to stop at the budget of %d", stats.Lines, budget)
	}
	if stats.Rows != budget {
		t.Fatalf("rows = %d, want the %d rows read before the cap", stats.Rows, budget)
	}
}

// The handler payload keeps working when the ledger is the only source of days.
func TestProbeBackfillFeedsHandlerPayload(t *testing.T) {
	resetProfileStore(t)
	configureProfileRegistries(t,
		map[string]string{"111111111111111111": "sk-a"},
		map[string]string{"a.json": `{"owner_id":"111111111111111111","account_type":"pro"}`})
	ledger := profileBackfillFixture(t)
	replayProbeUserProfileLedger([]string{ledger}, profileTestNow, 7, probeBackfillLineBudget)

	view := buildProbeUserProfile(7, profileTestNow)
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := payload["window_days"].(float64); got != 2 {
		t.Fatalf("window_days = %v, want 2", got)
	}
	if days, ok := payload["days"].([]any); !ok || len(days) != 2 {
		t.Fatalf("days = %v, want the two covered days", payload["days"])
	}
}
