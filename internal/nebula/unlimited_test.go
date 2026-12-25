package nebula

import (
	"testing"
)

// freshUnlimited points NEBULA_HOME at a temp dir and clears the daily quota so
// each case starts from an empty ledger.
func freshUnlimited(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("NEBULA_HOME", home)
	if _, err := SaveSettings(true, 2); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	resetQuota()
	t.Cleanup(func() { resetQuota() })
	return home
}

// An unlimited caller is neither refused nor counted. Counting would render a
// shrinking quota tile for an account that has no limit, which reads as a limit
// that is merely far away.
func TestUnlimitedCallerIsNotCharged(t *testing.T) {
	freshUnlimited(t)
	if _, err := SaveUnlimited([]string{"9001"}); err != nil {
		t.Fatalf("save unlimited: %v", err)
	}

	for i := 0; i < 6; i++ {
		if _, err := takeQuota("9001"); err != nil {
			t.Fatalf("call %d refused: %v (unlimited caller must never hit the limit)", i+1, err)
		}
	}
	if got := QuotaFor("9001").Used; got != 0 {
		t.Fatalf("used = %d, want 0 (unlimited callers are not metered)", got)
	}
}

// The same ledger still refuses an ordinary caller at the configured limit, so
// the exemption above cannot quietly be global.
func TestUnlimitedDoesNotLeakToOtherCallers(t *testing.T) {
	freshUnlimited(t)
	if _, err := SaveUnlimited([]string{"9001"}); err != nil {
		t.Fatalf("save unlimited: %v", err)
	}
	if _, err := takeQuota("2002"); err != nil {
		t.Fatalf("first metered call: %v", err)
	}
	if _, err := takeQuota("2002"); err != nil {
		t.Fatalf("second metered call: %v", err)
	}
	if _, err := takeQuota("2002"); err != ErrQuotaSpent {
		t.Fatalf("third metered call err = %v, want ErrQuotaSpent (limit 2)", err)
	}
}

// The quota view must report "no cap" the way the rest of the system spells it
// (limit 0), so the portal's existing `N / 不限` branch renders instead of a
// progress bar against a ceiling that is about to fill.
func TestUnlimitedCallerReportsNoCap(t *testing.T) {
	freshUnlimited(t)
	if _, err := SaveUnlimited([]string{"9001"}); err != nil {
		t.Fatalf("save unlimited: %v", err)
	}
	one := QuotaFor("9001")
	if !one.Unlimited {
		t.Fatalf("Unlimited = false, want true")
	}
	if one.Limit != 0 || one.Remaining != 0 {
		t.Fatalf("limit/remaining = %d/%d, want 0/0", one.Limit, one.Remaining)
	}
	two := QuotaFor("2002")
	if two.Unlimited {
		t.Fatalf("ordinary caller reported unlimited")
	}
	if two.Limit != 2 {
		t.Fatalf("ordinary limit = %d, want 2 (the configured package)", two.Limit)
	}
}

// The anonymous bucket is shared by every caller the gateway could not
// identify, so it must never be privileged even if the operator lists it.
func TestUnlimitedIgnoresAnonymousBucket(t *testing.T) {
	freshUnlimited(t)
	if _, err := SaveUnlimited([]string{""}); err != nil {
		t.Fatalf("save unlimited: %v", err)
	}
	if len(loadSettings().Unlimited) != 0 {
		t.Fatalf("Unlimited = %v, want empty (blank ids dropped)", loadSettings().Unlimited)
	}
}

// The partial writers (switch, proxy, alias rules) construct a Settings literal
// that omits Unlimited; saving through them must not erase the list.
func TestUnlimitedSurvivesPartialSettingsWrites(t *testing.T) {
	freshUnlimited(t)
	if _, err := SaveUnlimited([]string{"9001"}); err != nil {
		t.Fatalf("save unlimited: %v", err)
	}
	if _, err := SaveSettings(true, 7); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	if _, err := SaveProxyURL("http://127.0.0.1:7890"); err != nil {
		t.Fatalf("save proxy: %v", err)
	}
	if _, err := SaveAliasRules([]string{"kiro-"}); err != nil {
		t.Fatalf("save alias rules: %v", err)
	}
	got := loadSettings()
	if len(got.Unlimited) != 1 || got.Unlimited[0] != "9001" {
		t.Fatalf("Unlimited = %v, want [9001] after partial writes", got.Unlimited)
	}
	if got.DailyLimit != 7 || got.ProxyURL == "" {
		t.Fatalf("partial writes clobbered each other: limit=%d proxy=%q", got.DailyLimit, got.ProxyURL)
	}
}

// An explicit empty list is a real value: it removes the exemption.
func TestSaveUnlimitedClearsWithEmptyList(t *testing.T) {
	freshUnlimited(t)
	if _, err := SaveUnlimited([]string{"9001"}); err != nil {
		t.Fatalf("save unlimited: %v", err)
	}
	if _, err := SaveUnlimited([]string{}); err != nil {
		t.Fatalf("clear unlimited: %v", err)
	}
	if got := loadSettings().Unlimited; len(got) != 0 {
		t.Fatalf("Unlimited = %v, want empty", got)
	}
	if _, err := takeQuota("9001"); err != nil {
		t.Fatalf("first call after clearing: %v", err)
	}
	if _, err := takeQuota("9001"); err != nil {
		t.Fatalf("second call after clearing: %v", err)
	}
	if _, err := takeQuota("9001"); err != ErrQuotaSpent {
		t.Fatalf("third call err = %v, want ErrQuotaSpent (exemption cleared)", err)
	}
}
