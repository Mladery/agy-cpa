package freebuff

import (
	"errors"
	"strings"
	"testing"
)

// TestParseCredentials is table-driven over the auth record shapes the provider
// accepts: the documented metadata shape, the access_token alias, attribute-only
// records and the missing-credential failures.
func TestParseCredentials(t *testing.T) {
	tests := []struct {
		name       string
		metadata   map[string]any
		attributes map[string]string
		want       Credentials
		wantErr    error
	}{
		{
			name: "metadata auth token with fingerprint and user id",
			metadata: map[string]any{
				"type":             "freebuff",
				"auth_token":       "test-token",
				"fingerprint_id":   "fp-id",
				"fingerprint_hash": "fp-hash",
				"user_id":          "user-1",
				"label":            "Freebuff 1",
			},
			want: Credentials{
				AuthToken:       "test-token",
				UserID:          "user-1",
				FingerprintID:   "fp-id",
				FingerprintHash: "fp-hash",
			},
		},
		{
			name: "access token alias is accepted",
			metadata: map[string]any{
				"access_token": "test-token",
				"user_id":      "user-1",
			},
			want: Credentials{AuthToken: "test-token", UserID: "user-1"},
		},
		{
			name: "fingerprints are optional",
			metadata: map[string]any{
				"auth_token": "test-token",
				"user_id":    "user-1",
			},
			want: Credentials{AuthToken: "test-token", UserID: "user-1"},
		},
		{
			name:       "attributes only record",
			attributes: map[string]string{"api_key": "test-token", "user_id": "user-1"},
			want:       Credentials{AuthToken: "test-token", UserID: "user-1"},
		},
		{
			name:       "metadata values win over attributes",
			metadata:   map[string]any{"auth_token": "metadata-token", "user_id": "metadata-user"},
			attributes: map[string]string{"auth_token": "attribute-token", "user_id": "attribute-user"},
			want:       Credentials{AuthToken: "metadata-token", UserID: "metadata-user"},
		},
		{
			name:       "base url is read from attributes",
			metadata:   map[string]any{"auth_token": "test-token", "user_id": "user-1"},
			attributes: map[string]string{"base_url": "http://127.0.0.1:8080"},
			want:       Credentials{AuthToken: "test-token", UserID: "user-1", BaseURL: "http://127.0.0.1:8080"},
		},
		{
			name:       "base url falls back to metadata",
			metadata:   map[string]any{"auth_token": "test-token", "user_id": "user-1", "base_url": "http://127.0.0.1:9090"},
			attributes: map[string]string{"base_url": " "},
			want:       Credentials{AuthToken: "test-token", UserID: "user-1", BaseURL: "http://127.0.0.1:9090"},
		},
		{
			// The auth file loader drops unknown top-level keys, so the proxy opt-in
			// has to live in metadata or attributes to survive the file rewrite.
			name:     "proxy url is read from metadata",
			metadata: map[string]any{"auth_token": "test-token", "user_id": "user-1", "proxy_url": "http://127.0.0.1:7896"},
			want:     Credentials{AuthToken: "test-token", UserID: "user-1", ProxyURL: "http://127.0.0.1:7896"},
		},
		{
			name:     "proxy-url spelling is accepted",
			metadata: map[string]any{"auth_token": "test-token", "user_id": "user-1", "proxy-url": "socks5://127.0.0.1:1080"},
			want:     Credentials{AuthToken: "test-token", UserID: "user-1", ProxyURL: "socks5://127.0.0.1:1080"},
		},
		{
			name:       "proxy url is read from attributes",
			metadata:   map[string]any{"auth_token": "test-token", "user_id": "user-1"},
			attributes: map[string]string{"proxy-url": "http://127.0.0.1:7897"},
			want:       Credentials{AuthToken: "test-token", UserID: "user-1", ProxyURL: "http://127.0.0.1:7897"},
		},
		{
			name:       "proxy url attribute wins over metadata",
			metadata:   map[string]any{"auth_token": "test-token", "user_id": "user-1", "proxy_url": "http://metadata-proxy:1"},
			attributes: map[string]string{"proxy_url": "http://attribute-proxy:2"},
			want:       Credentials{AuthToken: "test-token", UserID: "user-1", ProxyURL: "http://attribute-proxy:2"},
		},
		{
			name:     "direct proxy opt-in forces direct egress",
			metadata: map[string]any{"auth_token": "test-token", "user_id": "user-1", "proxy_url": "direct"},
			want:     Credentials{AuthToken: "test-token", UserID: "user-1", ProxyURL: "direct"},
		},
		{
			name:     "proxy url is optional",
			metadata: map[string]any{"auth_token": "test-token", "user_id": "user-1"},
			want:     Credentials{AuthToken: "test-token", UserID: "user-1"},
		},
		{
			name:       "whitespace is trimmed",
			attributes: map[string]string{"auth_token": "  test-token  ", "user_id": " user-1 "},
			want:       Credentials{AuthToken: "test-token", UserID: "user-1"},
		},
		{
			name:     "missing token reports a clear error",
			metadata: map[string]any{"user_id": "user-1"},
			wantErr:  ErrMissingAuthToken,
		},
		{
			name:       "blank token reports a clear error",
			attributes: map[string]string{"auth_token": "   ", "user_id": "user-1"},
			wantErr:    ErrMissingAuthToken,
		},
		{
			name:     "missing user id reports a clear error",
			metadata: map[string]any{"auth_token": "test-token"},
			wantErr:  ErrMissingUserID,
		},
		{
			name:     "non string metadata token is not a credential",
			metadata: map[string]any{"auth_token": 12345, "user_id": "user-1"},
			wantErr:  ErrMissingAuthToken,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(tt.metadata, tt.attributes)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Parse() error = %v, want %v", err, tt.wantErr)
				}
				if got != (Credentials{}) {
					t.Fatalf("Parse() credentials = %+v, want zero value on error", got)
				}
				if err == nil || err.Error() == tt.wantErr.Error() {
					t.Fatalf("Parse() error = %v, want an explanatory message", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse() unexpected error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("Parse() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCredentialsValidate(t *testing.T) {
	tests := []struct {
		name    string
		creds   Credentials
		wantErr error
	}{
		{name: "complete", creds: Credentials{AuthToken: "test-token", UserID: "user-1"}},
		{name: "missing token", creds: Credentials{UserID: "user-1"}, wantErr: ErrMissingAuthToken},
		{name: "missing user id", creds: Credentials{AuthToken: "test-token"}, wantErr: ErrMissingUserID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.creds.Validate()
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("Validate() error = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Validate() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// TestModelIDsMatchAgentMapping guards the shared table the model registry uses to
// list Freebuff models against the executor's routing table.
func TestModelIDsMatchAgentMapping(t *testing.T) {
	ids := ModelIDs()
	if len(ids) != len(ModelAgentIDs) {
		t.Fatalf("ModelIDs() returned %d ids, want %d", len(ids), len(ModelAgentIDs))
	}
	for i := 1; i < len(ids); i++ {
		if ids[i-1] >= ids[i] {
			t.Fatalf("ModelIDs() is not sorted: %q >= %q", ids[i-1], ids[i])
		}
	}
	for _, id := range ids {
		agentID, ok := AgentIDForModelID(id)
		if !ok || agentID == "" {
			t.Fatalf("AgentIDForModelID(%q) = %q, %v; want a mapped agent", id, agentID, ok)
		}
	}
	if _, ok := AgentIDForModelID("  Anthropic/Claude-Fable-5 "); !ok {
		t.Fatal("AgentIDForModelID() should match case-insensitively and ignore padding")
	}
	if _, ok := AgentIDForModelID("unknown/model"); ok {
		t.Fatal("AgentIDForModelID() should not resolve an unknown model")
	}
}

// TestRegisteredModelIDsIncludeAliases guards the registry surface: every exposed
// model is registered under its published name and under its "freebuff-" prefixed
// alias, so a client that pins the provider in the model name is routed here.
func TestRegisteredModelIDsIncludeAliases(t *testing.T) {
	raw := ExposedModelIDs()
	registered := RegisteredModelIDs()
	if len(registered) != len(raw)*2 {
		t.Fatalf("RegisteredModelIDs() returned %d ids, want %d", len(registered), len(raw)*2)
	}
	for i := 1; i < len(registered); i++ {
		if registered[i-1] >= registered[i] {
			t.Fatalf("RegisteredModelIDs() is not sorted: %q >= %q", registered[i-1], registered[i])
		}
	}

	seen := make(map[string]struct{}, len(registered))
	for _, id := range registered {
		seen[id] = struct{}{}
	}
	for _, id := range raw {
		alias := ModelAliasPrefix + id
		if _, ok := seen[id]; !ok {
			t.Fatalf("raw model id %q is not registered", id)
		}
		if alias != AliasModelID(id) {
			t.Fatalf("AliasModelID(%q) = %q, want %q", id, AliasModelID(id), alias)
		}
		if _, ok := seen[alias]; !ok {
			t.Fatalf("provider alias %q is not registered", alias)
		}
		// The executor strips the prefix before the table lookup.
		if _, ok := AgentIDForModelID(strings.TrimPrefix(alias, ModelAliasPrefix)); !ok {
			t.Fatalf("alias %q does not resolve to a mapped model", alias)
		}
	}
}

// The exposed DeepSeek model is published under its v4.1 name but must route to the
// upstream v4-flash model and its agent, so the rename stays a presentation concern.
func TestExposedV41FlashRoutesToUpstreamV4Flash(t *testing.T) {
	if got := UpstreamModelForDisplay(ModelV41Flash); got != "deepseek/deepseek-v4-flash" {
		t.Fatalf("UpstreamModelForDisplay(%q) = %q, want deepseek/deepseek-v4-flash", ModelV41Flash, got)
	}
	displayAgent, ok := AgentIDForModelID(ModelV41Flash)
	if !ok {
		t.Fatalf("AgentIDForModelID(%q) did not resolve", ModelV41Flash)
	}
	upstreamAgent, ok := AgentIDForModelID("deepseek/deepseek-v4-flash")
	if !ok {
		t.Fatal("AgentIDForModelID(deepseek/deepseek-v4-flash) did not resolve")
	}
	if displayAgent != upstreamAgent {
		t.Fatalf("v4.1 name routes to agent %q, upstream v4-flash routes to %q", displayAgent, upstreamAgent)
	}
	// A name that is not renamed must pass through untouched.
	if got := UpstreamModelForDisplay("mimo/mimo-v2.5"); got != "mimo/mimo-v2.5" {
		t.Fatalf("UpstreamModelForDisplay(mimo/mimo-v2.5) = %q, want it unchanged", got)
	}
	// The published roster is exactly the exposed set, and it is what the registry lists.
	if len(ExposedModelIDs()) != len(ExposedModelAgentIDs) {
		t.Fatalf("ExposedModelIDs() returned %d ids for %d roster entries", len(ExposedModelIDs()), len(ExposedModelAgentIDs))
	}
	for _, id := range ExposedModelIDs() {
		if _, ok := ExposedModelAgentIDs[id]; !ok {
			t.Fatalf("exposed model %q has no roster entry", id)
		}
	}
}
