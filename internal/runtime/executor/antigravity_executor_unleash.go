package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
)

func newUUID() string { return uuid.NewString() }

// Native Antigravity language servers run an Unleash feature-flag client
// against antigravity-unleash.goog: one register at startup, periodic feature
// fetches and metric posts every 60s, all with UA/appname
// "codeium-language-server". Each served credential runs its own session with
// its own device profile so multi-account deployments do not collapse into a
// single flag-client identity.

const (
	unleashBaseURL         = "https://antigravity-unleash.goog"
	unleashAppName         = "codeium-language-server"
	unleashSDKVersion      = "unleash-client-go:4.5.0"
	unleashClientSpec      = "4.3.1"
	unleashInterval        = 60 * time.Second
	unleashJitterMax       = 15 * time.Second
	unleashProductionToken = "*:production.e44558998bfc35ea9584dc65858e4485fdaa5d7ef46903e0c67712d1"
	unleashRequestTimeout  = 10 * time.Second
)

type unleashSession struct {
	mu       sync.Mutex
	started  bool
	connID   string
	instance string
	client   *http.Client
	stopCh   chan struct{}
}

var (
	unleashSessionsMu sync.Mutex
	unleashSessions   = map[string]*unleashSession{}
)

func (s *unleashSession) headers() [][2]string {
	return [][2]string{
		{"User-Agent", unleashAppName},
		{"UNLEASH-APPNAME", unleashAppName},
		{"UNLEASH-INSTANCEID", s.instance},
		{"UNLEASH-CONNECTION-ID", s.connID},
		{"UNLEASH-INTERVAL", "60000"},
		{"UNLEASH-SDK", unleashSDKVersion},
		{"Authorization", unleashProductionToken},
		{"Accept-Encoding", "gzip"},
	}
}

func (s *unleashSession) post(path string, body any) {
	ctx, cancel := context.WithTimeout(context.Background(), unleashRequestTimeout)
	defer cancel()
	raw, errMarshal := json.Marshal(body)
	if errMarshal != nil {
		return
	}
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost,
		unleashBaseURL+path, bytes.NewReader(raw))
	if errReq != nil {
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for _, kv := range s.headers() {
		httpReq.Header.Set(kv[0], kv[1])
	}
	resp, errDo := s.client.Do(httpReq)
	if errDo != nil {
		log.Debugf("unleash[%s]: %s failed: %v", s.instance, path, errDo)
		return
	}
	drainAndClose(resp)
}

func (s *unleashSession) features() {
	ctx, cancel := context.WithTimeout(context.Background(), unleashRequestTimeout)
	defer cancel()
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodGet,
		unleashBaseURL+"/api/client/features", nil)
	if errReq != nil {
		return
	}
	for _, kv := range s.headers() {
		httpReq.Header.Set(kv[0], kv[1])
	}
	resp, errDo := s.client.Do(httpReq)
	if errDo != nil {
		log.Debugf("unleash[%s]: features failed: %v", s.instance, errDo)
		return
	}
	drainAndClose(resp)
}

func (s *unleashSession) registerBody() map[string]any {
	return map[string]any{
		"appName":      unleashAppName,
		"instanceId":   s.instance,
		"connectionId": s.connID,
		"sdkVersion":   unleashSDKVersion,
		"strategies": []string{
			"default", "applicationHostname", "gradualRolloutRandom",
			"gradualRolloutSessionId", "gradualRolloutUserId",
			"remoteAddress", "userWithId", "flexibleRollout",
		},
		"started":          time.Now().Format("2006-01-02T15:04:05.999999999-07:00"),
		"interval":         60,
		"platformName":     "go",
		"yggdrasilVersion": nil,
		"specVersion":      unleashClientSpec,
	}
}

func (s *unleashSession) metricsBody() map[string]any {
	now := time.Now().UTC()
	return map[string]any{
		"appName":      unleashAppName,
		"instanceId":   s.instance,
		"connectionId": s.connID,
		"bucket": map[string]any{
			"start":   now.Add(-unleashInterval).Format(time.RFC3339),
			"stop":    now.Format(time.RFC3339),
			"toggles": []any{},
		},
	}
}

func (s *unleashSession) loop(profile antigravityDeviceProfile) {
	// Startup register, matching native boot order.
	s.post("/api/client/register", s.registerBody())

	// Jitter the tick so N credentials never fire in the same second.
	jitter := time.Duration(int64(time.Now().UnixNano()) % int64(unleashJitterMax))
	select {
	case <-time.After(unleashJitterMax - jitter):
	case <-s.stopCh:
		return
	}

	ticker := time.NewTicker(unleashInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.features()
			s.post("/api/client/metrics", s.metricsBody())
			_ = profile // hostname identity already encoded in s.instance
		}
	}
}

// startUnleashForCredential launches one heartbeat per credential. Repeated
// calls for the same credential are no-ops; each session carries its own
// device profile (instance id / connection id) and phase.
func startUnleashForCredential(credentialID string) {
	unleashSessionsMu.Lock()
	if _, exists := unleashSessions[credentialID]; exists {
		unleashSessionsMu.Unlock()
		return
	}
	profile := antigravityProfileFor(credentialID)
	sess := &unleashSession{
		connID:   newUUID(),
		instance: profile.Hostname + "\\" + profile.Username,
		client:   &http.Client{Timeout: unleashRequestTimeout},
		stopCh:   make(chan struct{}),
	}
	unleashSessions[credentialID] = sess
	unleashSessionsMu.Unlock()

	go sess.loop(profile)
}
