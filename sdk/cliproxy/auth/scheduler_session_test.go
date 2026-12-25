package auth

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// schedulerSessionOptions builds request options carrying one session header.
func schedulerSessionOptions(sessionID string) cliproxyexecutor.Options {
	opts := cliproxyexecutor.Options{Headers: http.Header{}}
	if sessionID != "" {
		opts.Headers.Set("X-Session-ID", sessionID)
	}
	return opts
}

func schedulerSessionAuths() []*Auth {
	return []*Auth{
		{ID: "agy-a", Provider: "antigravity"},
		{ID: "agy-b", Provider: "antigravity"},
		{ID: "agy-c", Provider: "antigravity"},
	}
}

func TestSchedulerSessionAffinitySticksToBoundAuth(t *testing.T) {
	auths := schedulerSessionAuths()
	registerSchedulerModels(t, "antigravity", "gemini-3-pro", "agy-a", "agy-b", "agy-c")
	scheduler := newSchedulerForTest(&RoundRobinSelector{}, auths...)
	scheduler.setSessionAffinity(true, time.Hour, "")

	opts := schedulerSessionOptions("sess-sticky")
	first, errPick := scheduler.pickSingle(context.Background(), "antigravity", "gemini-3-pro", opts, nil)
	if errPick != nil || first == nil {
		t.Fatalf("first pick: auth=%v err=%v", first, errPick)
	}
	for i := 0; i < 8; i++ {
		next, errNext := scheduler.pickSingle(context.Background(), "antigravity", "gemini-3-pro", schedulerSessionOptions("sess-sticky"), nil)
		if errNext != nil || next == nil {
			t.Fatalf("pick %d: auth=%v err=%v", i, next, errNext)
		}
		if next.ID != first.ID {
			t.Fatalf("session moved from %s to %s on pick %d", first.ID, next.ID, i)
		}
	}
}

func TestSchedulerSessionAffinitySpreadsDistinctSessions(t *testing.T) {
	auths := schedulerSessionAuths()
	registerSchedulerModels(t, "antigravity", "gemini-3-pro", "agy-a", "agy-b", "agy-c")
	scheduler := newSchedulerForTest(&RoundRobinSelector{}, auths...)
	scheduler.setSessionAffinity(true, time.Hour, "")

	seen := make(map[string]struct{})
	for i := 0; i < 12; i++ {
		session := "sess-" + string(rune('a'+i))
		picked, errPick := scheduler.pickSingle(context.Background(), "antigravity", "gemini-3-pro", schedulerSessionOptions(session), nil)
		if errPick != nil || picked == nil {
			t.Fatalf("pick %d: auth=%v err=%v", i, picked, errPick)
		}
		seen[picked.ID] = struct{}{}
	}
	if len(seen) < 2 {
		t.Fatalf("distinct sessions collapsed onto %d credential(s); session affinity must not disable distribution", len(seen))
	}
}

func TestSchedulerSessionAffinityReleasesBindingBelowQuotaFloor(t *testing.T) {
	auths := schedulerSessionAuths()
	registerSchedulerModels(t, "antigravity", "gemini-3-pro", "agy-a", "agy-b", "agy-c")
	scheduler := newSchedulerForTest(&RoundRobinSelector{}, auths...)
	scheduler.setSessionAffinity(true, time.Hour, "")

	// Every credential looks healthy, so the first pick binds the session.
	previousFraction := AntigravityQuotaFractionForAuth
	AntigravityQuotaFractionForAuth = func(string, string) float64 { return 1 }
	t.Cleanup(func() { AntigravityQuotaFractionForAuth = previousFraction })

	bound, errPick := scheduler.pickSingle(context.Background(), "antigravity", "gemini-3-pro", schedulerSessionOptions("sess-drain"), nil)
	if errPick != nil || bound == nil {
		t.Fatalf("first pick: auth=%v err=%v", bound, errPick)
	}

	// The bound credential drains below the routing floor. The next request for
	// the same session must move away from it instead of honouring the binding.
	AntigravityQuotaFractionForAuth = func(authID, family string) float64 {
		if authID == bound.ID {
			return 0.02
		}
		return 1
	}
	next, errNext := scheduler.pickSingle(context.Background(), "antigravity", "gemini-3-pro", schedulerSessionOptions("sess-drain"), nil)
	if errNext != nil || next == nil {
		t.Fatalf("second pick: auth=%v err=%v", next, errNext)
	}
	if next.ID == bound.ID {
		t.Fatalf("session stayed on %s although its quota is below the routing floor", bound.ID)
	}

	// The stale binding is replaced, not honoured: the session now belongs to the
	// credential that actually served it while the old one was below the floor.
	staleKey := "antigravity" + schedulerSessionKeySeparator + "header:sess-drain" + schedulerSessionKeySeparator + "gemini-3-pro"
	scheduler.sessions.mu.Lock()
	replacement, stillBound := scheduler.sessions.bindings[staleKey]
	scheduler.sessions.mu.Unlock()
	if stillBound && replacement.authID == bound.ID {
		t.Fatalf("drained binding still points at %s", bound.ID)
	}
}

func TestSchedulerSessionAffinityDisabledKeepsRotating(t *testing.T) {
	auths := schedulerSessionAuths()
	registerSchedulerModels(t, "antigravity", "gemini-3-pro", "agy-a", "agy-b", "agy-c")
	scheduler := newSchedulerForTest(&RoundRobinSelector{}, auths...)
	scheduler.setSessionAffinity(false, time.Hour, "")

	seen := make(map[string]struct{})
	for i := 0; i < 6; i++ {
		picked, errPick := scheduler.pickSingle(context.Background(), "antigravity", "gemini-3-pro", schedulerSessionOptions("sess-off"), nil)
		if errPick != nil || picked == nil {
			t.Fatalf("pick %d: auth=%v err=%v", i, picked, errPick)
		}
		seen[picked.ID] = struct{}{}
	}
	if len(seen) < 2 {
		t.Fatalf("session affinity disabled, but selection stayed on %d credential(s)", len(seen))
	}
}

func TestSchedulerSessionAffinityPersistsAcrossRestart(t *testing.T) {
	auths := schedulerSessionAuths()
	registerSchedulerModels(t, "antigravity", "gemini-3-pro", "agy-a", "agy-b", "agy-c")
	path := filepath.Join(t.TempDir(), "session-affinity.json")

	scheduler := newSchedulerForTest(&RoundRobinSelector{}, auths...)
	scheduler.setSessionAffinity(true, time.Hour, path)
	bound, errPick := scheduler.pickSingle(context.Background(), "antigravity", "gemini-3-pro", schedulerSessionOptions("sess-restart"), nil)
	if errPick != nil || bound == nil {
		t.Fatalf("first pick: auth=%v err=%v", bound, errPick)
	}
	scheduler.flushSessionBindings()

	restarted := newSchedulerForTest(&RoundRobinSelector{}, schedulerSessionAuths()...)
	restarted.setSessionAffinity(true, time.Hour, path)
	defer restarted.setSessionAffinity(false, time.Hour, "")

	reused, errReused := restarted.pickSingle(context.Background(), "antigravity", "gemini-3-pro", schedulerSessionOptions("sess-restart"), nil)
	if errReused != nil || reused == nil {
		t.Fatalf("pick after restart: auth=%v err=%v", reused, errReused)
	}
	if reused.ID != bound.ID {
		t.Fatalf("binding not restored: want %s, got %s", bound.ID, reused.ID)
	}
}

func TestSchedulerSessionAffinityFailsFastWhenWholePoolBelowFloor(t *testing.T) {
	auths := schedulerSessionAuths()
	registerSchedulerModels(t, "antigravity", "gemini-3-pro", "agy-a", "agy-b", "agy-c")
	scheduler := newSchedulerForTest(&RoundRobinSelector{}, auths...)
	scheduler.setSessionAffinity(true, time.Hour, "")

	previousFraction := AntigravityQuotaFractionForAuth
	AntigravityQuotaFractionForAuth = func(string, string) float64 { return 0.03 }
	t.Cleanup(func() { AntigravityQuotaFractionForAuth = previousFraction })
	previousFailFast := AntigravityPoolQuotaFailFastDisabled()
	SetAntigravityPoolQuotaFailFastDisabled(false)
	t.Cleanup(func() { SetAntigravityPoolQuotaFailFastDisabled(previousFailFast) })

	_, errPick := scheduler.pickSingle(context.Background(), "antigravity", "gemini-3-pro", schedulerSessionOptions("sess-empty"), nil)
	if errPick == nil {
		t.Fatalf("expected a fail-fast error when every credential is below the routing floor")
	}
	var authErr *Error
	if !errors.As(errPick, &authErr) || authErr == nil || authErr.Code != ErrorCodeModelQuotaUnavailable {
		t.Fatalf("want %s, got %v", ErrorCodeModelQuotaUnavailable, errPick)
	}
}
