package auth

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
)

// resetModelRejections keeps the package-level store from leaking between
// tests, and is the reason the store is a plain struct behind a pointer.
func resetModelRejections(t *testing.T) {
	t.Helper()
	*modelRejections = modelRejectionStore{}
	t.Cleanup(func() { *modelRejections = modelRejectionStore{} })
}

func TestAntigravityTierRankOrdersPaidAboveFree(t *testing.T) {
	tests := []struct {
		label string
		want  int
	}{
		{"", 0},
		{"free", 0},
		{"free-tier", 0},
		{"freebuff", 0},
		{"unknown", 0},
		{"g1-standard-tier", 0},
		// free-beta is a free account on a beta grant: the suffix marks a
		// capability, not a plan, so it must not lift the label above free.
		{"free-beta", 0},
		{"  FREE-BETA  ", 0},
		{"plus", 1},
		{"plus-paid", 1},
		{"g1-plus-tier", 1},
		{"pro", 2},
		{"pro-tier", 2},
		{"g1-pro-tier", 2},
		{"elite", 3},
		{"g1-elite-tier", 3},
		// "ultra" is not a label the gateway maps today: friendlyAntigravityTier
		// passes unknown upstream ids through verbatim, so this is the shape an
		// ultra credential would arrive in. It must outrank elite, because argon
		// needs it.
		{"ultra", 4},
		{"g1-ultra-tier", 4},
		{"  PRO  ", 2},
		// A paid suffix ranks with the plan it belongs to: a suffix is a
		// capability marker, not a plan upgrade, so pro-paid must not outrank
		// pro and plus-paid must not outrank pro.
		{"pro-paid", 2},
	}
	for _, tt := range tests {
		if got := antigravityTierRank(tt.label); got != tt.want {
			t.Errorf("antigravityTierRank(%q) = %d, want %d", tt.label, got, tt.want)
		}
	}
	// The ordering itself is what the gate compares, so assert it rather than
	// only the individual ranks.
	if antigravityTierRank("free-tier") >= antigravityTierRank("plus") ||
		antigravityTierRank("plus") >= antigravityTierRank("pro") ||
		antigravityTierRank("pro") >= antigravityTierRank("elite") ||
		antigravityTierRank("elite") >= antigravityTierRank("ultra") {
		t.Fatal("tier ranking is not free < plus < pro < elite < ultra")
	}
}

func TestAntigravityMinTierForGatesOnlyTheMeasuredFamilies(t *testing.T) {
	tests := []struct {
		model string
		tier  string
		gated bool
	}{
		{"claude-opus-5-5-high", "pro", true},
		{"claude-opus-5-5", "pro", true},
		{"claude-sonnet-5-5-high", "pro", true},
		// The gemini-4 family is not tier-gated any more. Measured 2026-11-20:
		// 4 of 24 pro credentials serve gemini-4-argon-{low,medium,high} while
		// the other 20 are offered only gemini-4-argon-disabled, so a tier gate
		// drops supply either way. The catalog's own -disabled verdict decides.
		{"gemini-4-argon-high", "", false},
		{"gemini-4-argon", "", false},
		// Families free accounts do serve stay ungated.
		{"claude-opus-4-6-thinking", "", false},
		{"claude-opus-4-5-20251101", "", false},
		{"claude-sonnet-4-6", "", false},
		{"gemini-3.7-flash-high", "", false},
		{"gemini-3-flash", "", false},
		// A thinking suffix must not slip a gated model through, and an empty
		// model is never gated.
		{"claude-opus-5-5-high(high)", "pro", true},
		{"", "", false},
	}
	for _, tt := range tests {
		tier, gated := antigravityMinTierFor(tt.model)
		if gated != tt.gated || tier != tt.tier {
			t.Errorf("antigravityMinTierFor(%q) = (%q, %v), want (%q, %v)", tt.model, tier, gated, tt.tier, tt.gated)
		}
	}
}

func TestAntigravityUnderMinTierLeavesUnlabelledCredentialsAlone(t *testing.T) {
	tests := []struct {
		accountType string
		minTier     string
		want        bool
	}{
		{"free-tier", "pro", true},
		{"free", "pro", true},
		{"unknown", "pro", true},
		{"", "pro", false}, // no label: the registry cannot prove it is unpaid
		{"pro", "pro", false},
		{"elite", "pro", false},
		{"ultra", "pro", false},
		{"free-tier", "ultra", true},
		{"pro", "ultra", true},
		{"elite", "ultra", true},
		{"ultra", "ultra", false},
		{"", "ultra", false},
	}
	for _, tt := range tests {
		if got := antigravityUnderMinTier(tt.accountType, tt.minTier); got != tt.want {
			t.Errorf("antigravityUnderMinTier(%q, %q) = %v, want %v", tt.accountType, tt.minTier, got, tt.want)
		}
	}
}

func TestModelRejectionStoreTripsOnConsecutiveNotFound(t *testing.T) {
	resetModelRejections(t)
	now := time.Now()
	const authID, model = "cred.json", "gemini-4-argon-high"

	for i := 1; i < modelRejectionStrikes; i++ {
		if until := modelRejections.noteFailure(authID, model, now); !until.IsZero() {
			t.Fatalf("tripped after %d answers, want silence until %d", i, modelRejectionStrikes)
		}
		if _, blocked := modelRejections.blockedUntil(authID, model, now); blocked {
			t.Fatalf("blocked after %d answers, want blocked only at %d", i, modelRejectionStrikes)
		}
	}

	until := modelRejections.noteFailure(authID, model, now)
	if until.IsZero() {
		t.Fatalf("answer %d did not trip the pair", modelRejectionStrikes)
	}
	if want := now.Add(modelRejectionTTL); !until.Equal(want) {
		t.Fatalf("block expiry = %s, want %s", until, want)
	}
	got, blocked := modelRejections.blockedUntil(authID, model, now)
	if !blocked || !got.Equal(until) {
		t.Fatalf("blockedUntil() = (%s, %v), want (%s, true)", got, blocked, until)
	}

	// A late duplicate answer must not push the pair out further: the block is
	// one window, not one window per reply.
	if again := modelRejections.noteFailure(authID, model, now.Add(time.Minute)); !again.IsZero() {
		t.Fatalf("a duplicate answer extended the block to %s", again)
	}
	if got, blocked := modelRejections.blockedUntil(authID, model, now.Add(time.Minute)); !blocked || !got.Equal(until) {
		t.Fatalf("duplicate answer moved the expiry: (%s, %v)", got, blocked)
	}

	// The block expires by itself, so nothing here is a permanent write-off.
	after := now.Add(modelRejectionTTL + time.Second)
	if _, blocked := modelRejections.blockedUntil(authID, model, after); blocked {
		t.Fatal("the pair is still blocked after its TTL")
	}
	// ... and the counter starts from scratch, so the next pass needs the full
	// strike count again instead of tripping on the first answer.
	if until := modelRejections.noteFailure(authID, model, after); !until.IsZero() {
		t.Fatalf("the pair tripped on a single answer after expiry: %s", until)
	}

	// Per-pair isolation: the same credential is still fine on another model,
	// which is the whole point of keying on (credential, model).
	if _, blocked := modelRejections.blockedUntil(authID, "gemini-3.7-flash-high", now); blocked {
		t.Fatal("one pair's block leaked onto another model")
	}
}

func TestModelRejectionStoreSuccessClearsStrikesAndBlocks(t *testing.T) {
	resetModelRejections(t)
	now := time.Now()
	const authID, model = "cred.json", "claude-opus-5-5-high"

	// A success clears the accumulated strikes: the threshold is about
	// *consecutive* answers, so a credential that keeps working is never
	// written off.
	for i := 0; i < modelRejectionStrikes*3; i++ {
		modelRejections.noteFailure(authID, model, now)
		if i%2 == 0 {
			modelRejections.noteSuccess(authID, model)
		}
	}
	if _, blocked := modelRejections.blockedUntil(authID, model, now); blocked {
		t.Fatal("an alternating pair was blocked; the threshold is not counting consecutive answers")
	}

	// A success also undoes an already-active block, so a pair that recovers is
	// usable immediately rather than after the TTL.
	for i := 0; i < modelRejectionStrikes; i++ {
		modelRejections.noteFailure(authID, model, now)
	}
	if _, blocked := modelRejections.blockedUntil(authID, model, now); !blocked {
		t.Fatalf("%d consecutive answers did not block the pair", modelRejectionStrikes)
	}
	modelRejections.noteSuccess(authID, model)
	if _, blocked := modelRejections.blockedUntil(authID, model, now); blocked {
		t.Fatal("a success did not lift the block")
	}
}

// TestModelRejectionStoreIgnoresTheObservedMixedPair replays the pattern that
// makes a one-strike rule wrong: on claude-opus-5-5-high the live pool showed a
// single credential both succeeding and failing in the same day (15 ok /
// 5 not-found), so a rule that blocks on the first not-found would delete a
// credential that can serve the model most of the time.
func TestModelRejectionStoreIgnoresTheObservedMixedPair(t *testing.T) {
	resetModelRejections(t)
	now := time.Now()
	const authID, model = "antigravity-rtohsaka312@gmail.com.json", "claude-opus-5-5-high"

	for day := 0; day < 3; day++ {
		for i := 0; i < 5; i++ {
			modelRejections.noteFailure(authID, model, now.Add(time.Duration(day)*24*time.Hour))
		}
		for i := 0; i < 15; i++ {
			modelRejections.noteSuccess(authID, model)
		}
	}
	if _, blocked := modelRejections.blockedUntil(authID, model, now); blocked {
		t.Fatal("a credential with a 15:5 success ratio was blocked")
	}
}

func TestModelRejectionStoreIgnoresBlankInputs(t *testing.T) {
	resetModelRejections(t)
	now := time.Now()
	if until := modelRejections.noteFailure("", "m", now); !until.IsZero() {
		t.Fatal("a blank credential id produced a block")
	}
	if until := modelRejections.noteFailure("a", "", now); !until.IsZero() {
		t.Fatal("a blank model produced a block")
	}
	modelRejections.noteSuccess("", "m")
	modelRejections.noteSuccess("a", "")
	if _, blocked := modelRejections.blockedUntil("", "m", now); blocked {
		t.Fatal("a blank credential id was reported blocked")
	}
}

// TestIsAuthBlockedForModelHonoursTheRejectionStore is the join between the two
// halves: a pair the upstream rejected is skipped by the selector even though
// the operator runs with cooling disabled, and it is skipped with a reason and
// an expiry the caller can report.
func TestIsAuthBlockedForModelHonoursTheRejectionStore(t *testing.T) {
	resetModelRejections(t)
	now := time.Now()
	auth := &Auth{ID: "antigravity-pro-1@gmail.com.json", Provider: "antigravity"}
	model := "claude-opus-5-5-high"

	if blocked, _, _ := isAuthBlockedForModel(auth, model, now); blocked {
		t.Fatal("a credential with no record was blocked")
	}
	var until time.Time
	for i := 0; i < modelRejectionStrikes; i++ {
		until = modelRejections.noteFailure(auth.ID, model, now)
	}
	if until.IsZero() {
		t.Fatalf("%d answers did not trip the pair", modelRejectionStrikes)
	}

	blocked, reason, reported := isAuthBlockedForModel(auth, model, now)
	if !blocked {
		t.Fatal("the selector ignored a blocked pair")
	}
	if reason != blockReasonCooldown {
		t.Fatalf("block reason = %v, want blockReasonCooldown", reason)
	}
	if !reported.Equal(until) {
		t.Fatalf("reported expiry = %s, want %s", reported, until)
	}
	// Another model on the same credential is unaffected.
	if blocked, _, _ := isAuthBlockedForModel(auth, "gemini-3.7-flash-high", now); blocked {
		t.Fatal("the block leaked onto another model")
	}
	// And the pair comes back when it expires.
	if blocked, _, _ := isAuthBlockedForModel(auth, model, now.Add(modelRejectionTTL+time.Second)); blocked {
		t.Fatal("the pair never came back after its TTL")
	}
}

// TestAntigravityTierRankKeepsThePaidSuffixOnItsPlan is the guard for the one
// thing the label must not do: a "-paid" / "-beta" suffix marks a capability, so
// it may not lift a label past the plan it belongs to. gemini-4 access is no
// longer part of the label at all — see the selector tests, which drive it from
// the per-credential flag.
func TestAntigravityTierRankKeepsThePaidSuffixOnItsPlan(t *testing.T) {
	for _, plan := range []string{"free", "plus", "pro"} {
		if got, want := antigravityTierRank(plan+"-paid"), antigravityTierRank(plan); got != want {
			t.Errorf("antigravityTierRank(%q) = %d, want %d (same as %q)", plan+"-paid", got, want, plan)
		}
	}
	if got, want := antigravityTierRank("free-beta"), antigravityTierRank("free"); got != want {
		t.Errorf("antigravityTierRank(\"free-beta\") = %d, want %d", got, want)
	}
}

func TestAntigravityGemini4ModelMatchesTheFamilyOnSegmentBoundaries(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{"gemini-4", true},
		{"gemini-4-argon", true},
		{"gemini-4-argon-high", true},
		{"gemini-4-argon-low(thinking)", true},
		{"GEMINI-4-ARGON-HIGH", true},
		// Neighbouring families and a hypothetical longer number must not be
		// swept in: the gate is on "gemini-4", not on the "gemini-4" prefix.
		{"gemini-3.7-flash-high", false},
		{"gemini-40-argon", false},
		{"claude-opus-5-5", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := antigravityGemini4Model(tt.model); got != tt.want {
			t.Errorf("antigravityGemini4Model(%q) = %v, want %v", tt.model, got, tt.want)
		}
	}
	// The exported wrapper is what internal/api calls; a drift between the two
	// would gate callers on a different rule than the scheduler.
	for _, model := range []string{"gemini-4-argon-high", "gemini-3.7-flash-high"} {
		if AntigravityGemini4Model(model) != antigravityGemini4Model(model) {
			t.Fatalf("exported and internal gemini-4 predicates disagree on %q", model)
		}
	}
}

func TestIsAuthBlockedForModelRequiresGemini4Tag(t *testing.T) {
	resetModelRejections(t)
	// Pin the registry off: another test in this package could have pointed it
	// at a fixture, and "no registry" is exactly the untagged case under test.
	logging.ConfigureUserCredsFile("")
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })
	now := time.Now()

	// A credential with no registry entry (no tag) must not be asked for
	// gemini-4, however healthy it looks.
	untagged := &Auth{ID: "untagged.json", Provider: "antigravity", Status: StatusActive}
	blocked, _, _ := isAuthBlockedForModel(untagged, "gemini-4-argon-high", now)
	if !blocked {
		t.Fatal("an untagged credential was allowed to serve gemini-4")
	}
	// Everything else on that credential keeps working: the gate is per family.
	if blocked, _, _ := isAuthBlockedForModel(untagged, "gemini-3.7-flash-high", now); blocked {
		t.Fatal("the gemini-4 gate leaked onto another family")
	}
}
