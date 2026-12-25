package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// TestTruncateSessionIDHashesValue pins the log form: "type:" plus the first 8 hex
// characters of the SHA-256 of the value, so the printed token identifies the binding
// without being reversible and without ever exposing the raw session value.
func TestTruncateSessionIDHashesValue(t *testing.T) {
	t.Parallel()

	digest := func(value string) string {
		sum := sha256.Sum256([]byte(value))
		return hex.EncodeToString(sum[:])[:8]
	}

	tests := []struct {
		name     string
		id       string
		want     string
		rawValue string
	}{
		{
			name:     "derived identity",
			id:       "derived:ctx:v1:9f3c1a02d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f",
			want:     "derived:" + digest("ctx:v1:9f3c1a02d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f"),
			rawValue: "ctx:v1:9f3c1a02d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f",
		},
		{
			name:     "claude session",
			id:       "claude:1de4b7c9-1111-2222-3333-444455556666",
			want:     "claude:" + digest("1de4b7c9-1111-2222-3333-444455556666"),
			rawValue: "1de4b7c9-1111-2222-3333-444455556666",
		},
		{
			name:     "unprefixed value is hashed whole",
			id:       "plain-session-identifier",
			want:     digest("plain-session-identifier"),
			rawValue: "plain-session-identifier",
		},
		{
			name: "empty identity stays empty",
			id:   "",
			want: "",
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := truncateSessionID(test.id)
			if got != test.want {
				t.Fatalf("truncateSessionID(%q) = %q, want %q", test.id, got, test.want)
			}
			if test.id != "" {
				prefix := ""
				if separator := strings.Index(test.id, ":"); separator >= 0 {
					prefix = test.id[:separator+1]
				}
				hashPart := strings.TrimPrefix(got, prefix)
				if len(hashPart) != 8 {
					t.Fatalf("truncateSessionID(%q) = %q, hash part %q is not 8 characters", test.id, got, hashPart)
				}
			}
			if test.rawValue != "" && strings.Contains(got, test.rawValue) {
				t.Fatalf("truncateSessionID(%q) leaked the raw value: %q", test.id, got)
			}
		})
	}
}

// TestTruncateSessionIDStableAndDistinct checks the two properties the log lines rely on:
// the same identity always prints the same token, and different identities (or different
// namespaces holding the same value) print different tokens.
func TestTruncateSessionIDStableAndDistinct(t *testing.T) {
	t.Parallel()

	if first, second := truncateSessionID("derived:ctx:v1:abc"), truncateSessionID("derived:ctx:v1:abc"); first != second {
		t.Fatalf("same identity printed differently: %q vs %q", first, second)
	}
	if first, second := truncateSessionID("derived:ctx:v1:abc"), truncateSessionID("derived:ctx:v1:abd"); first == second {
		t.Fatalf("different identities printed identically: %q", first)
	}
	if first, second := truncateSessionID("derived:shared-value"), truncateSessionID("claude:shared-value"); first == second {
		t.Fatalf("namespaces printed identically: %q", first)
	}
}
