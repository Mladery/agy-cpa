package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// capacityTestScheduler builds an affinity-enabled scheduler with the session cap
// installed, the same way the service wires it at startup.
func capacityTestScheduler(t *testing.T, limit int, authIDs ...string) *authScheduler {
	t.Helper()
	auths := make([]*Auth, 0, len(authIDs))
	for _, id := range authIDs {
		auths = append(auths, &Auth{ID: id, Provider: "antigravity"})
	}
	registerSchedulerModels(t, "antigravity", "gemini-3-flash", authIDs...)
	scheduler := newSchedulerForTest(&RoundRobinSelector{}, auths...)
	scheduler.setSessionAffinity(true, time.Hour, "")
	scheduler.setSessionLimit(limit)
	return scheduler
}

func pickForSession(t *testing.T, scheduler *authScheduler, sessionID string) string {
	t.Helper()
	opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Affinity": []string{sessionID}}}
	picked, errPick := scheduler.pickSingle(context.Background(), "antigravity", "gemini-3-flash", opts, nil)
	if errPick != nil {
		t.Fatalf("pickSingle(%s) error = %v", sessionID, errPick)
	}
	if picked == nil {
		t.Fatalf("pickSingle(%s) auth = nil", sessionID)
	}
	return picked.ID
}

// TestSchedulerSessionCapacitySpreadsNewSessions checks the core promise: a new
// conversation lands on a credential holding fewer conversations, so three fresh
// sessions take three different credentials instead of piling onto one.
func TestSchedulerSessionCapacitySpreadsNewSessions(t *testing.T) {
	t.Parallel()

	scheduler := capacityTestScheduler(t, 4, "a", "b", "c")
	got := []string{
		pickForSession(t, scheduler, "s1"),
		pickForSession(t, scheduler, "s2"),
		pickForSession(t, scheduler, "s3"),
	}
	want := []string{"a", "b", "c"}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("session %d landed on %q, want %q (distribution %v)", index+1, got[index], want[index], got)
		}
	}

	loads := scheduler.sessionLoadsLocked(time.Now())
	for _, id := range want {
		if loads[id] != 1 {
			t.Fatalf("loads[%s] = %d, want 1 (loads=%v)", id, loads[id], loads)
		}
	}
}

// TestSchedulerSessionCapacitySkipsFullCredential checks that a credential at the
// cap stops receiving new conversations while another one has room.
func TestSchedulerSessionCapacitySkipsFullCredential(t *testing.T) {
	t.Parallel()

	scheduler := capacityTestScheduler(t, 1, "a", "b")
	first := pickForSession(t, scheduler, "s1")
	second := pickForSession(t, scheduler, "s2")
	if first == second {
		t.Fatalf("both sessions landed on %q with limit 1", first)
	}

	// Third session: both credentials are at the cap, so the picker must fall back
	// to the least loaded instead of failing the request.
	third := pickForSession(t, scheduler, "s3")
	if third != "a" && third != "b" {
		t.Fatalf("third session landed on %q, want a fallback inside the pool", third)
	}
}

// TestSchedulerSessionCapacityKeepsStickyBinding checks that the cap only governs
// new bindings: a conversation already bound to a credential keeps it even after
// that credential is at capacity.
func TestSchedulerSessionCapacityKeepsStickyBinding(t *testing.T) {
	t.Parallel()

	scheduler := capacityTestScheduler(t, 1, "a", "b")
	first := pickForSession(t, scheduler, "s1")
	pickForSession(t, scheduler, "s2")

	for round := 0; round < 3; round++ {
		if again := pickForSession(t, scheduler, "s1"); again != first {
			t.Fatalf("bound session moved to %q, want %q (round %d)", again, first, round)
		}
	}
}

// TestSchedulerSessionCapacityIgnoresOtherProviders checks that the cap never
// touches a provider whose quota is request-based, because a session count means
// nothing there and capping it would spread a caller's traffic for no reason.
func TestSchedulerSessionCapacityIgnoresOtherProviders(t *testing.T) {
	t.Parallel()

	registerSchedulerModels(t, "gemini", "gemini-3-flash", "x", "y")
	scheduler := newSchedulerForTest(&RoundRobinSelector{},
		&Auth{ID: "x", Provider: "gemini"},
		&Auth{ID: "y", Provider: "gemini"},
	)
	scheduler.setSessionAffinity(true, time.Hour, "")
	scheduler.setSessionLimit(1)

	opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Affinity": []string{"g1"}}}
	first, errPick := scheduler.pickSingle(context.Background(), "gemini", "gemini-3-flash", opts, nil)
	if errPick != nil {
		t.Fatalf("pickSingle() error = %v", errPick)
	}
	if first == nil || first.ID != "x" {
		t.Fatalf("first pick = %v, want x (round-robin order, no load preference)", first)
	}
	// A second conversation must still reach the second credential through plain
	// round-robin rather than through the load hint.
	opts2 := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Affinity": []string{"g2"}}}
	second, errPick := scheduler.pickSingle(context.Background(), "gemini", "gemini-3-flash", opts2, nil)
	if errPick != nil {
		t.Fatalf("pickSingle() error = %v", errPick)
	}
	if second == nil || second.ID != "y" {
		t.Fatalf("second pick = %v, want y", second)
	}
}

// TestSessionLoadsCountsPrimaryBindingsOnly checks that a session carrying a
// fallback alias is still one conversation, not two.
func TestSessionLoadsCountsPrimaryBindingsOnly(t *testing.T) {
	t.Parallel()

	scheduler := newSchedulerForTest(&RoundRobinSelector{}, &Auth{ID: "a", Provider: "antigravity"})
	scheduler.setSessionAffinity(true, time.Hour, "")
	now := time.Now()
	scheduler.bindSession("k1", "k1-fallback", "a", now)
	scheduler.bindSession("k2", "", "a", now)

	loads := scheduler.sessionLoadsLocked(now)
	if loads["a"] != 2 {
		t.Fatalf("loads[a] = %d, want 2", loads["a"])
	}

	scheduler.releaseSessionBinding("k1")
	if loads := scheduler.sessionLoadsLocked(now); loads["a"] != 1 {
		t.Fatalf("after release loads[a] = %d, want 1", loads["a"])
	}
}

// TestSessionLoadsSkipsExpiredBindings checks that a TTL-expired conversation no
// longer counts against the cap, otherwise a long idle period would keep a
// credential permanently full.
func TestSessionLoadsSkipsExpiredBindings(t *testing.T) {
	t.Parallel()

	scheduler := newSchedulerForTest(&RoundRobinSelector{}, &Auth{ID: "a", Provider: "antigravity"})
	scheduler.setSessionAffinity(true, time.Minute, "")
	past := time.Now().Add(-2 * time.Minute)
	scheduler.bindSession("old", "", "a", past)

	if loads := scheduler.sessionLoadsLocked(time.Now()); loads["a"] != 0 {
		t.Fatalf("loads[a] = %d, want 0 for an expired binding", loads["a"])
	}
}

// TestPickLeastLoadedSessionRotatesWithinTier checks that equal-load credentials
// still share traffic, so the cap does not turn into fill-first.
func TestPickLeastLoadedSessionRotatesWithinTier(t *testing.T) {
	t.Parallel()

	view := &readyView{flat: []*scheduledAuth{
		{meta: &scheduledAuthMeta{authID: "a"}, auth: &Auth{ID: "a"}},
		{meta: &scheduledAuthMeta{authID: "b"}, auth: &Auth{ID: "b"}},
		{meta: &scheduledAuthMeta{authID: "c"}, auth: &Auth{ID: "c"}},
	}}
	capacity := &sessionCapacityHint{loads: map[string]int{"a": 0, "b": 0, "c": 1}, limit: 4}

	var got []string
	for index := 0; index < 4; index++ {
		picked := view.pickLeastLoadedSession(nil, capacity)
		if picked == nil {
			t.Fatalf("pick #%d = nil", index)
		}
		got = append(got, picked.auth.ID)
	}
	// "c" carries one session, so it must stay out until a and b catch up.
	for _, id := range got[:2] {
		if id == "c" {
			t.Fatalf("picked a loaded credential while a free one existed: %v", got)
		}
	}
	if got[0] == got[1] {
		t.Fatalf("round-robin inside the least loaded tier did not rotate: %v", got)
	}
}

// TestSessionLoadLockedMatchesCachedLoads checks the counting path used for the
// bind log against the cached path used for selection: a credential's load must
// read the same whether it is measured while the write is happening or after.
func TestSessionLoadLockedMatchesCachedLoads(t *testing.T) {
	t.Parallel()

	scheduler := newSchedulerForTest(&RoundRobinSelector{}, &Auth{ID: "a", Provider: "antigravity"})
	scheduler.setSessionAffinity(true, time.Hour, "")
	now := time.Now()
	scheduler.bindSession("k1", "k1-fallback", "a", now)
	scheduler.bindSession("k2", "", "a", now)
	scheduler.bindSession("k3", "k3-fallback", "a", now)

	scheduler.sessions.mu.Lock()
	inline := scheduler.sessionLoadLocked("a", now)
	scheduler.sessions.mu.Unlock()
	cached := scheduler.sessionLoadsLocked(now)["a"]
	if inline != 3 || cached != 3 {
		t.Fatalf("sessionLoadLocked = %d, cached = %d, want 3/3", inline, cached)
	}
}

// TestPickLeastLoadedSessionRecordsAtCap checks the hint counter that turns the
// cap into an observable event: a round that had to skip full credentials must
// report how many it skipped, and one that did not must report zero.
func TestPickLeastLoadedSessionRecordsAtCap(t *testing.T) {
	t.Parallel()

	view := &readyView{flat: []*scheduledAuth{
		{meta: &scheduledAuthMeta{authID: "a"}, auth: &Auth{ID: "a"}},
		{meta: &scheduledAuthMeta{authID: "b"}, auth: &Auth{ID: "b"}},
		{meta: &scheduledAuthMeta{authID: "c"}, auth: &Auth{ID: "c"}},
	}}

	roomy := &sessionCapacityHint{loads: map[string]int{"a": 0, "b": 1, "c": 0}, limit: 4}
	if picked := view.pickLeastLoadedSession(nil, roomy); picked == nil {
		t.Fatal("roomy pick = nil")
	}
	if roomy.atCap != 0 {
		t.Fatalf("roomy.atCap = %d, want 0", roomy.atCap)
	}

	full := &sessionCapacityHint{loads: map[string]int{"a": 5, "b": 2, "c": 4}, limit: 2}
	picked := view.pickLeastLoadedSession(nil, full)
	if picked == nil || picked.auth.ID != "b" {
		t.Fatalf("picked = %v, want b (least loaded at the cap)", picked)
	}
	if full.atCap != 3 {
		t.Fatalf("full.atCap = %d, want 3", full.atCap)
	}

	partial := &sessionCapacityHint{loads: map[string]int{"a": 2, "b": 0, "c": 0}, limit: 2}
	if picked := view.pickLeastLoadedSession(nil, partial); picked == nil {
		t.Fatal("partial pick = nil")
	}
	if partial.atCap != 1 {
		t.Fatalf("partial.atCap = %d, want 1", partial.atCap)
	}
}

// TestSchedulerSessionKeyLabel checks the log rendering: the separator must not
// reach the log file and a long client session id must be cut, not dropped.
func TestSchedulerSessionKeyLabel(t *testing.T) {
	t.Parallel()

	key := "antigravity" + schedulerSessionKeySeparator + strings.Repeat("9", 100) + schedulerSessionKeySeparator + "gemini-3-flash"
	label := schedulerSessionKeyLabel(key)
	if strings.Contains(label, schedulerSessionKeySeparator) {
		t.Fatalf("label %q still contains the separator", label)
	}
	if !strings.HasPrefix(label, "antigravity|") {
		t.Fatalf("label %q lost the provider prefix", label)
	}
	if runes := []rune(label); len(runes) != 73 {
		t.Fatalf("label length = %d runes, want 72 + ellipsis", len(runes))
	}

	short := schedulerSessionKeyLabel("antigravity" + schedulerSessionKeySeparator + "abc")
	if short != "antigravity|abc" {
		t.Fatalf("short label = %q", short)
	}
}

// TestLookupSessionBindingDropsExpiredEntry checks the lazy half of the TTL:
// a conversation that comes back after its binding expired must not be served
// by the old credential, and the stale entry must be gone from the table so the
// credential's session slot is free again.
func TestLookupSessionBindingDropsExpiredEntry(t *testing.T) {
	t.Parallel()

	scheduler := newSchedulerForTest(&RoundRobinSelector{}, &Auth{ID: "a", Provider: "antigravity"})
	scheduler.setSessionAffinity(true, time.Minute, "")
	past := time.Now().Add(-2 * time.Minute)
	scheduler.bindSession("k1", "k1-fallback", "a", past)

	if authID, ok := scheduler.lookupSessionBinding("k1", time.Now()); ok || authID != "" {
		t.Fatalf("lookupSessionBinding() = %q, %v; want miss for an expired binding", authID, ok)
	}
	scheduler.sessions.mu.Lock()
	_, primaryAlive := scheduler.sessions.bindings["k1"]
	_, aliasAlive := scheduler.sessions.bindings["k1-fallback"]
	scheduler.sessions.mu.Unlock()
	if primaryAlive || aliasAlive {
		t.Fatalf("expired binding survived the lookup: primary=%v alias=%v", primaryAlive, aliasAlive)
	}
	if loads := scheduler.sessionLoadsLocked(time.Now()); loads["a"] != 0 {
		t.Fatalf("loads[a] = %d, want 0 after the expired binding was dropped", loads["a"])
	}
}

// TestLookupSessionBindingExtendsLiveBinding is the other direction: a live
// conversation keeps its credential, and the hit pushes the expiry out.
func TestLookupSessionBindingExtendsLiveBinding(t *testing.T) {
	t.Parallel()

	scheduler := newSchedulerForTest(&RoundRobinSelector{}, &Auth{ID: "a", Provider: "antigravity"})
	scheduler.setSessionAffinity(true, time.Hour, "")
	start := time.Now().Add(-30 * time.Minute)
	scheduler.bindSession("k1", "", "a", start)

	authID, ok := scheduler.lookupSessionBinding("k1", time.Now())
	if !ok || authID != "a" {
		t.Fatalf("lookupSessionBinding() = %q, %v; want a, true", authID, ok)
	}
	scheduler.sessions.mu.Lock()
	binding := scheduler.sessions.bindings["k1"]
	scheduler.sessions.mu.Unlock()
	if !binding.expiresAt.After(time.Now().Add(50 * time.Minute)) {
		t.Fatalf("expiry was not extended on hit: %s", binding.expiresAt)
	}
}

// TestFlushSessionBindingsSkipsExpired checks that the write-behind flush keeps
// expired entries out of the file, so a restart never spends time on bindings
// that can no longer be used.
func TestFlushSessionBindingsSkipsExpired(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "session-affinity.json")
	scheduler := newSchedulerForTest(&RoundRobinSelector{}, &Auth{ID: "a", Provider: "antigravity"})
	scheduler.setSessionAffinity(true, time.Minute, path)
	now := time.Now()
	scheduler.bindSession("live", "", "a", now)
	scheduler.bindSession("dead", "", "a", now.Add(-3*time.Minute))

	scheduler.flushSessionBindings()

	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read persisted table: %v", errRead)
	}
	var file schedulerSessionPersistFile
	if errUnmarshal := json.Unmarshal(raw, &file); errUnmarshal != nil {
		t.Fatalf("unmarshal persisted table: %v", errUnmarshal)
	}
	if _, ok := file.Bindings["live"]; !ok {
		t.Fatalf("live binding missing from the flush: %v", file.Bindings)
	}
	if _, ok := file.Bindings["dead"]; ok {
		t.Fatalf("expired binding reached the file: %v", file.Bindings)
	}
}
