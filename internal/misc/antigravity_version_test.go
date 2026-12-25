package misc

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func overrideAntigravityVersionURLsForTest(t *testing.T, hubManifestURL string) func() {
	t.Helper()

	oldHubManifest := antigravityHubLatestManifestURL
	antigravityHubLatestManifestURL = hubManifestURL

	return func() {
		antigravityHubLatestManifestURL = oldHubManifest
	}
}

func overrideAntigravityVersionCacheForTest(t *testing.T, version string, expiry time.Time) func() {
	t.Helper()

	antigravityVersionMu.Lock()
	oldVersion := cachedAntigravityVersion
	oldExpiry := antigravityVersionExpiry
	cachedAntigravityVersion = version
	antigravityVersionExpiry = expiry
	antigravityVersionMu.Unlock()

	return func() {
		antigravityVersionMu.Lock()
		cachedAntigravityVersion = oldVersion
		antigravityVersionExpiry = oldExpiry
		antigravityVersionMu.Unlock()
	}
}

func TestAntigravityLatestVersionUsesCurrentHubFallback(t *testing.T) {
	restore := overrideAntigravityVersionCacheForTest(t, "", time.Time{})
	defer restore()

	version := AntigravityLatestVersion()
	if version != antigravityFallbackVersion {
		t.Fatalf("AntigravityLatestVersion() = %q, want %q", version, antigravityFallbackVersion)
	}
}

// Cloud Code resolves newer models only for clients reporting at least 2.9.0;
// older versions get 404 Requested entity was not found.
func TestAntigravityFallbackVersionMeetsBackendFloor(t *testing.T) {
	const floorMajor, floorMinor = 2, 9

	var major, minor, patch int
	if _, err := fmt.Sscanf(antigravityFallbackVersion, "%d.%d.%d", &major, &minor, &patch); err != nil {
		t.Fatalf("antigravityFallbackVersion = %q is not a dotted version: %v", antigravityFallbackVersion, err)
	}
	if major < floorMajor || (major == floorMajor && minor < floorMinor) {
		t.Fatalf("antigravityFallbackVersion = %q, want at least %d.%d.0", antigravityFallbackVersion, floorMajor, floorMinor)
	}
}

// The short UA reports the pinned build, not whatever the hub manifest last
// said. The cache is deliberately set to a different version here: an identity
// string that follows the newest published release would pair a fresh version
// with the captured changelist, which is a build that never shipped.
func TestAntigravityUserAgentUsesHubFamily(t *testing.T) {
	restore := overrideAntigravityVersionCacheForTest(t, "2.2.1", time.Now().Add(time.Hour))
	defer restore()

	// The platform half follows the captured pair: a Linux deployment must not
	// claim to be a Mac, and it must not invent a Linux desktop that was never
	// observed running this client either.
	osType, arch := antigravityAidevPlatform()
	want := fmt.Sprintf("antigravity/hub/%s %s/%s", antigravityFallbackVersion, osType, arch)
	got := AntigravityUserAgent()
	if got != want {
		t.Fatalf("AntigravityUserAgent() = %q, want %q", got, want)
	}
	// Reverse check: the cached value is a different version, so its presence
	// in the UA would mean the identity string followed the manifest.
	if strings.Contains(got, "2.2.1") {
		t.Fatalf("AntigravityUserAgent() = %q followed the cached version instead of the pinned build", got)
	}
}

func TestAntigravityVersionFromUserAgentParsesHubFamily(t *testing.T) {
	if got := AntigravityVersionFromUserAgent("antigravity/hub/2.2.1 darwin/arm64"); got != "2.2.1" {
		t.Fatalf("AntigravityVersionFromUserAgent() = %q, want %q", got, "2.2.1")
	}
}

func TestAntigravityVersionFromUserAgentParsesLegacyFamily(t *testing.T) {
	if got := AntigravityVersionFromUserAgent("antigravity/1.23.2 windows/amd64"); got != "1.23.2" {
		t.Fatalf("AntigravityVersionFromUserAgent() = %q, want %q", got, "1.23.2")
	}
}

func TestAntigravityLoadCodeAssistUserAgentUsesShortUA(t *testing.T) {
	restore := overrideAntigravityVersionCacheForTest(t, "2.2.1", time.Now().Add(time.Hour))
	defer restore()

	want := AntigravityAidevUserAgent()
	if got := AntigravityLoadCodeAssistUserAgent(""); got != want {
		t.Fatalf("AntigravityLoadCodeAssistUserAgent() = %q, want %q", got, want)
	}
	if got := AntigravityLoadCodeAssistUserAgent(want); got != want {
		t.Fatalf("AntigravityLoadCodeAssistUserAgent(configured) = %q, want %q", got, want)
	}
}

func TestAntigravityAidevUserAgentMatchesNativeCaptureShape(t *testing.T) {
	t.Setenv("ANTIGRAVITY_UA_PLATFORM", "")
	restore := overrideAntigravityVersionCacheForTest(t, "2.8.1", time.Now().Add(time.Hour))
	defer restore()

	got := AntigravityAidevUserAgent()
	osType, arch := antigravityAidevPlatform()
	wantPrefix := fmt.Sprintf("antigravity/hub/%s (aidev_client; os_type=%s; arch=%s; cl=", antigravityFallbackVersion, osType, arch)
	if !strings.HasPrefix(got, wantPrefix) || !strings.HasSuffix(got, ")") {
		t.Fatalf("AntigravityAidevUserAgent() = %q, want prefix %q...", got, wantPrefix)
	}
	// Reverse check: the cache holds 2.8.1, so any occurrence of it means the
	// UA took the manifest version instead of the captured build pair.
	if strings.Contains(got, "2.8.1") {
		t.Fatalf("AntigravityAidevUserAgent() = %q followed the cached version instead of the pinned build", got)
	}
}

// The desktop's language_server builds exactly one User-Agent and uses it on
// every Cloud Code path, onboardUser included. A "google-api-nodejs-client/…"
// tail is not a longer variant of that UA — it names a Node client the desktop
// never runs, so it must not appear.
func TestAntigravityOnboardUserUserAgentUsesTheSameShortUA(t *testing.T) {
	restore := overrideAntigravityVersionCacheForTest(t, "2.2.1", time.Now().Add(time.Hour))
	defer restore()

	want := AntigravityAidevUserAgent()
	if got := AntigravityOnboardUserUserAgent(""); got != want {
		t.Fatalf("AntigravityOnboardUserUserAgent() = %q, want %q", got, want)
	}
	if got := AntigravityOnboardUserUserAgent(want); got != want {
		t.Fatalf("AntigravityOnboardUserUserAgent(configured) = %q, want %q", got, want)
	}
	if strings.Contains(AntigravityOnboardUserUserAgent(""), "google-api-nodejs-client") {
		t.Fatal("the onboard UA still claims to be a Node client")
	}
}

func TestFetchAntigravityLatestVersionUsesHubManifest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hub/latest-arm64-mac.yml":
			if got := r.Header.Get("User-Agent"); got != "electron-builder" {
				t.Errorf("hub manifest User-Agent = %q, want %q", got, "electron-builder")
			}
			if got := r.Header.Get("Cache-Control"); got != "no-cache" {
				t.Errorf("hub manifest Cache-Control = %q, want %q", got, "no-cache")
			}
			w.Header().Set("Content-Type", "application/yaml")
			_, _ = w.Write([]byte("version: 2.2.1\npath: Antigravity-arm64-mac.zip\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	restore := overrideAntigravityVersionURLsForTest(t, server.URL+"/hub/latest-arm64-mac.yml")
	defer restore()

	version, errFetch := fetchAntigravityLatestVersion(context.Background())
	if errFetch != nil {
		t.Fatalf("fetchAntigravityLatestVersion() error = %v", errFetch)
	}
	if version != "2.2.1" {
		t.Fatalf("fetchAntigravityLatestVersion() = %q, want %q", version, "2.2.1")
	}
}

func TestFetchAntigravityLatestVersionReturnsHubManifestError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "temporary outage", http.StatusInternalServerError)
	}))
	defer server.Close()

	restore := overrideAntigravityVersionURLsForTest(t, server.URL+"/hub/latest-arm64-mac.yml")
	defer restore()

	_, errFetch := fetchAntigravityLatestVersion(context.Background())
	if errFetch == nil {
		t.Fatal("fetchAntigravityLatestVersion() error = nil, want error")
	}
}

// The changelist is not decoration: it names one build. A value no shipped
// client reports is precisely the mistake a proxy pretending to be the desktop
// makes, and it is invisible unless asserted on.
func TestAntigravityAidevUserAgentCarriesTheMeasuredChangelist(t *testing.T) {
	t.Setenv("ANTIGRAVITY_UA_PLATFORM", "")
	got := AntigravityAidevUserAgent()
	const wantSuffix = "cl=1029311855)"
	if !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("AntigravityAidevUserAgent() = %q, want suffix %q", got, wantSuffix)
	}
}

// The version and the changelist travel as one pair. Either half alone names a
// build that never shipped, so assert the pair rather than the two halves
// separately: a drift in exactly one of them is what a careless bump produces.
func TestAntigravityAidevUserAgentPairsVersionWithItsChangelist(t *testing.T) {
	t.Setenv("ANTIGRAVITY_UA_PLATFORM", "")
	got := AntigravityAidevUserAgent()
	const wantPair = "antigravity/hub/2.35.2 (aidev_client; os_type=windows; arch=amd64; cl=1029311855)"
	if got != wantPair {
		t.Fatalf("AntigravityAidevUserAgent() = %q, want the measured pair %q", got, wantPair)
	}
}
