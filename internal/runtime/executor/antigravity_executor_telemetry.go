package executor

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// Native Antigravity clients accompany model traffic with lightweight
// control-plane calls (listExperiments before, recordCodeAssistMetrics after).
// Omitting them truncates the behavioral surface and makes proxied credentials
// cluster away from native ones in per-account request statistics. This file
// reproduces those calls with the same shapes seen on native captures.

const (
	antigravityListExperimentsPath     = "/v1internal:listExperiments"
	antigravityRecordTrajectoryPath    = "/v1internal:recordTrajectoryAnalytics"
	antigravityTelemetryTimeout        = 5 * time.Second
	antigravityExperimentRefreshPeriod = 30 * time.Minute
)

var (
	antigravityTelemetryOnce   sync.Once
	antigravityLastExperiments time.Time
	antigravityExperimentsMu   sync.Mutex
)

// postAntigravityControlPlane issues one fire-and-forget control-plane POST.
// Failures are logged at debug level only; telemetry must never break traffic.
func (e *AntigravityExecutor) postAntigravityControlPlane(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	token, baseURL, path, ua string,
	body map[string]any,
) {
	if e == nil || auth == nil || token == "" {
		return
	}
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), antigravityTelemetryTimeout)
		defer cancel()
		raw, errMarshal := json.Marshal(body)
		if errMarshal != nil {
			return
		}
		url := strings.TrimSuffix(baseURL, "/") + path
		httpReq, errReq := http.NewRequestWithContext(bgCtx, http.MethodPost, url, strings.NewReader(string(raw)))
		if errReq != nil {
			return
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer "+token)
		httpReq.Header.Set("User-Agent", ua)
		httpReq.Header.Set("Accept-Encoding", "gzip")
		client := newAntigravityHTTPClient(bgCtx, e.cfg, auth, antigravityTelemetryTimeout)
		resp, errDo := client.Do(httpReq)
		if errDo != nil {
			log.Debugf("antigravity telemetry: %s failed: %v", path, errDo)
			return
		}
		drainAndClose(resp)
		log.Debugf("antigravity telemetry: %s status=%d", path, resp.StatusCode)
	}()
}

func drainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	buf := make([]byte, 512)
	for {
		if _, errRead := resp.Body.Read(buf); errRead != nil {
			break
		}
	}
	_ = resp.Body.Close()
}

// maybeListExperiments refreshes the experiment set at most once per period,
// mirroring the native cadence where listExperiments precedes model traffic.
func (e *AntigravityExecutor) maybeListExperiments(auth *cliproxyauth.Auth, token, baseURL, ua string) {
	antigravityTelemetryOnce.Do(func() {})
	antigravityExperimentsMu.Lock()
	stale := time.Since(antigravityLastExperiments) > antigravityExperimentRefreshPeriod
	if stale {
		antigravityLastExperiments = time.Now()
	}
	antigravityExperimentsMu.Unlock()
	if !stale {
		return
	}
	e.postAntigravityControlPlane(context.Background(), auth, token, baseURL,
		antigravityListExperimentsPath, ua,
		map[string]any{"metadata": map[string]string{"updateChannel": "stable"}})
}

// maybeListExperimentsWithUA is the per-credential-UA variant used by Execute.
func (e *AntigravityExecutor) maybeListExperimentsWithUA(auth *cliproxyauth.Auth, token, baseURL, ua string) {
	e.maybeListExperiments(auth, token, baseURL, ua)
}
