package auth

import "testing"

// TestIsGemAppAuthOwnedBy pins the rule the scheduler depends on: a browser
// connection belongs to exactly one key, and "no key" never owns one.
func TestIsGemAppAuthOwnedBy(t *testing.T) {
	conn := &Auth{Provider: "gemapp", Attributes: map[string]string{AttrOwnerKey: "sk-a"}}
	cases := []struct {
		name string
		auth *Auth
		key  string
		want bool
	}{
		{"owner matches", conn, "sk-a", true},
		{"other key", conn, "sk-b", false},
		{"no key", conn, "", false},
		{"whitespace key matches after trim", conn, " sk-a ", true},
		{"uploaded auth is not a connection", &Auth{Provider: "antigravity"}, "sk-a", false},
		{"nil auth", nil, "sk-a", false},
		{"missing attribute", &Auth{Provider: "gemapp"}, "sk-a", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsGemAppAuthOwnedBy(tc.auth, tc.key); got != tc.want {
				t.Fatalf("IsGemAppAuthOwnedBy(%v, %q) = %v, want %v", tc.auth, tc.key, got, tc.want)
			}
		})
	}
}

// TestEligibilityRejectsForeignGemAppAuth pins the scheduler-side gate: even
// when the gemapp credential is active and healthy, a request from another key
// must not be allowed to select it.
func TestEligibilityRejectsForeignGemAppAuth(t *testing.T) {
	conn := &Auth{Provider: "gemapp", Status: StatusActive, Attributes: map[string]string{AttrOwnerKey: "sk-owner"}}

	owner := authSelectionEligibility{callerKey: "sk-owner"}
	if !owner.allows(conn) {
		t.Fatal("owner must be allowed to use its own browser connection")
	}
	stranger := authSelectionEligibility{callerKey: "sk-other"}
	if stranger.allows(conn) {
		t.Fatal("another key must not be allowed to use somebody else's browser connection")
	}
	anonymous := authSelectionEligibility{}
	if anonymous.allows(conn) {
		t.Fatal("a request without a key must not be allowed to use a browser connection")
	}
	// Uploaded credentials are unaffected by the gemapp rule.
	uploaded := &Auth{Provider: "antigravity", Status: StatusActive}
	if !stranger.allows(uploaded) {
		t.Fatal("the gemapp rule must not filter non-gemapp credentials")
	}
}
