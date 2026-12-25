package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	freebuffauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/freebuff"
	log "github.com/sirupsen/logrus"
)

// The telemetry surface below mirrors one captured session of the official
// Freebuff CLI (51 flows, of which exactly one was a chat completion). The CLI is
// a chatty client: it polls health, keeps its session heartbeating, uploads log
// records and PostHog analytics, checks its streak and account, and validates its
// agent catalog once. Replaying that surface is what keeps a credential looking
// like the real client instead of a bare API caller.
//
// Every constant here was extracted from the capture; the endpoints carry the
// User-Agent the CLI used for them ("Bun/1.3.14" for the JSON API, the PostHog
// client UA for the analytics batch, "Freebuff-CLI/<version>" for the ad surface).
const (
	freebuffHealthPath    = "/api/healthz"
	freebuffUsageLogsPath = "/api/logs"
	freebuffMePath        = "/api/v1/me"
	freebuffStreakPath    = "/api/v1/freebuff/streak"
	freebuffValidatePath  = "/api/agents/validate"
	freebuffAdsPolicyPath = "/api/v1/ads/policy"
	freebuffAdsProposal   = "/api/v1/ads/proposal"
	freebuffAdsPath       = "/api/v1/ads"
	freebuffAdsImpPath    = "/api/v1/ads/impression"

	// freebuffTelemetryUserAgent is the CLI's Bun based UA for its JSON endpoints.
	freebuffTelemetryUserAgent = "Bun/1.3.14"
	// freebuffPostHogUserAgent is the UA of the CLI's bundled posthog-node client.
	freebuffPostHogUserAgent = "posthog-node/5.11.0"
	// freebuffPostHogLibrary mirrors the library name in the batch entries.
	freebuffPostHogLibrary = "posthog-node"
	// freebuffPostHogLibraryVersion mirrors the library version in the batch entries.
	freebuffPostHogLibraryVersion = "5.11.0"
	// freebuffAdsUserAgent is the UA the CLI used for the ad surface.
	freebuffAdsUserAgent = "Freebuff-CLI/0.0.172"
	// freebuffAdsVersion is the CLI version reported in the telemetry payloads.
	freebuffAdsVersion = "0.0.172"
	// freebuffAdsBrowserUserAgent is the browser UA the CLI reported in its ad
	// requests (the CLI renders the waiting room in an embedded browser).
	freebuffAdsBrowserUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/151.0.0.0 Safari/537.36"

	// freebuffPostHogKey is the CLI's public PostHog project key. It ships inside
	// the client binary and is not a secret, but it is required for the analytics
	// batch to be accepted.
	freebuffPostHogKey = "phc_tug7g8yc10qNestK14QV8WyKwjfEl6vwzIbJkBdqeHS"

	// freebuffTelemetryTick is how often the reporter checks its cadence timers.
	freebuffTelemetryTick = 5 * time.Second
	// freebuffTelemetryRequestTimeout bounds one telemetry call.
	freebuffTelemetryRequestTimeout = 20 * time.Second
)

// Telemetry event names taken from the captured CLI vocabulary. Inventing new
// names would make the log batches stand out, so only observed ones are used.
const (
	freebuffEventAppLaunched  = "cli.app_launched"
	freebuffEventFingerprint  = "cli.fingerprint_generated"
	freebuffEventMessageSent  = "message_sent"
	freebuffEventActiveMinute = "product_active_minute"
)

// freebuffTelemetry replays the CLI's background traffic for one credential. It
// starts once the credential has a session and stops when that session's hour is
// over; every call is paced through the shared single-flight guard, so telemetry
// can never race or delay a client request.
type freebuffTelemetry struct {
	executor *FreebuffExecutor
	authKey  string
	creds    freebuffauth.Credentials
	guard    *freebuffGuard

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

// freebuffTelemetryRegistry owns the reporter of every active credential.
type freebuffTelemetryRegistry struct {
	mu      sync.Mutex
	entries map[string]*freebuffTelemetry
}

func newFreebuffTelemetryRegistry() *freebuffTelemetryRegistry {
	return &freebuffTelemetryRegistry{entries: map[string]*freebuffTelemetry{}}
}

// ensure starts the reporter of a credential unless it is already running. The
// reporter is only ever started for a credential that just obtained a session, so
// no upstream call happens at startup or speculatively.
func (r *freebuffTelemetryRegistry) ensure(executor *FreebuffExecutor, authKey string, creds freebuffauth.Credentials, guard *freebuffGuard) {
	if r == nil || executor == nil || authKey == "" {
		return
	}
	if !executor.cfg.FreebuffSettings().TelemetryEnabled() {
		return
	}
	r.mu.Lock()
	if _, ok := r.entries[authKey]; ok {
		r.mu.Unlock()
		return
	}
	entry := &freebuffTelemetry{
		executor: executor,
		authKey:  authKey,
		creds:    creds,
		guard:    guard,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	r.entries[authKey] = entry
	r.mu.Unlock()

	log.WithField("provider", freebuffauth.ProviderKey).Info("freebuff telemetry: starting the CLI mirror reporter")
	go entry.run()
}

// stop ends the reporter of a credential, if any.
func (r *freebuffTelemetryRegistry) stop(authKey string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	entry := r.entries[authKey]
	delete(r.entries, authKey)
	r.mu.Unlock()
	if entry != nil {
		entry.stop()
	}
}

// stopAll ends every reporter.
func (r *freebuffTelemetryRegistry) stopAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	entries := make([]*freebuffTelemetry, 0, len(r.entries))
	for _, entry := range r.entries {
		entries = append(entries, entry)
	}
	r.entries = map[string]*freebuffTelemetry{}
	r.mu.Unlock()
	for _, entry := range entries {
		entry.stop()
	}
}

func (t *freebuffTelemetry) stop() {
	if t == nil {
		return
	}
	t.stopOnce.Do(func() { close(t.stopCh) })
}

// run drives the cadence. It exits as soon as the credential's session is gone,
// which bounds the reporter's lifetime to the session hour.
func (t *freebuffTelemetry) run() {
	defer close(t.doneCh)
	ticker := time.NewTicker(freebuffTelemetryTick)
	defer ticker.Stop()
	for {
		select {
		case <-t.stopCh:
			return
		case <-ticker.C:
			if !t.sessionAlive() {
				log.WithField("provider", freebuffauth.ProviderKey).Debug("freebuff telemetry: session ended, stopping the reporter")
				t.executor.telemetry.stop(t.authKey)
				return
			}
			t.tick()
		}
	}
}

// sessionAlive reports whether the credential still holds a usable session.
func (t *freebuffTelemetry) sessionAlive() bool {
	state := t.guard.state(t.authKey)
	if state.Session == nil || strings.TrimSpace(state.Session.InstanceID) == "" {
		return false
	}
	expires := freebuffStateTime(state.Session.ExpiresAt)
	if expires.IsZero() {
		return true
	}
	return expires.After(t.guard.now())
}

// tick sends every telemetry call that is due. Failures are logged at debug level
// and never propagate: telemetry must not be able to fail a client request.
func (t *freebuffTelemetry) tick() {
	settings := t.executor.cfg.FreebuffSettings()
	now := t.guard.now()
	state := t.guard.state(t.authKey)

	// The session heartbeat is the one call that must be reliable: it is what keeps
	// the credential's session alive while the client is idle.
	if state.Session != nil && due(now, state.Session.LastHeartbeat, settings.HeartbeatInterval, 0) {
		t.heartbeat()
	}

	if due(now, state.LastHealthAt, settings.HealthInterval, 0.2) {
		t.note(func(s *freebuffCredentialState) { s.LastHealthAt = freebuffStateTimeString(now) })
		t.send(freebuffTelemetryCall{
			name:   "healthz",
			method: http.MethodGet,
			path:   freebuffHealthPath,
		})
	}
	if due(now, state.LastLogsAt, settings.LogInterval, 0) {
		t.note(func(s *freebuffCredentialState) { s.LastLogsAt = freebuffStateTimeString(now) })
		t.send(freebuffTelemetryCall{
			name:    "logs",
			method:  http.MethodPost,
			path:    freebuffUsageLogsPath,
			payload: t.logsPayload(now),
		})
	}
	if due(now, state.LastAnalyticsAt, settings.AnalyticsInterval, 0) {
		t.note(func(s *freebuffCredentialState) { s.LastAnalyticsAt = freebuffStateTimeString(now) })
		t.send(freebuffTelemetryCall{
			name:    "analytics",
			method:  http.MethodPost,
			url:     strings.TrimRight(settings.AnalyticsHost, "/") + "/batch/",
			userAgt: freebuffPostHogUserAgent,
			payload: t.analyticsPayload(now),
		})
	}
	if due(now, state.LastStreakAt, settings.StreakInterval, 0) {
		t.note(func(s *freebuffCredentialState) { s.LastStreakAt = freebuffStateTimeString(now) })
		t.send(freebuffTelemetryCall{
			name:   "streak",
			method: http.MethodGet,
			path:   freebuffStreakPath,
		})
	}
	if due(now, state.LastMeAt, settings.MeInterval, 0) {
		t.note(func(s *freebuffCredentialState) { s.LastMeAt = freebuffStateTimeString(now) })
		t.send(freebuffTelemetryCall{
			name:   "me",
			method: http.MethodGet,
			path:   freebuffMePath,
		})
	}
	if !state.ValidateDone {
		t.note(func(s *freebuffCredentialState) { s.ValidateDone = true })
		t.send(freebuffTelemetryCall{
			name:      "agents-validate",
			method:    http.MethodPost,
			path:      freebuffValidatePath,
			payload:   t.validatePayload(),
			anonymous: true,
		})
	}
	if settings.Ads && due(now, state.LastAdsAt, settings.LogInterval, 0) {
		t.note(func(s *freebuffCredentialState) { s.LastAdsAt = freebuffStateTimeString(now) })
		t.send(freebuffTelemetryCall{
			name:   "ads-policy",
			method: http.MethodGet,
			path:   freebuffAdsPolicyPath,
		})
		t.send(freebuffTelemetryCall{
			name:    "ads",
			method:  http.MethodPost,
			path:    freebuffAdsPath,
			userAgt: freebuffAdsUserAgent,
			payload: t.adsPayload(),
		})
		// No impression is sent: the CLI only posts an impression for an ad it
		// actually rendered in its waiting room, and the provider renders none.
	}
}

// due reports whether a cadence timer elapsed. A zero timestamp means the call was
// never sent, so it is due immediately (the capture shows the CLI calling these
// endpoints right after it starts).
func due(now time.Time, lastRaw string, interval time.Duration, jitterFraction float64) bool {
	if interval <= 0 {
		return false
	}
	effective := interval
	if jitterFraction > 0 {
		span := int64(float64(interval) * jitterFraction)
		if span > 0 {
			effective = interval + time.Duration(rand.Int63n(2*span+1)) - time.Duration(span)
		}
	}
	last := freebuffStateTime(lastRaw)
	if last.IsZero() {
		return true
	}
	return !now.Before(last.Add(effective))
}

func (t *freebuffTelemetry) note(mutate func(*freebuffCredentialState)) {
	t.guard.update(t.authKey, mutate)
}

// freebuffTelemetryCall describes one fire-and-forget CLI call.
type freebuffTelemetryCall struct {
	name    string
	method  string
	path    string
	url     string
	userAgt string
	payload []byte
	// anonymous marks the calls the captured CLI sent without an Authorization
	// header: the PostHog batch carries its project key in the body, and
	// agents/validate was sent unauthenticated.
	anonymous bool
}

// send performs one telemetry call. It runs through the same guard as every other
// upstream call, so it is serialized with the client's requests and paced.
func (t *freebuffTelemetry) send(call freebuffTelemetryCall) {
	target := call.url
	if target == "" {
		target = t.creds.BaseURL + call.path
	}
	var body *bytes.Reader
	if len(call.payload) > 0 {
		body = bytes.NewReader(call.payload)
	} else {
		body = bytes.NewReader(nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), freebuffTelemetryRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, call.method, target, body)
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff telemetry: build %s request failed: %v", call.name, err)
		return
	}
	if len(call.payload) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	// Only the JSON API is authenticated; the PostHog batch carries its key in the
	// body and the CLI sent no Authorization header for it, and neither did it for
	// the agent validation call.
	if !call.anonymous && !strings.Contains(target, "/batch/") {
		req.Header.Set("Authorization", "Bearer "+t.creds.AuthToken)
	}
	if call.userAgt != "" {
		req.Header.Set("User-Agent", call.userAgt)
	} else {
		req.Header.Set("User-Agent", freebuffTelemetryUserAgent)
	}

	release, err := t.guard.beginUpstream(ctx, t.authKey)
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff telemetry: %s cancelled before send: %v", call.name, err)
		return
	}
	defer release()

	resp, err := t.executor.newUpstreamHTTPClient(ctx, t.creds).Do(req)
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff telemetry: %s failed: %v", call.name, err)
		return
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff telemetry: close %s body failed: %v", call.name, errClose)
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.WithFields(log.Fields{
			"provider": freebuffauth.ProviderKey,
			"endpoint": call.name,
			"status":   resp.StatusCode,
		}).Debug("freebuff telemetry: call was rejected")
		return
	}
	log.WithFields(log.Fields{
		"provider": freebuffauth.ProviderKey,
		"endpoint": call.name,
	}).Debug("freebuff telemetry: call sent")
}

// heartbeat renews the credential's session with the CLI's compact-session GET and
// refreshes both the session cache and the persisted bookkeeping, so the session
// stays alive and stays reusable for the whole hour.
func (t *freebuffTelemetry) heartbeat() {
	state := t.guard.state(t.authKey)
	if state.Session == nil || strings.TrimSpace(state.Session.InstanceID) == "" {
		return
	}
	book := state.Session
	instanceID := strings.TrimSpace(book.InstanceID)
	ctx, cancel := context.WithTimeout(context.Background(), freebuffTelemetryRequestTimeout)
	defer cancel()
	transport := &freebuffTransport{
		executor: t.executor,
		http:     t.executor.newUpstreamHTTPClient(ctx, t.creds),
		creds:    t.creds,
		authKey:  t.authKey,
	}
	refreshed, err := transport.refreshSession(ctx, freebuffSessionState{
		instanceID: instanceID,
		expiresAt:  freebuffStateTime(book.ExpiresAt),
	})
	if err != nil {
		log.WithFields(log.Fields{
			"provider":    freebuffauth.ProviderKey,
			"instance_id": instanceID,
		}).Debugf("freebuff telemetry: session heartbeat failed: %v", err)
		return
	}
	if existing, ok := t.executor.sessions.get(freebuffSessionKey(t.authKey, book.Model)); ok {
		refreshed.clientID = existing.state.clientID
	}
	t.executor.sessions.put(freebuffSessionEntry{
		authKey: t.authKey,
		model:   book.Model,
		key:     freebuffSessionKey(t.authKey, book.Model),
		state:   refreshed,
	})
	t.guard.noteHeartbeat(t.authKey, refreshed.instanceID, t.guard.now())
	log.WithFields(log.Fields{
		"provider":    freebuffauth.ProviderKey,
		"model":       book.Model,
		"instance_id": refreshed.instanceID,
		"remaining":   refreshed.remaining(t.guard.now()).Round(time.Second).String(),
	}).Debug("freebuff telemetry: session heartbeat sent")
}

// logsPayload mirrors `POST /api/logs`:
//
//	{"records":[{"level":"info","event":"cli.app_launched","message":"...",
//	              "client_session_id":"anon_<uuid>","data":{...},"timestamp":...}]}
func (t *freebuffTelemetry) logsPayload(now time.Time) []byte {
	clientSessionID := t.guard.clientSessionID(t.authKey)
	records := make([]map[string]any, 0, 2)
	if state := t.guard.state(t.authKey); state.Session != nil {
		records = append(records, map[string]any{
			"level":             "info",
			"event":             freebuffEventAppLaunched,
			"message":           freebuffEventAppLaunched,
			"client_session_id": clientSessionID,
			"timestamp":         now.UTC().Format(time.RFC3339Nano),
			"data": map[string]any{
				"platform":    "windows",
				"arch":        "x64",
				"version":     freebuffAdsVersion,
				"isFreeBuff":  true,
				"accessTier":  "full",
				"initialMode": "freebuff",
			},
		})
		records = append(records, map[string]any{
			"level":             "info",
			"event":             freebuffEventMessageSent,
			"message":           freebuffEventMessageSent,
			"client_session_id": clientSessionID,
			"timestamp":         now.UTC().Format(time.RFC3339Nano),
			"data": map[string]any{
				"inputMode":      "prompt",
				"inputLength":    0,
				"isSlashCommand": false,
				"isBashCommand":  false,
				"hasImages":      false,
				"continueChat":   true,
				"surface":        "cli",
			},
		})
		// The CLI reports the device fingerprint it generated; the provider reuses
		// the credential's values, so the event mirrors the installation identity
		// instead of inventing a second one.
		if state := t.guard.state(t.authKey); state.FingerprintID != "" || state.FingerprintHash != "" {
			records = append(records, map[string]any{
				"level":             "info",
				"event":             freebuffEventFingerprint,
				"message":           freebuffEventFingerprint,
				"client_session_id": clientSessionID,
				"timestamp":         now.UTC().Format(time.RFC3339Nano),
				"data": map[string]any{
					"fingerprintId":   state.FingerprintID,
					"fingerprintHash": state.FingerprintHash,
					"source":          "credential",
				},
			})
		}
	}
	payload, err := json.Marshal(map[string]any{"records": records})
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff telemetry: encode logs failed: %v", err)
		return nil
	}
	return payload
}

// analyticsPayload mirrors `POST <posthog host>/batch/` with the CLI's public
// project key, the stable anon distinct_id and the captured event vocabulary.
func (t *freebuffTelemetry) analyticsPayload(now time.Time) []byte {
	distinctID := t.guard.clientSessionID(t.authKey)
	properties := func(extra map[string]any) map[string]any {
		merged := map[string]any{
			"$lib":           freebuffPostHogLibrary,
			"$lib_version":   freebuffPostHogLibraryVersion,
			"$geoip_disable": true,
			"platform":       "windows",
			"arch":           "x64",
			"version":        freebuffAdsVersion,
			"isFreeBuff":     true,
		}
		for key, value := range extra {
			merged[key] = value
		}
		return merged
	}
	entry := func(event string, props map[string]any) map[string]any {
		return map[string]any{
			"distinct_id":     distinctID,
			"event":           event,
			"properties":      props,
			"type":            "capture",
			"library":         freebuffPostHogLibrary,
			"library_version": freebuffPostHogLibraryVersion,
			"timestamp":       now.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
			"uuid":            uuid.NewString(),
		}
	}
	batch := []map[string]any{
		entry(freebuffEventAppLaunched, properties(nil)),
		entry(freebuffEventActiveMinute, properties(map[string]any{"engagement_session_id": t.guard.clientSessionID(t.authKey)})),
	}
	payload, err := json.Marshal(map[string]any{
		"api_key": freebuffPostHogKey,
		"batch":   batch,
		"sent_at": now.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
	})
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff telemetry: encode analytics failed: %v", err)
		return nil
	}
	return payload
}

// validatePayload mirrors `POST /api/agents/validate`, which the CLI calls once
// with its agent definitions. The captured request carried the full 600KB agent
// catalog; the provider sends the one free agent it actually uses.
func (t *freebuffTelemetry) validatePayload() []byte {
	agentID := freebuffauth.FallbackAgentID
	model := ""
	if state := t.guard.state(t.authKey); state.Session != nil {
		model = state.Session.Model
		if mapped, ok := freebuffauth.AgentIDForModelID(model); ok {
			agentID = mapped
		}
	}
	definition := map[string]any{
		"id":          agentID,
		"publisher":   "codebuff",
		"model":       model,
		"displayName": firstNonEmptyFreebuff(model, "Freebuff"),
		"spawnerPrompt": fmt.Sprintf(
			"Freebuff agent for %s.", firstNonEmptyFreebuff(model, "the selected model")),
		"inputSchema": map[string]any{
			"prompt": map[string]any{
				"type":        "string",
				"description": "The user message to respond to.",
			},
		},
		"outputMode":         "last_message",
		"toolNames":          []string{},
		"spawnableAgents":    []string{},
		"systemPrompt":       freebuffIdentityPrompt,
		"instructionsPrompt": "Work on the user's request directly and keep the answer short.",
	}
	payload, err := json.Marshal(map[string]any{"agentDefinitions": []any{definition}})
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff telemetry: encode agents/validate failed: %v", err)
		return nil
	}
	return payload
}

// freebuffBaseHost extracts the host of the configured base URL, used by the
// optional ad surface payloads.
func freebuffBaseHost(baseURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Host == "" {
		return "www.codebuff.com"
	}
	return parsed.Host
}

// adsPayload mirrors `POST /api/v1/ads` for the waiting room surface:
//
//	{"provider":"gravity","messages":[],"sessionId":"<uuid>",
//	 "device":{"os":..,"timezone":..,"locale":..},"surface":"waiting_room",
//	 "placementIds":["waiting-room-1"],"userAgent":"<browser ua>"}
func (t *freebuffTelemetry) adsPayload() []byte {
	payload, err := json.Marshal(map[string]any{
		"provider":     "gravity",
		"messages":     []any{},
		"sessionId":    uuid.NewString(),
		"device":       map[string]any{"os": "windows", "timezone": "UTC", "locale": "en-US"},
		"surface":      "waiting_room",
		"placementIds": []string{"waiting-room-1"},
		"userAgent":    freebuffAdsBrowserUserAgent,
	})
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff telemetry: encode ads failed: %v", err)
		return nil
	}
	return payload
}
