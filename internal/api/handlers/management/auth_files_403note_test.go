package management

import "testing"

func TestAuthFileIs403DisableNote(t *testing.T) {
	cases := []struct {
		note string
		want bool
	}{
		{"403 PERMISSION_DENIED UNSUPPORTED_LOCATION: Your current account is not eligible", false}, // region issue, not credential death
		{"403 PERMISSION_DENIED TOS_VIOLATION: service disabled", true},
		{"403 PERMISSION_DENIED VALIDATION_REQUIRED: Verify your account", true},
		{"403 PERMISSION_DENIED: The caller does not have permission", true},
		{"403 banned: account banned by the backend", true}, // freebuff ban auto-disable
		{"403 banned", true},
		{"403 country_blocked: anonymous_network", false}, // egress issue, not credential death
		{"", false},
		{"my custom note", false},
		{"403 something-not-an-error", false},
		{"disabled via management API", false},
	}
	for _, tc := range cases {
		if got := authFileIs403DisableNote(tc.note); got != tc.want {
			t.Errorf("authFileIs403DisableNote(%q) = %v, want %v", tc.note, got, tc.want)
		}
	}
}
