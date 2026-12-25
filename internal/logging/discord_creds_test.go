package logging

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// writeUserCreds materialises a user-creds.json fixture and returns its path.
func writeUserCreds(t *testing.T, entries map[string]any) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "user-creds.json")
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal user-creds: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write user-creds: %v", err)
	}
	return path
}

// TestCountAvailableBoundFreebuffCredsDistinguishesProvider pinpoints why the
// provider-aware counter exists: the shared tier count lumps a Freebuff
// credential (account_type "freebuff") in with Antigravity's free-tier, so only
// the provider-aware count can reward a Freebuff contribution on its own.
func TestCountAvailableBoundFreebuffCredsDistinguishesProvider(t *testing.T) {
	path := writeUserCreds(t, map[string]any{
		"agy.json":      map[string]any{"owner_id": "u1", "account_type": "free-tier", "liveness": "active"},
		"pro.json":      map[string]any{"owner_id": "u1", "account_type": "pro", "liveness": "active"},
		"fb-live.json":  map[string]any{"owner_id": "u1", "account_type": "freebuff", "liveness": "active"},
		"fb-off.json":   map[string]any{"owner_id": "u1", "account_type": "freebuff", "liveness": "active", "disabled": true},
		"fb-dead.json":  map[string]any{"owner_id": "u1", "account_type": "freebuff", "liveness": "failed"},
		"fb-other.json": map[string]any{"owner_id": "u2", "account_type": "freebuff", "liveness": "active"},
		"orphan.json":   map[string]any{"account_type": "freebuff", "liveness": "active"},
	})
	ConfigureUserCredsFile(path)
	t.Cleanup(func() { ConfigureUserCredsFile("") })

	// Only the single not-disabled, alive Freebuff credential counts; the
	// disabled one and the one whose liveness check failed do not.
	if got := CountAvailableBoundFreebuffCreds("u1"); got != 1 {
		t.Fatalf("u1 live freebuff count = %d, want 1", got)
	}
	if got := CountAvailableBoundFreebuffCreds("u2"); got != 1 {
		t.Fatalf("u2 live freebuff count = %d, want 1", got)
	}
	if got := CountAvailableBoundFreebuffCreds("nobody"); got != 0 {
		t.Fatalf("unknown user live freebuff count = %d, want 0", got)
	}
	// An entry with no owner is never attributed to anyone.
	if got := CountAvailableBoundFreebuffCreds(""); got != 0 {
		t.Fatalf("empty user id live freebuff count = %d, want 0", got)
	}
	// The shared tier count still reads the Freebuff credential as free-tier
	// (agy + fb-live), which is exactly the conflation this counter fixes.
	if free, pro := CountAvailableBoundCredsByTier("u1"); free != 2 || pro != 1 {
		t.Fatalf("u1 tier counts = free %d / pro %d, want 2 / 1", free, pro)
	}
}

func TestCountAvailableBoundFreebuffCredsUnconfigured(t *testing.T) {
	ConfigureUserCredsFile("")
	t.Cleanup(func() { ConfigureUserCredsFile("") })
	if got := CountAvailableBoundFreebuffCreds("u1"); got != 0 {
		t.Fatalf("unconfigured live freebuff count = %d, want 0", got)
	}
}

// TestAccountTypeForCredentialSeesOwnerlessEntries guards the routing index: a
// credential uploaded outside the portal has no owner_id and still has a tier.
// Leaving those out of the file index made the subscription gate blind to them,
// and the query silently answered "" — which reads as "no label", the one value
// the gate is required to leave alone.
func TestAccountTypeForCredentialSeesOwnerlessEntries(t *testing.T) {
	path := writeUserCreds(t, map[string]any{
		"owned-pro.json":      map[string]any{"owner_id": "u1", "account_type": "pro"},
		"orphan-free.json":    map[string]any{"account_type": "free-tier"},
		"orphan-ultra.json":   map[string]any{"account_type": "ultra"},
		"orphan-nolabel.json": map[string]any{"owner_id": "", "status": "active"},
	})
	ConfigureUserCredsFile(path)
	t.Cleanup(func() { ConfigureUserCredsFile("") })

	tests := []struct {
		file string
		want string
	}{
		{"owned-pro.json", "pro"},
		{"orphan-free.json", "free-tier"},
		{"orphan-ultra.json", "ultra"},
		{"orphan-nolabel.json", ""},
		{"absent.json", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := AccountTypeForCredential(tt.file); got != tt.want {
			t.Errorf("AccountTypeForCredential(%q) = %q, want %q", tt.file, got, tt.want)
		}
	}

	// The owner keyed view is unchanged: an ownerless entry is still attributed
	// to nobody, so it can never reach a holder's daily quota budget.
	if free, pro := CountBoundCredsByTier("u1"); free != 0 || pro != 1 {
		t.Fatalf("u1 tier counts = free %d / pro %d, want 0 / 1", free, pro)
	}
}

// TestUserHoldsGemini4Credential is the caller-side half of the gemini-4 gate:
// the scheduler can only refuse to *route* the family, so a caller with no
// measured credential of its own would otherwise ride someone else's supply.
//
// A plain "pro" label must not pass — the label answers "which plan", not "may
// this account call gemini-4" — and a flag on a credential the pool has disabled
// must not pass either, or a dead credential would keep admitting its owner.
func TestUserHoldsGemini4Credential(t *testing.T) {
	path := writeUserCreds(t, map[string]any{
		"u1-measured.json":  map[string]any{"owner_id": "u1", "account_type": "pro-paid", "gemini4": true, "liveness": "active"},
		"u2-plain.json":     map[string]any{"owner_id": "u2", "account_type": "pro", "liveness": "active"},
		"u3-beta.json":      map[string]any{"owner_id": "u3", "account_type": "free-beta", "gemini4": true, "liveness": "active"},
		"u4-disabled.json":  map[string]any{"owner_id": "u4", "account_type": "free-beta", "gemini4": true, "liveness": "active", "disabled": true},
		"u5-failed.json":    map[string]any{"owner_id": "u5", "account_type": "pro-paid", "gemini4": true, "liveness": "failed"},
		"u6-empty.json":     map[string]any{"owner_id": "u6", "account_type": "", "liveness": "active"},
		"u7-labelonly.json": map[string]any{"owner_id": "u7", "account_type": "pro-paid", "liveness": "active"},
		"orphan.json":       map[string]any{"account_type": "pro-paid", "gemini4": true, "liveness": "active"},
	})
	ConfigureUserCredsFile(path)
	t.Cleanup(func() { ConfigureUserCredsFile("") })

	for _, user := range []string{"u1", "u3"} {
		if !UserHoldsGemini4Credential(user) {
			t.Fatalf("%s holds a live measured credential but was refused", user)
		}
	}
	// u7 carries the pro-paid label with no flag: the old tag scheme would have
	// admitted it, and that is exactly the guess this gate must not make.
	for _, user := range []string{"u2", "u4", "u5", "u6", "u7", "nobody"} {
		if UserHoldsGemini4Credential(user) {
			t.Fatalf("%s has no live measured credential but was admitted", user)
		}
	}
	// The credential-keyed view answers the same way, and an ownerless entry is
	// still visible to it: the scheduler asks about credentials, not owners.
	if !CredentialHasGemini4("orphan.json") {
		t.Fatal("an ownerless measured credential was not visible to the scheduler")
	}
	if CredentialHasGemini4("u7-labelonly.json") || CredentialHasGemini4("absent.json") {
		t.Fatal("a credential without the measured flag answered true")
	}
	// Trailing whitespace in the id is trimmed, so the same holder answers the
	// same way; this is not a second user.
	if !UserHoldsGemini4Credential("  u1  ") {
		t.Fatal("the user id was not trimmed")
	}
	// An unconfigured registry answers false rather than admitting everyone.
	ConfigureUserCredsFile("")
	if UserHoldsGemini4Credential("u1") || CredentialHasGemini4("u1-measured.json") {
		t.Fatal("an unconfigured registry admitted a caller")
	}
}

// TestCountBoundCredsByTierFollowsThePricedPlans pins the daily-budget split:
// free and plus both sit in the free bucket, and only the pro-grade plans earn
// the paid bonus. A suffix is a capability marker and must not move a label
// between buckets, and a label nobody can read must never be paid for.
func TestCountBoundCredsByTierFollowsThePricedPlans(t *testing.T) {
	cases := []struct {
		label    string
		wantFree int
		wantPaid int
		why      string
	}{
		{"free", 1, 0, "the free plan"},
		{"free-beta", 1, 0, "a beta grant is not an upgrade"},
		{"plus", 1, 0, "operator decision: plus is budgeted with free"},
		{"plus-paid", 1, 0, "the suffix does not lift plus out of the free bucket"},
		{"pro", 0, 1, "the paid plan"},
		{"pro-paid", 0, 1, "the suffix rides along with pro"},
		{"elite", 0, 1, "elite is pro-grade"},
		{"g1-ultra-tier", 0, 1, "an unmapped id that still names its plan"},
		{"unknown", 1, 0, "an unreadable label must never be paid for"},
		{"", 1, 0, "no label at all"},
	}
	for _, tc := range cases {
		path := writeUserCreds(t, map[string]any{
			"c.json": map[string]any{"owner_id": "u1", "account_type": tc.label, "liveness": "active"},
		})
		ConfigureUserCredsFile(path)
		free, paid := CountBoundCredsByTier("u1")
		if free != tc.wantFree || paid != tc.wantPaid {
			t.Errorf("CountBoundCredsByTier(%q) = free %d / pro %d, want %d / %d (%s)",
				tc.label, free, paid, tc.wantFree, tc.wantPaid, tc.why)
		}
	}
	ConfigureUserCredsFile("")
}
