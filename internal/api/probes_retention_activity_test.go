package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// The retention badge is only as fresh as the last sweep, so the proxy publishes
// the missing half: which accounts completed a model call on which day. This pins
// the contract the gateway relies on.
func TestProbeRetentionActivityReportsOnlySuccessfulCallsInWindow(t *testing.T) {
	store := resetProfileStore(t)
	configureProfileRegistries(t, map[string]string{
		"1001": "sk-alice",
		"1002": "sk-bob",
		"1003": "sk-carol",
		"1004": "sk-dave",
		"1005": "sk-eve",
	}, nil)

	now := time.Date(2026, 9, 18, 4, 0, 0, 0, time.UTC) // 12:00 Beijing
	// Alice called successfully today and two days ago.
	observeProfileRequest(store, "sk-alice", now.Add(-2*time.Hour), true)
	observeProfileRequest(store, "sk-alice", now.Add(-48*time.Hour), true)
	// Bob's only calls failed: a failed call is not usage.
	observeProfileRequest(store, "sk-bob", now.Add(-1*time.Hour), false)
	// Carol called long before the window: not active any more.
	observeProfileRequest(store, "sk-carol", now.AddDate(0, 0, -20), true)
	// Dave's single call sits just outside the cycle (8 days back): it must not
	// keep his account either, or the signal would be more generous than the sweep.
	observeProfileRequest(store, "sk-dave", now.AddDate(0, 0, -8), true)
	// Eve's call is exactly on the oldest day the window includes.
	observeProfileRequest(store, "sk-eve", now.AddDate(0, 0, -(retentionActivityWindowDays-1)).Add(2*time.Hour), true)

	view := buildProbeRetentionActivity(now)

	alice, ok := view.Accounts["1001"]
	if !ok {
		t.Fatalf("alice must be reported, got %+v", view.Accounts)
	}
	if alice.LastSuccessDay != now.UTC().Format(probeUserProfileDayLayout) {
		t.Errorf("alice last success day = %q, want %s", alice.LastSuccessDay, now.UTC().Format(probeUserProfileDayLayout))
	}
	if alice.SuccessDays != 2 || alice.Successes != 2 {
		t.Errorf("alice activity = %d days / %d calls, want 2/2", alice.SuccessDays, alice.Successes)
	}
	if _, ok := view.Accounts["1002"]; ok {
		t.Error("an account whose calls all failed must not be reported as active")
	}
	if _, ok := view.Accounts["1003"]; ok {
		t.Error("a call older than the retention window must not be reported as active")
	}
	if _, ok := view.Accounts["1004"]; ok {
		t.Error("a call 8 days back is outside the cycle and must not be reported as active")
	}
	if _, ok := view.Accounts["1005"]; !ok {
		t.Error("a call on the oldest day of the cycle must still count")
	}
	if view.Day != quotaDayKey(now) {
		t.Errorf("day = %q, want %q", view.Day, quotaDayKey(now))
	}
	// The window is inclusive of today and spans exactly the retention cycle:
	// one day too many would let a call older than the cycle keep an account.
	if view.WindowDays != retentionActivityWindowDays {
		t.Errorf("window days = %d, want %d", view.WindowDays, retentionActivityWindowDays)
	}
	if view.GeneratedAt == "" {
		t.Error("generated_at must be set")
	}
}

// The endpoint is the gateway's only source for this signal, so its JSON shape is
// part of the contract.
func TestGetProbeRetentionActivityEndpointShape(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := resetProfileStore(t)
	configureProfileRegistries(t, map[string]string{"1001": "sk-alice"}, nil)
	observeProfileRequest(store, "sk-alice", time.Now().UTC().Add(-time.Hour), true)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/probe-retention-activity", nil)
	(&Server{}).GetProbeRetentionActivity(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body struct {
		View probeRetentionActivity `json:"probe_retention_activity"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	alice, ok := body.View.Accounts["1001"]
	if !ok {
		t.Fatalf("alice missing from the payload: %s", rec.Body.String())
	}
	if alice.LastSuccessDay == "" || alice.Successes != 1 {
		t.Errorf("alice payload = %+v", alice)
	}
	if _, leaked := body.View.Accounts["1002"]; leaked {
		t.Errorf("unexpected account in payload: %s", rec.Body.String())
	}
}
