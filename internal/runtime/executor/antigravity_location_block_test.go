package executor

import (
	"net/http"
	"testing"
)

func TestAntigravityIsLocationBlocked(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		body       string
		want       bool
	}{
		{
			name:       "400 user location not supported",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"User location is not supported"}}`,
			want:       true,
		},
		{
			name:       "403 unsupported_location reason",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"code":403,"message":"Your current account is not eligible for Gemini Code Assist for individuals because it is located in an unsupported region","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_LOCATION"}]}}`,
			want:       true,
		},
		{
			name:       "403 unsupported region in message",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"message":"not eligible for Gemini Code Assist for individuals because it is located in an unsupported region"}}`,
			want:       true,
		},
		{
			name:       "403 TOS_VIOLATION (genuine credential death, not region)",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"message":"This service has been disabled in this account for violation of Terms of Service","status":"PERMISSION_DENIED","details":[{"reason":"TOS_VIOLATION"}]}}`,
			want:       false,
		},
		{
			name:       "403 VALIDATION_REQUIRED (genuine credential issue, not region)",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"message":"Verify your account to continue.","status":"PERMISSION_DENIED","details":[{"reason":"VALIDATION_REQUIRED"}]}}`,
			want:       false,
		},
		{
			name:       "429 rate limit (not location)",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":{"status":"RESOURCE_EXHAUSTED"}}`,
			want:       false,
		},
		{
			name:       "200 ok",
			statusCode: http.StatusOK,
			body:       `{}`,
			want:       false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := antigravityIsLocationBlocked(tc.statusCode, []byte(tc.body)); got != tc.want {
				t.Errorf("antigravityIsLocationBlocked(%d, ...) = %v, want %v", tc.statusCode, got, tc.want)
			}
		})
	}
}

// A 403 with an HTML body is Google's edge/WAF block of the exit IP — the
// request never reached the API, so the credential is NOT defective. It must
// be classified as an edge block (kick node, do not disable the auth file),
// while a JSON API 403 (TOS_VIOLATION etc.) must not.
func TestAntigravity403IsEdgeBlocked(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		body       string
		want       bool
	}{
		{
			name:       "403 Google edge HTML page",
			statusCode: http.StatusForbidden,
			body:       `<!DOCTYPE html><html lang=en><title>Error 403 (Forbidden)!!1</title>`,
			want:       true,
		},
		{
			name:       "403 generic html body",
			statusCode: http.StatusForbidden,
			body:       `<html><body>Access Denied</body></html>`,
			want:       true,
		},
		{
			name:       "403 JSON TOS_VIOLATION (genuine death, not edge)",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"message":"This service has been disabled in this account for violation of Terms of Service","status":"PERMISSION_DENIED","details":[{"reason":"TOS_VIOLATION"}]}}`,
			want:       false,
		},
		{
			name:       "403 JSON VALIDATION_REQUIRED (genuine issue, not edge)",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"message":"Verify your account to continue.","status":"PERMISSION_DENIED","details":[{"reason":"VALIDATION_REQUIRED"}]}}`,
			want:       false,
		},
		{
			name:       "403 JSON unsupported_location (region, not edge)",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"message":"not eligible for Gemini Code Assist for individuals because it is located in an unsupported region","details":[{"reason":"UNSUPPORTED_LOCATION"}]}}`,
			want:       false,
		},
		{
			name:       "429 not edge",
			statusCode: http.StatusTooManyRequests,
			body:       `<html>rate limited</html>`,
			want:       false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := antigravity403IsEdgeBlocked(tc.statusCode, []byte(tc.body)); got != tc.want {
				t.Errorf("antigravity403IsEdgeBlocked(%d, ...) = %v, want %v", tc.statusCode, got, tc.want)
			}
		})
	}
}

// The geo-blocked flag is what turns the wire 400 into another credential
// round, so both directions must hold: the flagged constructor sets it, and the
// plain one (used for genuine request errors on the same status code) must not.
func TestAntigravityGeoBlockedStatusErrFlag(t *testing.T) {
	body := []byte("User location is not supported for the API use.")
	flagged := newAntigravityGeoBlockedStatusErr(http.StatusBadRequest, body)
	if !flagged.GeoBlocked() {
		t.Fatal("the geo-blocked constructor must flag the error")
	}
	if flagged.StatusCode() != http.StatusBadRequest {
		t.Fatalf("StatusCode() = %d, want 400", flagged.StatusCode())
	}
	if flagged.Error() != string(body) {
		t.Fatalf("Error() = %q, want the upstream body", flagged.Error())
	}
	plain := newAntigravityStatusErr(http.StatusBadRequest, body)
	if plain.GeoBlocked() {
		t.Fatal("the plain constructor must not flag the error - a genuine bad request would retry forever")
	}
}
