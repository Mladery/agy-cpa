package config

import "testing"

// TestSessionAffinityIdentityScopeValueNormalizesUnknownValues pins the acceptance criterion
// that only "caller" selects the caller-scoped affinity key: an unset, empty, or unrecognized
// value all resolve to "conversation", which is today's behaviour.
func TestSessionAffinityIdentityScopeValueNormalizesUnknownValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		scope string
		want  string
	}{
		{name: "unset", scope: "", want: SessionAffinityIdentityScopeConversation},
		{name: "conversation", scope: SessionAffinityIdentityScopeConversation, want: SessionAffinityIdentityScopeConversation},
		{name: "conversation padded", scope: "  conversation\t", want: SessionAffinityIdentityScopeConversation},
		{name: "caller", scope: SessionAffinityIdentityScopeCaller, want: SessionAffinityIdentityScopeCaller},
		{name: "caller upper case", scope: "CALLER", want: SessionAffinityIdentityScopeCaller},
		{name: "caller padded", scope: " caller ", want: SessionAffinityIdentityScopeCaller},
		{name: "invalid", scope: "tenant", want: SessionAffinityIdentityScopeConversation},
		{name: "invalid caller-like", scope: "callers", want: SessionAffinityIdentityScopeConversation},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			routing := RoutingConfig{SessionAffinityIdentityScope: test.scope}
			if got := routing.SessionAffinityIdentityScopeValue(); got != test.want {
				t.Fatalf("SessionAffinityIdentityScopeValue() = %q, want %q", got, test.want)
			}
		})
	}
}

// TestSessionAffinityIdentityScopeZeroValueKeepsConversationBehaviour documents the default a
// configuration without the key produces.
func TestSessionAffinityIdentityScopeZeroValueKeepsConversationBehaviour(t *testing.T) {
	t.Parallel()

	var routing RoutingConfig
	if got := routing.SessionAffinityIdentityScopeValue(); got != SessionAffinityIdentityScopeConversation {
		t.Fatalf("zero-value routing scope = %q, want %q", got, SessionAffinityIdentityScopeConversation)
	}
}
