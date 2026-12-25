// Package misc provides miscellaneous utility functions for the CLI Proxy API server.
package misc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

const (
	// antigravityFallbackVersion is the client version reported when the hub
	// manifest has not been fetched yet or cannot be reached. It matches the
	// desktop shipped on 2026-11-26 (hub 2.35.2); Cloud Code rejects newer
	// models for clients below 2.9.0, so this floor must stay at or above that.
	antigravityFallbackVersion = "2.35.2"
	antigravityVersionCacheTTL = 6 * time.Hour
	antigravityFetchTimeout    = 10 * time.Second

	// AntigravityClientBuildCL is the changelist in the aidev_client UA suffix.
	//
	// There is exactly one value per shipped client, and every install of that
	// build reports it. Verified against hub 2.35.2 (2026-11-26), whose
	// published manifest carries cl=1029311855:
	//
	//	antigravity/hub/2.35.2 (aidev_client; os_type=windows; arch=amd64; cl=1029311855)
	//
	// A number outside that build is not a "nearby build" the backend tolerates:
	// it names a client that never shipped, which is the one thing the UA is
	// used to tell apart.
	AntigravityClientBuildCL = "1029311855"
)

// antigravityAidevPlatform reports the os_type/arch pair the native
// aidev_client suffix carries.
//
// It is pinned to the platform the fingerprint was captured from (Windows
// desktop, 2026-11-21) rather than to runtime.GOOS. The proxy runs on Linux,
// but no Linux capture of this suffix exists, and naming a platform the client
// was never observed on is a guess where a measurement is available. Set
// ANTIGRAVITY_UA_PLATFORM to override the pair for a different capture.
func antigravityAidevPlatform() (osType, arch string) {
	if override := strings.TrimSpace(os.Getenv("ANTIGRAVITY_UA_PLATFORM")); override != "" {
		if idx := strings.IndexByte(override, '/'); idx > 0 && idx < len(override)-1 {
			return override[:idx], override[idx+1:]
		}
	}
	return "windows", "amd64"
}

// AntigravityAidevUserAgent renders the full native content-request UA:
//
//	antigravity/hub/<version> (aidev_client; os_type=<os>; arch=<arch>; cl=<cl>)
func AntigravityAidevUserAgent() string {
	osType, arch := antigravityAidevPlatform()
	return fmt.Sprintf(
		"antigravity/hub/%s (aidev_client; os_type=%s; arch=%s; cl=%s)",
		AntigravityBuildVersion(), osType, arch, AntigravityClientBuildCL,
	)
}

// AntigravityAidevUserAgentWith renders the same UA but with a per-credential
// version and build CL, so multi-account deployments do not share one device
// fingerprint across credentials.
func AntigravityAidevUserAgentWith(version, cl string) string {
	osType, arch := antigravityAidevPlatform()
	if version == "" {
		version = AntigravityBuildVersion()
	}
	if cl == "" {
		cl = AntigravityClientBuildCL
	}
	return fmt.Sprintf(
		"antigravity/hub/%s (aidev_client; os_type=%s; arch=%s; cl=%s)",
		version, osType, arch, cl,
	)
}

// AntigravityBuildVersion is the version half of the impersonated build pair.
//
// The version and the changelist in a UA describe one binary: hub 2.35.2 always
// reports cl=1029311855. Tracking the newest published version while pinning a
// captured changelist would emit "2.35.3 … cl=1029311855", a combination that
// never shipped — the exact signal the mask exists to avoid. So identity
// strings read the captured build, and AntigravityLatestVersion stays an
// observability value: when it drifts past this one, that is the cue to
// re-capture the desktop.
func AntigravityBuildVersion() string {
	return antigravityFallbackVersion
}

var (
	antigravityHubLatestManifestURL = "https://antigravity-hub-auto-updater-974169037036.us-central1.run.app/manifest/latest-arm64-mac.yml"
)

type antigravityHubUpdaterManifest struct {
	Version string `yaml:"version"`
}

var (
	cachedAntigravityVersion = antigravityFallbackVersion
	antigravityVersionMu     sync.RWMutex
	antigravityVersionExpiry time.Time
	antigravityUpdaterOnce   sync.Once
)

// StartAntigravityVersionUpdater starts a background goroutine that periodically refreshes the cached antigravity version.
// This is intentionally decoupled from request execution to avoid blocking executors on version lookups.
func StartAntigravityVersionUpdater(ctx context.Context) {
	antigravityUpdaterOnce.Do(func() {
		go runAntigravityVersionUpdater(ctx)
	})
}

func runAntigravityVersionUpdater(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	ticker := time.NewTicker(antigravityVersionCacheTTL / 2)
	defer ticker.Stop()

	log.Infof("periodic antigravity version refresh started (interval=%s)", antigravityVersionCacheTTL/2)

	refreshAntigravityVersion(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refreshAntigravityVersion(ctx)
		}
	}
}

func refreshAntigravityVersion(ctx context.Context) {
	version, errFetch := fetchAntigravityLatestVersion(ctx)

	antigravityVersionMu.Lock()
	defer antigravityVersionMu.Unlock()

	now := time.Now()

	if errFetch == nil {
		cachedAntigravityVersion = version
		antigravityVersionExpiry = now.Add(antigravityVersionCacheTTL)
		log.WithField("version", version).Info("fetched latest antigravity version")
		return
	}

	if cachedAntigravityVersion == "" || now.After(antigravityVersionExpiry) {
		cachedAntigravityVersion = antigravityFallbackVersion
		antigravityVersionExpiry = now.Add(antigravityVersionCacheTTL)
		log.WithError(errFetch).Warn("failed to refresh antigravity version, using fallback version")
		return
	}

	log.WithError(errFetch).Debug("failed to refresh antigravity version, keeping cached value")
}

// AntigravityLatestVersion returns the cached antigravity version refreshed by StartAntigravityVersionUpdater.
// It falls back to antigravityFallbackVersion if the cache is empty or stale.
func AntigravityLatestVersion() string {
	antigravityVersionMu.RLock()
	if cachedAntigravityVersion != "" && time.Now().Before(antigravityVersionExpiry) {
		v := cachedAntigravityVersion
		antigravityVersionMu.RUnlock()
		return v
	}
	antigravityVersionMu.RUnlock()

	return antigravityFallbackVersion
}

// AntigravityUserAgent returns the User-Agent string used by the Antigravity Hub family.
func AntigravityUserAgent() string {
	osType, arch := antigravityAidevPlatform()
	return fmt.Sprintf("antigravity/hub/%s %s/%s", AntigravityBuildVersion(), osType, arch)
}

func isAntigravityFamilyUserAgent(lower string) bool {
	return strings.HasPrefix(lower, "antigravity/hub/") || strings.HasPrefix(lower, "antigravity/")
}

func antigravityBaseUserAgent(userAgent string) string {
	userAgent = strings.TrimSpace(userAgent)
	if userAgent == "" {
		return AntigravityUserAgent()
	}
	lower := strings.ToLower(userAgent)
	if isAntigravityFamilyUserAgent(lower) {
		if idx := strings.Index(lower, " google-api-nodejs-client/"); idx >= 0 {
			trimmed := strings.TrimSpace(userAgent[:idx])
			if trimmed != "" {
				return trimmed
			}
		}
	}
	return userAgent
}

// AntigravityRequestUserAgent returns the UA used by generate/stream/model-list
// requests. Every path the desktop calls — loadCodeAssist, fetchAvailableModels,
// fetchUserInfo, retrieveUserQuota, generateContent — carries this one form:
//
//	antigravity/hub/2.35.2 (aidev_client; os_type=windows; arch=amd64; cl=1029311855)
func AntigravityRequestUserAgent(userAgent string) string {
	if antigravityBaseUserAgent(userAgent) == AntigravityUserAgent() {
		return AntigravityAidevUserAgent()
	}
	return antigravityBaseUserAgent(userAgent)
}

// AntigravityLoadCodeAssistUserAgent returns the short Antigravity UA used by
// loadCodeAssist requests.
func AntigravityLoadCodeAssistUserAgent(userAgent string) string {
	return AntigravityRequestUserAgent(userAgent)
}

// AntigravityOnboardUserUserAgent returns the UA used by onboardUser requests.
//
// It is the same short aidev_client form as every other Cloud Code call: the
// desktop's language_server builds one User-Agent and one only, and never
// appends a Node client token. A longer "google-api-nodejs-client/…" tail names
// a client that does not exist, so it is not emitted.
func AntigravityOnboardUserUserAgent(userAgent string) string {
	return AntigravityRequestUserAgent(userAgent)
}

// AntigravityVersionFromUserAgent extracts the Antigravity version prefix from
// either the short or long Antigravity UA forms.
func AntigravityVersionFromUserAgent(userAgent string) string {
	base := antigravityBaseUserAgent(userAgent)
	lower := strings.ToLower(base)
	if strings.HasPrefix(lower, "antigravity/hub/") {
		rest := base[len("antigravity/hub/"):]
		if idx := strings.IndexAny(rest, " 	"); idx >= 0 {
			rest = rest[:idx]
		}
		rest = strings.TrimSpace(rest)
		if rest == "" {
			return AntigravityLatestVersion()
		}
		return rest
	}
	const legacyPrefix = "antigravity/"
	if !strings.HasPrefix(lower, legacyPrefix) {
		return AntigravityLatestVersion()
	}
	rest := base[len(legacyPrefix):]
	if idx := strings.IndexAny(rest, " 	"); idx >= 0 {
		rest = rest[:idx]
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return AntigravityLatestVersion()
	}
	return rest
}

func fetchAntigravityLatestVersion(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	client := &http.Client{Timeout: antigravityFetchTimeout}
	return fetchAntigravityHubLatestManifestVersion(ctx, client)
}

func fetchAntigravityHubLatestManifestVersion(ctx context.Context, client *http.Client) (string, error) {
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodGet, antigravityHubLatestManifestURL, nil)
	if errReq != nil {
		return "", fmt.Errorf("build antigravity Hub updater manifest request: %w", errReq)
	}
	httpReq.Header.Set("User-Agent", "electron-builder")
	httpReq.Header.Set("Cache-Control", "no-cache")

	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		return "", fmt.Errorf("fetch antigravity Hub updater manifest: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Warn("antigravity Hub updater manifest response body close error")
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("antigravity Hub updater manifest returned status %d", resp.StatusCode)
	}

	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if errRead != nil {
		return "", fmt.Errorf("read antigravity Hub updater manifest: %w", errRead)
	}

	var manifest antigravityHubUpdaterManifest
	if errDecode := yaml.Unmarshal(raw, &manifest); errDecode != nil {
		return "", fmt.Errorf("decode antigravity Hub updater manifest: %w", errDecode)
	}

	version := strings.TrimSpace(manifest.Version)
	if version == "" {
		return "", errors.New("antigravity Hub updater manifest returned empty version")
	}
	if !isValidAntigravitySemVersion(version) {
		return "", fmt.Errorf("antigravity Hub updater manifest returned invalid version %q", version)
	}
	return version, nil
}

func isValidAntigravitySemVersion(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return false
	}

	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, ch := range part {
			if ch < '0' || ch > '9' {
				return false
			}
		}
	}

	return true
}
