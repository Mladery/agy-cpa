package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	freebuffauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/freebuff"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

const (
	freebuffTestToken  = "test-token"
	freebuffTestUserID = "00000000-0000-0000-0000-0000000000aa"
)

// freebuffTestRequest is one request captured by the fake backend.
type freebuffTestRequest struct {
	method string
	path   string
	header http.Header
	body   []byte
}

// freebuffTestBackend is an httptest-backed Freebuff backend fake. Every request
// is recorded so the tests can assert the exact paths, headers and bodies the
// protocol requires.
type freebuffTestBackend struct {
	mu             sync.Mutex
	requests       []freebuffTestRequest
	sessionCreates int
	chatCalls      int

	// sessionTTL is emitted as expiresAt (now+ttl) on session create responses, so
	// tests can create active, nearly expired or already expired sessions.
	sessionTTL time.Duration
	// refreshTTL is emitted as expiresAt on session refresh responses; a successful
	// refresh extends the session, which is what the executor expects.
	refreshTTL time.Duration
	// refreshStatus, when set, makes the session GET fail with that status.
	refreshStatus int
	// releaseStatus, when set, makes the session DELETE fail with that status.
	releaseStatus int
	// sessionLockCount makes the next N session creates fail with HTTP 409
	// model_locked, reproducing the account-level one-model lock; lockedModel is
	// reported as currentModel in that response.
	sessionLockCount int
	lockedModel      string
	// lockWhileDiscovered makes every session create fail with 409 model_locked for
	// as long as an externally created session is discoverable, which models a lock
	// held by a session the proxy never cached. Deleting that instance clears it.
	lockWhileDiscovered bool
	// sessionStatus and sessionBody, when set, make every session create fail with
	// that status and body, which is how abuse signals on the session call are
	// scripted.
	sessionStatus int
	sessionBody   string
	// discoverInstance, when set, is the instance id the bare session GET reports as
	// the account's current session; discoverModel is its model and discoverTTL its
	// remaining lifetime.
	discoverInstance string
	discoverModel    string
	discoverTTL      time.Duration
	// discoverStatus, when set, makes the bare session GET fail with that status.
	discoverStatus int
	// discoverAfterLock hides the discovered session until a create has been
	// rejected with 409 model_locked, modelling a session that appears while the
	// proxy is already talking to the backend.
	discoverAfterLock bool
	lockObserved      bool
	// chatFailures scripts chat failures by 1-based call ordinal.
	chatFailures map[int]freebuffTestChatFailure
	// sseBody overrides the streamed completion body.
	sseBody string
}

type freebuffTestChatFailure struct {
	status int
	body   string
}

func newFreebuffTestBackend() *freebuffTestBackend {
	return &freebuffTestBackend{sessionTTL: time.Hour, refreshTTL: time.Hour}
}

func (b *freebuffTestBackend) record(r *http.Request) []byte {
	body, _ := io.ReadAll(r.Body)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests = append(b.requests, freebuffTestRequest{
		method: r.Method,
		path:   r.URL.Path,
		header: r.Header.Clone(),
		body:   body,
	})
	return body
}

func (b *freebuffTestBackend) snapshot() []freebuffTestRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]freebuffTestRequest, len(b.requests))
	copy(out, b.requests)
	return out
}

func (b *freebuffTestBackend) count(method, path string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	total := 0
	for _, request := range b.requests {
		if request.method == method && request.path == path {
			total++
		}
	}
	return total
}

func (b *freebuffTestBackend) requestsForMethod(method, path string) []freebuffTestRequest {
	var out []freebuffTestRequest
	for _, request := range b.snapshot() {
		if request.method == method && request.path == path {
			out = append(out, request)
		}
	}
	return out
}

// discoveryGets returns the bare session GETs, which ask the account for its
// current session. They must carry no instance id.
func (b *freebuffTestBackend) discoveryGets() []freebuffTestRequest {
	var out []freebuffTestRequest
	for _, request := range b.requestsForMethod(http.MethodGet, freebuffSessionPath) {
		if strings.TrimSpace(request.header.Get("x-freebuff-instance-id")) == "" {
			out = append(out, request)
		}
	}
	return out
}

// instanceGets returns the session GETs that target one instance (the refresh).
func (b *freebuffTestBackend) instanceGets() []freebuffTestRequest {
	var out []freebuffTestRequest
	for _, request := range b.requestsForMethod(http.MethodGet, freebuffSessionPath) {
		if strings.TrimSpace(request.header.Get("x-freebuff-instance-id")) != "" {
			out = append(out, request)
		}
	}
	return out
}

// releasedInstanceIDs returns the instance ids of the session DELETE calls.
func (b *freebuffTestBackend) releasedInstanceIDs() []string {
	var out []string
	for _, request := range b.requestsForMethod(http.MethodDelete, freebuffSessionPath) {
		out = append(out, request.header.Get("x-freebuff-instance-id"))
	}
	return out
}

// chatRequestIndex returns the position of the n-th chat call in the recorded
// request sequence, or -1 when there is no such call.
func (b *freebuffTestBackend) chatRequestIndex(ordinal int) int {
	seen := 0
	for index, request := range b.snapshot() {
		if request.path != freebuffChatCompletionsURL {
			continue
		}
		seen++
		if seen == ordinal {
			return index
		}
	}
	return -1
}

func (b *freebuffTestBackend) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(freebuffSessionPath, func(w http.ResponseWriter, r *http.Request) {
		b.record(r)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			b.mu.Lock()
			requestedModel := r.Header.Get("x-freebuff-model")
			if b.sessionStatus != 0 {
				status, body := b.sessionStatus, b.sessionBody
				b.mu.Unlock()
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
				return
			}
			locked := b.sessionLockCount > 0 || (b.lockWhileDiscovered && b.discoverInstance != "")
			if locked {
				if b.sessionLockCount > 0 {
					b.sessionLockCount--
				}
				b.lockObserved = true
				lockedModel := b.lockedModel
				if lockedModel == "" {
					lockedModel = b.discoverModel
				}
				b.mu.Unlock()
				w.WriteHeader(http.StatusConflict)
				writeJSON(t, w, map[string]any{
					"status":         "model_locked",
					"currentModel":   lockedModel,
					"requestedModel": requestedModel,
					"accessTier":     "full",
				})
				return
			}
			b.sessionCreates++
			instanceID := fmt.Sprintf("inst-%d", b.sessionCreates)
			ttl := b.sessionTTL
			b.mu.Unlock()
			now := time.Now()
			writeJSON(t, w, map[string]any{
				"status":      "active",
				"instanceId":  instanceID,
				"model":       requestedModel,
				"admittedAt":  now.UTC().Format(time.RFC3339),
				"expiresAt":   now.Add(ttl).UTC().Format(time.RFC3339),
				"remainingMs": ttl.Milliseconds(),
			})
		case http.MethodGet:
			b.mu.Lock()
			status := b.refreshStatus
			ttl := b.refreshTTL
			discoverStatus := b.discoverStatus
			discoverInstance := b.discoverInstance
			discoverModel := b.discoverModel
			discoverTTL := b.discoverTTL
			hiddenUntilLock := b.discoverAfterLock && !b.lockObserved
			b.mu.Unlock()
			// A GET without an instance id asks for the account's current session;
			// the real backend answers "superseded" when there is none.
			instanceID := strings.TrimSpace(r.Header.Get("x-freebuff-instance-id"))
			if instanceID == "" {
				if discoverStatus != 0 {
					w.WriteHeader(discoverStatus)
					_, _ = w.Write([]byte(`{"error":"discovery_failed"}`))
					return
				}
				if discoverInstance == "" || hiddenUntilLock {
					writeJSON(t, w, map[string]any{"status": "superseded"})
					return
				}
				now := time.Now()
				writeJSON(t, w, map[string]any{
					"status":      "active",
					"accessTier":  "full",
					"instanceId":  discoverInstance,
					"model":       discoverModel,
					"admittedAt":  now.UTC().Format(time.RFC3339),
					"expiresAt":   now.Add(discoverTTL).UTC().Format(time.RFC3339),
					"remainingMs": discoverTTL.Milliseconds(),
				})
				return
			}
			if status != 0 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"session_refresh_failed"}`))
				return
			}
			now := time.Now()
			writeJSON(t, w, map[string]any{
				"status":      "active",
				"instanceId":  instanceID,
				"model":       "refreshed",
				"expiresAt":   now.Add(ttl).UTC().Format(time.RFC3339),
				"remainingMs": ttl.Milliseconds(),
			})
		case http.MethodDelete:
			b.mu.Lock()
			status := b.releaseStatus
			instanceID := strings.TrimSpace(r.Header.Get("x-freebuff-instance-id"))
			if b.discoverInstance != "" && instanceID == b.discoverInstance {
				// Releasing the external session clears the model lock it held.
				b.discoverInstance = ""
			}
			b.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"release_failed"}`))
				return
			}
			writeJSON(t, w, map[string]any{"status": "released"})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc(freebuffAgentRunsPath, func(w http.ResponseWriter, r *http.Request) {
		body := b.record(r)
		w.Header().Set("Content-Type", "application/json")
		if gjson.GetBytes(body, "action").String() == "START" {
			b.mu.Lock()
			runID := fmt.Sprintf("run-%d", len(b.requests))
			b.mu.Unlock()
			writeJSON(t, w, map[string]any{"runId": runID})
			return
		}
		writeJSON(t, w, map[string]any{"ok": true})
	})
	mux.HandleFunc(freebuffChatCompletionsURL, func(w http.ResponseWriter, r *http.Request) {
		b.record(r)
		b.mu.Lock()
		b.chatCalls++
		call := b.chatCalls
		failure, hasFailure := b.chatFailures[call]
		sse := b.sseBody
		b.mu.Unlock()
		if hasFailure {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(failure.status)
			_, _ = w.Write([]byte(failure.body))
			return
		}
		if sse == "" {
			sse = freebuffTestSSE()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sse))
	})
	return mux
}

func writeJSON(t *testing.T, w http.ResponseWriter, payload any) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal fake response: %v", err)
	}
	_, _ = w.Write(encoded)
}

// freebuffTestSSE builds a two-content-chunk stream plus a usage-only terminal
// chunk, matching the shape of an OpenAI-compatible SSE response.
func freebuffTestSSE() string {
	lines := []string{
		`data: {"id":"chatcmpl-test","object":"chat.completion.chunk","created":1700000000,"model":"deepseek/deepseek-v4-pro","choices":[{"index":0,"delta":{"role":"assistant","content":"hel"},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl-test","object":"chat.completion.chunk","created":1700000000,"model":"deepseek/deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"lo","reasoning_content":"think"},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl-test","object":"chat.completion.chunk","created":1700000000,"model":"deepseek/deepseek-v4-pro","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
		`data: [DONE]`,
	}
	return strings.Join(lines, "\n\n") + "\n\n"
}

func newFreebuffTestAuth(serverURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       "freebuff-auth-1",
		Provider: freebuffauth.ProviderKey,
		Attributes: map[string]string{
			"base_url": serverURL,
		},
		Metadata: map[string]any{
			"type":             freebuffauth.ProviderKey,
			"auth_token":       freebuffTestToken,
			"user_id":          freebuffTestUserId(),
			"fingerprint_id":   "test-fingerprint",
			"fingerprint_hash": "test-fingerprint-hash",
		},
	}
}

func freebuffTestUserId() string { return freebuffTestUserID }

func freebuffTestPayload(model string) []byte {
	return []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":false}`)
}

func freebuffTestExecute(t *testing.T, executor *FreebuffExecutor, auth *cliproxyauth.Auth, model string, payload []byte) (cliproxyexecutor.Response, error) {
	t.Helper()
	return executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAI,
		OriginalRequest: payload,
	})
}

func freebuffTestExecutorAndAuth(t *testing.T, backend *freebuffTestBackend) (*FreebuffExecutor, *cliproxyauth.Auth, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(backend.handler(t))
	t.Cleanup(server.Close)
	return NewFreebuffExecutor(freebuffTestConfig(t)), newFreebuffTestAuth(server.URL), server
}

// freebuffTestConfig builds a configuration whose state file lives in the test's
// temporary directory. Persisted state carries sessions, cooldowns and disabled
// credentials, so sharing one file would let one test leak into the next, and the
// repository must never receive a state file.
//
// The inter-request delay is shortened to keep the suite fast; the mimicry delay
// itself is covered by TestFreebuffGuardSerializesAndDelaysUpstreamCalls.
func freebuffTestConfig(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		Freebuff: config.FreebuffConfig{
			StateFile:          filepath.Join(t.TempDir(), "freebuff-state.json"),
			MinRequestInterval: time.Millisecond,
		},
	}
}

// freebuffTestConfigWithBaseURL is freebuffTestConfig with the backend base URL
// override configured.
func freebuffTestConfigWithBaseURL(t *testing.T, baseURL string) *config.Config {
	t.Helper()
	cfg := freebuffTestConfig(t)
	cfg.Freebuff.BaseURL = baseURL
	return cfg
}

// freebuffTestChatBodies returns the recorded chat call bodies.
func freebuffTestChatBodies(t *testing.T, backend *freebuffTestBackend) [][]byte {
	t.Helper()
	requests := backend.requestsForMethod(http.MethodPost, freebuffChatCompletionsURL)
	bodies := make([][]byte, 0, len(requests))
	for _, request := range requests {
		bodies = append(bodies, request.body)
	}
	return bodies
}

func TestFreebuffExecutorRefusesModelSwitchDuringSessionHour(t *testing.T) {
	const (
		firstModel  = "z-ai/glm-5.2"
		secondModel = "mimo/mimo-v2.5"
	)
	backend := newFreebuffTestBackend()
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

	// A first request admits the credential's session for one model.
	if _, err := freebuffTestExecute(t, executor, auth, firstModel, freebuffTestPayload(firstModel)); err != nil {
		t.Fatalf("first Execute() error = %v", err)
	}
	sessionPosts := backend.count(http.MethodPost, freebuffSessionPath)

	// While that session's hour is running, a request for another model is refused
	// locally: the session is never released to take the lock over, so nothing at all
	// reaches the backend.
	_, err := freebuffTestExecute(t, executor, auth, secondModel, freebuffTestPayload(secondModel))
	if err == nil {
		t.Fatal("Execute() error = nil, want a local model-switch refusal")
	}
	var statusErrValue statusErr
	if !errors.As(err, &statusErrValue) {
		t.Fatalf("Execute() error = %v, want a statusErr", err)
	}
	if statusErrValue.code != http.StatusTooManyRequests {
		t.Fatalf("refusal status = %d, want 429", statusErrValue.code)
	}
	for _, want := range []string{firstModel, "until", "remaining", "model switching is allowed only after the session hour elapses"} {
		if !strings.Contains(statusErrValue.msg, want) {
			t.Fatalf("refusal message %q is missing %q", statusErrValue.msg, want)
		}
	}
	if statusErrValue.retryAfter == nil || *statusErrValue.retryAfter <= 0 {
		t.Fatalf("refusal retryAfter = %v, want the remaining session time", statusErrValue.retryAfter)
	}
	if got := backend.count(http.MethodPost, freebuffSessionPath); got != sessionPosts {
		t.Fatalf("session POST count = %d, want %d (a refused switch must not create or release sessions)", got, sessionPosts)
	}
	if got := len(backend.requestsForMethod(http.MethodDelete, freebuffSessionPath)); got != 0 {
		t.Fatalf("session DELETE count = %d, want 0 (an unexpired session is never released)", got)
	}
	if got := backend.count(http.MethodPost, freebuffChatCompletionsURL); got != 1 {
		t.Fatalf("chat call count = %d, want 1 (only the setup request)", got)
	}
	// The locked request must not even probe the account: the gate is local.
	if got := len(backend.discoveryGets()); got != 1 {
		t.Fatalf("session discovery GET count = %d, want 1 (only the setup request)", got)
	}
}

func TestFreebuffExecutorAllowsModelSwitchAfterSessionHour(t *testing.T) {
	const (
		firstModel  = "z-ai/glm-5.2"
		secondModel = "mimo/mimo-v2.5"
	)
	backend := newFreebuffTestBackend()
	// The admitted session expires immediately, so the credential's hour is over.
	backend.sessionTTL = time.Millisecond
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

	if _, err := freebuffTestExecute(t, executor, auth, firstModel, freebuffTestPayload(firstModel)); err != nil {
		t.Fatalf("first Execute() error = %v", err)
	}
	// Let the session hour elapse.
	time.Sleep(5 * time.Millisecond)

	if _, err := freebuffTestExecute(t, executor, auth, secondModel, freebuffTestPayload(secondModel)); err != nil {
		t.Fatalf("second Execute() error = %v, want the switch to be admitted once the hour elapsed", err)
	}

	// The expired session was cleaned up and a new one was created for the new model.
	if got := backend.count(http.MethodPost, freebuffSessionPath); got != 2 {
		t.Fatalf("session POST count = %d, want 2 (one per model)", got)
	}
	bodies := freebuffTestChatBodies(t, backend)
	if len(bodies) != 2 {
		t.Fatalf("chat call count = %d, want 2", len(bodies))
	}
	if got := gjson.GetBytes(bodies[1], "model").String(); got != secondModel {
		t.Fatalf("second chat model = %q, want %q", got, secondModel)
	}
	if got := gjson.GetBytes(bodies[1], "codebuff_metadata.freebuff_instance_id").String(); got != "inst-2" {
		t.Fatalf("second chat instance id = %q, want inst-2", got)
	}
}

func TestFreebuffExecutorRefusesSwitchWhenAccountHoldsAnotherSession(t *testing.T) {
	const (
		heldModel      = "z-ai/glm-5.2"
		requestedModel = "mimo/mimo-v2.5"
	)
	backend := newFreebuffTestBackend()
	// The account holds a session for another model that this process never saw.
	backend.discoverInstance = "inst-external"
	backend.discoverModel = heldModel
	backend.discoverTTL = 40 * time.Minute
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

	_, err := freebuffTestExecute(t, executor, auth, requestedModel, freebuffTestPayload(requestedModel))
	if err == nil {
		t.Fatal("Execute() error = nil, want a local model-switch refusal")
	}
	var statusErrValue statusErr
	if !errors.As(err, &statusErrValue) || statusErrValue.code != http.StatusTooManyRequests {
		t.Fatalf("Execute() error = %v, want a 429 statusErr", err)
	}
	if !strings.Contains(statusErrValue.msg, "inst-external") || !strings.Contains(statusErrValue.msg, heldModel) {
		t.Fatalf("refusal message %q must name the held model and its instance", statusErrValue.msg)
	}
	if got := backend.count(http.MethodPost, freebuffSessionPath); got != 0 {
		t.Fatalf("session POST count = %d, want 0 (nothing may be created for a refused switch)", got)
	}
	if got := len(backend.requestsForMethod(http.MethodDelete, freebuffSessionPath)); got != 0 {
		t.Fatalf("session DELETE count = %d, want 0 (the account's session is never released)", got)
	}
	if got := len(backend.discoveryGets()); got != 1 {
		t.Fatalf("session discovery GET count = %d, want 1", got)
	}
	if got := backend.count(http.MethodPost, freebuffChatCompletionsURL); got != 0 {
		t.Fatalf("chat call count = %d, want 0", got)
	}
}

func TestFreebuffExecutorChatModelLockedIsRefusedLocally(t *testing.T) {
	const (
		lockedModel    = "z-ai/glm-5.2"
		requestedModel = "mimo/mimo-v2.5"
	)
	// The credential's session for the requested model is running; the model call
	// then reports that the account is locked to another model. The provider must not
	// release anything for it: the lock holder is a running session somewhere else.
	backend := newFreebuffTestBackend()
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)
	if _, err := freebuffTestExecute(t, executor, auth, requestedModel, freebuffTestPayload(requestedModel)); err != nil {
		t.Fatalf("first Execute() error = %v", err)
	}

	deletesBefore := len(backend.requestsForMethod(http.MethodDelete, freebuffSessionPath))
	postsBefore := backend.count(http.MethodPost, freebuffSessionPath)
	backend.chatFailures = map[int]freebuffTestChatFailure{
		2: {status: http.StatusConflict, body: `{"status":"model_locked","currentModel":"` + lockedModel + `","requestedModel":"` + requestedModel + `","accessTier":"full"}`},
	}
	_, err := freebuffTestExecute(t, executor, auth, requestedModel, freebuffTestPayload(requestedModel))
	if err == nil {
		t.Fatal("Execute() error = nil, want the lock to be reported")
	}
	var statusErrValue statusErr
	if !errors.As(err, &statusErrValue) || statusErrValue.code != http.StatusTooManyRequests {
		t.Fatalf("Execute() error = %v, want a 429 statusErr", err)
	}
	if !strings.Contains(statusErrValue.msg, lockedModel) {
		t.Fatalf("refusal message %q must name the lock holder", statusErrValue.msg)
	}
	if got := len(backend.requestsForMethod(http.MethodDelete, freebuffSessionPath)); got != deletesBefore {
		t.Fatalf("session DELETE count = %d, want %d (a chat lock never releases a session)", got, deletesBefore)
	}
	if got := backend.count(http.MethodPost, freebuffSessionPath); got != postsBefore {
		t.Fatalf("session POST count = %d, want %d (no session churn)", got, postsBefore)
	}
	// Exactly one model call for the failing request: the lock is never retried.
	if got := backend.count(http.MethodPost, freebuffChatCompletionsURL); got != 2 {
		t.Fatalf("chat call count = %d, want 2", got)
	}
}

func TestFreebuffExecutorSessionLifecycleLogs(t *testing.T) {
	const model = "z-ai/glm-5.2"

	var logs bytes.Buffer
	previousOut := log.StandardLogger().Out
	previousLevel := log.GetLevel()
	log.SetOutput(&logs)
	log.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		log.SetOutput(previousOut)
		log.SetLevel(previousLevel)
	})

	t.Run("created and reused", func(t *testing.T) {
		logs.Reset()
		backend := newFreebuffTestBackend()
		executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

		for i := 0; i < 2; i++ {
			if _, err := freebuffTestExecute(t, executor, auth, model, freebuffTestPayload(model)); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
		}

		output := logs.String()
		for _, want := range []string{
			`msg="freebuff session created"`,
			`msg="freebuff session reused"`,
			"model=" + model,
			"instance_id=inst-1",
			"expires_at=",
			"remaining=",
		} {
			if !strings.Contains(output, want) {
				t.Fatalf("session lifecycle logs are missing %q:\n%s", want, output)
			}
		}
		if !strings.Contains(logs.String(), `msg="freebuff session reused"`) {
			t.Fatal("the reuse log line must be distinct from the created line")
		}
	})

	t.Run("refreshed", func(t *testing.T) {
		logs.Reset()
		backend := newFreebuffTestBackend()
		// A nearly expired session is extended through the compact session endpoint.
		backend.sessionTTL = 30 * time.Second
		backend.refreshTTL = time.Hour
		executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

		for i := 0; i < 2; i++ {
			if _, err := freebuffTestExecute(t, executor, auth, model, freebuffTestPayload(model)); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
		}

		output := logs.String()
		if !strings.Contains(output, `msg="freebuff session refreshed"`) {
			t.Fatalf("session lifecycle logs are missing the refresh line:\n%s", output)
		}
		if !strings.Contains(output, "remaining=") {
			t.Fatalf("refresh log is missing the remaining duration:\n%s", output)
		}
	})

	t.Run("expired session is dropped locally without a DELETE", func(t *testing.T) {
		logs.Reset()
		backend := newFreebuffTestBackend()
		// The cached session is already expired on the next request.
		backend.sessionTTL = -time.Minute
		executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

		for i := 0; i < 2; i++ {
			if _, err := freebuffTestExecute(t, executor, auth, model, freebuffTestPayload(model)); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
		}

		// An expired session is already gone on the backend, so the client drops it
		// and creates a replacement without asking the backend to release it.
		if got := backend.count(http.MethodDelete, freebuffSessionPath); got != 0 {
			t.Fatalf("session DELETE count = %d, want 0 (an expired session is not released upstream)", got)
		}
		if got := backend.count(http.MethodPost, freebuffSessionPath); got != 2 {
			t.Fatalf("session POST count = %d, want 2 (the expired instance is replaced)", got)
		}
	})

	t.Run("released with a superseded session", func(t *testing.T) {
		logs.Reset()
		backend := newFreebuffTestBackend()
		backend.chatFailures = map[int]freebuffTestChatFailure{
			1: {status: http.StatusConflict, body: `{"error":"session_superseded"}`},
		}
		executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

		if _, err := freebuffTestExecute(t, executor, auth, model, freebuffTestPayload(model)); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}

		output := logs.String()
		for _, want := range []string{`msg="freebuff session released"`, "reason=" + freebuffReleaseReasonSuperseded, "instance_id=inst-1"} {
			if !strings.Contains(output, want) {
				t.Fatalf("release logs are missing %q:\n%s", want, output)
			}
		}
	})

	t.Run("never logs credentials", func(t *testing.T) {
		if output := logs.String(); strings.Contains(output, freebuffTestToken) || strings.Contains(output, freebuffTestUserId()) {
			t.Fatalf("session lifecycle logs leaked credential values:\n%s", output)
		}
	})
}

func TestFreebuffExecutorModelSwitchRefusalIsLogged(t *testing.T) {
	const (
		firstModel  = "z-ai/glm-5.2"
		secondModel = "mimo/mimo-v2.5"
	)

	var logs bytes.Buffer
	previousOut := log.StandardLogger().Out
	previousLevel := log.GetLevel()
	log.SetOutput(&logs)
	log.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		log.SetOutput(previousOut)
		log.SetLevel(previousLevel)
	})

	backend := newFreebuffTestBackend()
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)
	if _, err := freebuffTestExecute(t, executor, auth, firstModel, freebuffTestPayload(firstModel)); err != nil {
		t.Fatalf("first Execute() error = %v", err)
	}
	if _, err := freebuffTestExecute(t, executor, auth, secondModel, freebuffTestPayload(secondModel)); err == nil {
		t.Fatal("second Execute() error = nil, want the local refusal")
	}

	output := logs.String()
	for _, want := range []string{
		"level=warning",
		`msg="freebuff guard: refusing a model switch while the session hour is running"`,
		"guard=" + freebuffGuardModel,
		"model=" + secondModel,
		"current=" + firstModel,
		"remaining=",
		"until=",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("model-switch refusal logs are missing %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, `msg="freebuff session released"`) {
		t.Fatalf("a refused switch must not release anything:\n%s", output)
	}
}

func TestFreebuffExecutorAdoptsDiscoveredSession(t *testing.T) {
	const model = "upstage/solar-pro4"

	var logs bytes.Buffer
	previousOut := log.StandardLogger().Out
	previousLevel := log.GetLevel()
	log.SetOutput(&logs)
	log.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		log.SetOutput(previousOut)
		log.SetLevel(previousLevel)
	})

	backend := newFreebuffTestBackend()
	// The CLI already holds an active session for exactly this model, so the proxy
	// must adopt it rather than pay for a second hourly session.
	backend.discoverInstance = "inst-cli"
	backend.discoverModel = model
	backend.discoverTTL = 50 * time.Minute
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

	for i := 0; i < 2; i++ {
		if _, err := freebuffTestExecute(t, executor, auth, model, freebuffTestPayload(model)); err != nil {
			t.Fatalf("Execute() #%d error = %v", i+1, err)
		}
	}

	if got := backend.count(http.MethodPost, freebuffSessionPath); got != 0 {
		t.Fatalf("session POST count = %d, want 0 (the discovered session must be adopted)", got)
	}
	if got := backend.count(http.MethodDelete, freebuffSessionPath); got != 0 {
		t.Fatalf("session DELETE count = %d, want 0", got)
	}
	bodies := freebuffTestChatBodies(t, backend)
	if len(bodies) != 2 {
		t.Fatalf("chat call count = %d, want 2", len(bodies))
	}
	for index, body := range bodies {
		if got := gjson.GetBytes(body, "codebuff_metadata.freebuff_instance_id").String(); got != "inst-cli" {
			t.Fatalf("chat call %d instance id = %q, want inst-cli", index+1, got)
		}
	}

	output := logs.String()
	for _, want := range []string{
		`msg="freebuff session adopted"`,
		"model=" + model,
		"instance_id=inst-cli",
		"remaining=",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("adoption logs are missing %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, `msg="freebuff session created"`) {
		t.Fatalf("an adopted session must not be created:\n%s", output)
	}
}

func TestFreebuffExecutorDiscoveryFallbacks(t *testing.T) {
	const (
		requestedModel = "z-ai/glm-5.3-flash"
		lockedModel    = "z-ai/glm-5.2"
	)

	t.Run("discovery failure falls back to creating a session", func(t *testing.T) {
		backend := newFreebuffTestBackend()
		backend.discoverStatus = http.StatusInternalServerError
		executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

		if _, err := freebuffTestExecute(t, executor, auth, requestedModel, freebuffTestPayload(requestedModel)); err != nil {
			t.Fatalf("Execute() error = %v, want the create path to still succeed", err)
		}
		if got := backend.count(http.MethodPost, freebuffSessionPath); got != 1 {
			t.Fatalf("session POST count = %d, want 1", got)
		}
		bodies := freebuffTestChatBodies(t, backend)
		if got := gjson.GetBytes(bodies[0], "codebuff_metadata.freebuff_instance_id").String(); got != "inst-1" {
			t.Fatalf("chat instance id = %q, want inst-1", got)
		}
	})

	t.Run("adoption does not mask an unrelated failure", func(t *testing.T) {
		backend := newFreebuffTestBackend()
		backend.discoverInstance = "inst-cli"
		backend.discoverModel = requestedModel
		backend.chatFailures = map[int]freebuffTestChatFailure{
			1: {status: http.StatusBadRequest, body: `{"error":"invalid_request"}`},
		}
		executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

		_, err := freebuffTestExecute(t, executor, auth, requestedModel, freebuffTestPayload(requestedModel))
		if err == nil {
			t.Fatal("Execute() error = nil, want the unrelated upstream failure")
		}
		var statusErrValue statusErr
		if !errors.As(err, &statusErrValue) || statusErrValue.code != http.StatusBadRequest {
			t.Fatalf("Execute() error = %v, want a 400 statusErr", err)
		}
		if !strings.Contains(statusErrValue.msg, "invalid_request") {
			t.Fatalf("surfaced error body = %q, want the upstream payload", statusErrValue.msg)
		}
		if got := backend.count(http.MethodPost, freebuffChatCompletionsURL); got != 1 {
			t.Fatalf("chat call count = %d, want 1 (an unrelated failure must not be retried)", got)
		}
		if got := backend.count(http.MethodPost, freebuffSessionPath); got != 0 {
			t.Fatalf("session POST count = %d, want 0 (the adopted session is reused)", got)
		}
	})

	t.Run("a create rejected by an account lock is refused locally", func(t *testing.T) {
		// The account's session for another model appears only after our create was
		// attempted, so the lock surfaces as a 409 from the session POST. Nothing may
		// be released and no session may be created for the refused model.
		backend := newFreebuffTestBackend()
		backend.discoverInstance = "inst-other"
		backend.discoverModel = lockedModel
		backend.discoverTTL = time.Hour
		backend.sessionLockCount = 100
		backend.lockedModel = lockedModel
		backend.discoverAfterLock = true
		executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

		_, err := freebuffTestExecute(t, executor, auth, requestedModel, freebuffTestPayload(requestedModel))
		if err == nil {
			t.Fatal("Execute() error = nil, want a local model-switch refusal")
		}
		var statusErrValue statusErr
		if !errors.As(err, &statusErrValue) || statusErrValue.code != http.StatusTooManyRequests {
			t.Fatalf("Execute() error = %v, want a 429 statusErr", err)
		}
		if !strings.Contains(statusErrValue.msg, lockedModel) {
			t.Fatalf("refusal message %q must name the lock holder", statusErrValue.msg)
		}
		if got := backend.count(http.MethodDelete, freebuffSessionPath); got != 0 {
			t.Fatalf("session DELETE count = %d, want 0 (the lock holder is never released)", got)
		}
		if got := backend.count(http.MethodPost, freebuffSessionPath); got != 1 {
			t.Fatalf("session POST count = %d, want 1 (the rejected attempt only)", got)
		}
		if got := backend.count(http.MethodPost, freebuffChatCompletionsURL); got != 0 {
			t.Fatalf("chat call count = %d, want 0", got)
		}
	})
}

func TestFreebuffExecutorSessionCacheTracksSiblingsByAuth(t *testing.T) {
	cache := newFreebuffSessionCache()
	first := freebuffSessionScope{authKey: "auth-a", model: "model-a", key: "auth-a\x00model-a"}
	second := freebuffSessionScope{authKey: "auth-a", model: "model-b", key: "auth-a\x00model-b"}
	foreign := freebuffSessionScope{authKey: "auth-b", model: "model-a", key: "auth-b\x00model-a"}

	cache.put(freebuffSessionEntry{authKey: first.authKey, model: first.model, key: first.key, state: freebuffSessionState{instanceID: "inst-a"}})
	cache.put(freebuffSessionEntry{authKey: second.authKey, model: second.model, key: second.key, state: freebuffSessionState{instanceID: "inst-b"}})
	cache.put(freebuffSessionEntry{authKey: foreign.authKey, model: foreign.model, key: foreign.key, state: freebuffSessionState{instanceID: "inst-c"}})

	siblings := cache.takeSiblings(first.authKey, first.key)
	if len(siblings) != 1 {
		t.Fatalf("takeSiblings() returned %d entries, want 1", len(siblings))
	}
	if siblings[0].state.instanceID != "inst-b" {
		t.Fatalf("released sibling = %q, want inst-b", siblings[0].state.instanceID)
	}
	if _, ok := cache.get(first.key); !ok {
		t.Fatal("the kept session was removed from the cache")
	}
	if _, ok := cache.get(second.key); ok {
		t.Fatal("the sibling session is still cached after takeSiblings()")
	}
	if _, ok := cache.get(foreign.key); !ok {
		t.Fatal("a session of another auth was released")
	}
	if again := cache.takeSiblings(first.authKey, first.key); len(again) != 0 {
		t.Fatalf("second takeSiblings() returned %d entries, want 0", len(again))
	}
}

func TestFreebuffExecutorSessionLifecycle(t *testing.T) {
	const model = "deepseek/deepseek-v4-pro"

	tests := []struct {
		name             string
		sessionTTL       time.Duration
		requests         int
		wantCreates      int
		wantRefreshes    int
		wantReleases     int
		wantInstanceUsed string
	}{
		{
			name:             "active session is reused",
			sessionTTL:       time.Hour,
			requests:         2,
			wantCreates:      1,
			wantInstanceUsed: "inst-1",
		},
		{
			name:             "nearly expired session is refreshed with GET",
			sessionTTL:       30 * time.Second,
			requests:         2,
			wantCreates:      1,
			wantRefreshes:    1,
			wantInstanceUsed: "inst-1",
		},
		{
			name:             "expired session is dropped locally and recreated",
			sessionTTL:       -time.Minute,
			requests:         2,
			wantCreates:      2,
			wantReleases:     0,
			wantInstanceUsed: "inst-2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := newFreebuffTestBackend()
			backend.sessionTTL = tt.sessionTTL
			executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

			for i := 0; i < tt.requests; i++ {
				if _, err := freebuffTestExecute(t, executor, auth, model, freebuffTestPayload(model)); err != nil {
					t.Fatalf("Execute() #%d error = %v", i+1, err)
				}
			}

			if got := backend.count(http.MethodPost, freebuffSessionPath); got != tt.wantCreates {
				t.Fatalf("session POST count = %d, want %d", got, tt.wantCreates)
			}
			if got := len(backend.instanceGets()); got != tt.wantRefreshes {
				t.Fatalf("session instance GET count = %d, want %d", got, tt.wantRefreshes)
			}
			if got := backend.count(http.MethodDelete, freebuffSessionPath); got != tt.wantReleases {
				t.Fatalf("session DELETE count = %d, want %d", got, tt.wantReleases)
			}

			creates := backend.requestsForMethod(http.MethodPost, freebuffSessionPath)
			for _, create := range creates {
				if got := create.header.Get("Authorization"); got != "Bearer "+freebuffTestToken {
					t.Fatalf("session POST Authorization = %q, want bearer test token", got)
				}
				if got := create.header.Get("x-freebuff-model"); got != model {
					t.Fatalf("session POST x-freebuff-model = %q, want %q", got, model)
				}
				if len(create.body) != 0 {
					t.Fatalf("session POST body = %q, want empty", create.body)
				}
			}
			for _, refresh := range backend.instanceGets() {
				if got := refresh.header.Get("Authorization"); got != "Bearer "+freebuffTestToken {
					t.Fatalf("session GET Authorization = %q, want bearer test token", got)
				}
				if got := refresh.header.Get("x-freebuff-compact-session"); got != "1" {
					t.Fatalf("session GET x-freebuff-compact-session = %q, want 1", got)
				}
				if got := refresh.header.Get("x-freebuff-instance-id"); got == "" {
					t.Fatal("session GET x-freebuff-instance-id is empty")
				}
			}
			for _, discovery := range backend.discoveryGets() {
				if got := discovery.header.Get("Authorization"); got != "Bearer "+freebuffTestToken {
					t.Fatalf("session discovery GET Authorization = %q, want bearer test token", got)
				}
				if got := discovery.header.Get("x-freebuff-compact-session"); got != "1" {
					t.Fatalf("session discovery GET x-freebuff-compact-session = %q, want 1", got)
				}
				if got := discovery.header.Get("x-freebuff-instance-id"); got != "" {
					t.Fatalf("session discovery GET must not send x-freebuff-instance-id, got %q", got)
				}
			}
			for _, release := range backend.requestsForMethod(http.MethodDelete, freebuffSessionPath) {
				if got := release.header.Get("Authorization"); got != "Bearer "+freebuffTestToken {
					t.Fatalf("session DELETE Authorization = %q, want bearer test token", got)
				}
				if got := release.header.Get("x-freebuff-instance-id"); got != "inst-1" {
					t.Fatalf("session DELETE x-freebuff-instance-id = %q, want inst-1", got)
				}
			}

			// The last model call must carry the currently cached instance id.
			bodies := freebuffTestChatBodies(t, backend)
			if len(bodies) != tt.requests {
				t.Fatalf("chat call count = %d, want %d", len(bodies), tt.requests)
			}
			last := bodies[len(bodies)-1]
			if got := gjson.GetBytes(last, "codebuff_metadata.freebuff_instance_id").String(); got != tt.wantInstanceUsed {
				t.Fatalf("chat freebuff_instance_id = %q, want %q; body=%s", got, tt.wantInstanceUsed, last)
			}
		})
	}
}

func TestFreebuffExecutorSessionRefreshFailureFallsBackToNewSession(t *testing.T) {
	backend := newFreebuffTestBackend()
	backend.sessionTTL = 30 * time.Second
	backend.refreshStatus = http.StatusInternalServerError
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

	const model = "deepseek/deepseek-v4-pro"
	for i := 0; i < 2; i++ {
		if _, err := freebuffTestExecute(t, executor, auth, model, freebuffTestPayload(model)); err != nil {
			t.Fatalf("Execute() #%d error = %v", i+1, err)
		}
	}

	if got := len(backend.instanceGets()); got != 1 {
		t.Fatalf("session instance GET count = %d, want 1", got)
	}
	if got := backend.count(http.MethodDelete, freebuffSessionPath); got != 1 {
		t.Fatalf("session DELETE count = %d, want 1 (the refreshed session was released)", got)
	}
	if got := backend.count(http.MethodPost, freebuffSessionPath); got != 2 {
		t.Fatalf("session POST count = %d, want 2", got)
	}
	bodies := freebuffTestChatBodies(t, backend)
	if got := gjson.GetBytes(bodies[len(bodies)-1], "codebuff_metadata.freebuff_instance_id").String(); got != "inst-2" {
		t.Fatalf("chat freebuff_instance_id = %q, want inst-2", got)
	}
}

func TestFreebuffExecutorModelMapping(t *testing.T) {
	tests := []struct {
		name          string
		requested     string
		wantModel     string
		wantAgentID   string
		wantKnownCall bool
	}{
		{name: "deepseek pro", requested: "deepseek/deepseek-v4-pro", wantModel: "deepseek/deepseek-v4-pro", wantAgentID: "base3-free-deepseek", wantKnownCall: true},
		{name: "deepseek flash", requested: "deepseek/deepseek-v4-flash", wantModel: "deepseek/deepseek-v4-flash", wantAgentID: "base3-free-deepseek-flash", wantKnownCall: true},
		{name: "mimo", requested: "mimo/mimo-v2.5", wantModel: "mimo/mimo-v2.5", wantAgentID: "base3-free-mimo", wantKnownCall: true},
		{name: "minimax", requested: "minimax/minimax-m3", wantModel: "minimax/minimax-m3", wantAgentID: "base3-free-minimax-m3", wantKnownCall: true},
		{name: "luna", requested: "openai/gpt-5.6-luna", wantModel: "openai/gpt-5.6-luna", wantAgentID: "base3-free-luna", wantKnownCall: true},
		{name: "luna es", requested: "openai/gpt-5.6-luna-es", wantModel: "openai/gpt-5.6-luna-es", wantAgentID: "base3-free-luna-es", wantKnownCall: true},
		{name: "glm", requested: "z-ai/glm-5.2", wantModel: "z-ai/glm-5.2", wantAgentID: "base3-free-glm", wantKnownCall: true},
		{name: "glm flash", requested: "z-ai/glm-5.3-flash", wantModel: "z-ai/glm-5.3-flash", wantAgentID: "base3-free-glm-5-3-flash", wantKnownCall: true},
		{name: "kimi eco", requested: "crof/kimi-k3-eco", wantModel: "crof/kimi-k3-eco", wantAgentID: "base3-free-kimi-k3-eco", wantKnownCall: true},
		{name: "muse spark 1.2", requested: "meta/muse-spark-1.2-contributor", wantModel: "meta/muse-spark-1.2-contributor", wantAgentID: "base3-free-muse-spark", wantKnownCall: true},
		{name: "muse spark 1.3", requested: "meta/muse-spark-1.3-contributor", wantModel: "meta/muse-spark-1.3-contributor", wantAgentID: "base3-free-muse-spark-1-3", wantKnownCall: true},
		{name: "ox alpha", requested: "stealth/ox-alpha", wantModel: "stealth/ox-alpha", wantAgentID: "base3-free-ox-alpha", wantKnownCall: true},
		{name: "solar pro4", requested: "upstage/solar-pro4", wantModel: "upstage/solar-pro4", wantAgentID: "base3-free-solar-pro4", wantKnownCall: true},
		{name: "gemini flash", requested: "google/gemini-3.8-flash", wantModel: "google/gemini-3.8-flash", wantAgentID: "base3-free-gemini-3-8-flash", wantKnownCall: true},
		{name: "claude fable", requested: "anthropic/claude-fable-5", wantModel: "anthropic/claude-fable-5", wantAgentID: "base3-free-fable", wantKnownCall: true},
		{name: "freebuff alias", requested: "freebuff/z-ai/glm-5.2", wantModel: "freebuff/z-ai/glm-5.2", wantAgentID: freebuffauth.FallbackAgentID},
		{name: "provider prefixed alias", requested: "freebuff-deepseek/deepseek-v4-pro", wantModel: "deepseek/deepseek-v4-pro", wantAgentID: "base3-free-deepseek", wantKnownCall: true},
		{name: "thinking suffix is stripped", requested: "deepseek/deepseek-v4-pro(4096)", wantModel: "deepseek/deepseek-v4-pro", wantAgentID: "base3-free-deepseek", wantKnownCall: true},
		{name: "long context marker is stripped", requested: "z-ai/glm-5.2[1m]", wantModel: "z-ai/glm-5.2", wantAgentID: "base3-free-glm", wantKnownCall: true},
		{name: "alias with thinking suffix", requested: "freebuff-mimo/mimo-v2.5(high)", wantModel: "mimo/mimo-v2.5", wantAgentID: "base3-free-mimo", wantKnownCall: true},
		{name: "unknown model falls back to the default agent", requested: "vendor/unknown-model", wantModel: "vendor/unknown-model", wantAgentID: freebuffauth.FallbackAgentID},
		{name: "unknown alias falls back to the default agent", requested: "freebuff-vendor/unknown-model", wantModel: "vendor/unknown-model", wantAgentID: freebuffauth.FallbackAgentID},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := newFreebuffTestBackend()
			executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

			if _, err := freebuffTestExecute(t, executor, auth, tt.requested, freebuffTestPayload(tt.requested)); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}

			runRequests := backend.requestsForMethod(http.MethodPost, freebuffAgentRunsPath)
			if len(runRequests) == 0 {
				t.Fatal("no agent run requests were recorded")
			}
			start := runRequests[0]
			if got := gjson.GetBytes(start.body, "action").String(); got != "START" {
				t.Fatalf("agent run action = %q, want START", got)
			}
			if got := gjson.GetBytes(start.body, "agentId").String(); got != tt.wantAgentID {
				t.Fatalf("agent run agentId = %q, want %q; body=%s", got, tt.wantAgentID, start.body)
			}
			if got := gjson.GetBytes(start.body, "ancestorRunIds"); !got.Exists() || !got.IsArray() || len(got.Array()) != 0 {
				t.Fatalf("agent run ancestorRunIds = %s, want an empty array", got.Raw)
			}

			bodies := freebuffTestChatBodies(t, backend)
			if len(bodies) != 1 {
				t.Fatalf("chat call count = %d, want 1", len(bodies))
			}
			if got := gjson.GetBytes(bodies[0], "model").String(); got != tt.wantModel {
				t.Fatalf("upstream model = %q, want %q; body=%s", got, tt.wantModel, bodies[0])
			}

			// The session is requested for the mapped upstream model, not the alias.
			creates := backend.requestsForMethod(http.MethodPost, freebuffSessionPath)
			if len(creates) != 1 {
				t.Fatalf("session POST count = %d, want 1", len(creates))
			}
			if got := creates[0].header.Get("x-freebuff-model"); got != tt.wantModel {
				t.Fatalf("session x-freebuff-model = %q, want %q", got, tt.wantModel)
			}
		})
	}
}

func TestFreebuffExecutorDecoratesChatBody(t *testing.T) {
	backend := newFreebuffTestBackend()
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

	const model = "z-ai/glm-5.2"
	payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":false,"stop":["\"cb_easp\""],"provider":{"data_collection":"allow","order":["freebuff"]}}`)
	if _, err := freebuffTestExecute(t, executor, auth, model, payload); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	bodies := freebuffTestChatBodies(t, backend)
	if len(bodies) != 1 {
		t.Fatalf("chat call count = %d, want 1", len(bodies))
	}
	body := bodies[0]

	if got := gjson.GetBytes(body, "model").String(); got != model {
		t.Fatalf("model = %q, want %q", got, model)
	}
	if got := gjson.GetBytes(body, "stream"); !got.Exists() || !got.Bool() {
		t.Fatalf("stream = %s, want true (the free tier requires upstream streaming)", got.Raw)
	}
	if got := gjson.GetBytes(body, "stop").Array(); len(got) != 1 || got[0].String() != "\"cb_easp\"" {
		t.Fatalf("stop = %s, want exactly the CLI's own stop sequence: %s", gjson.GetBytes(body, "stop").Raw, body)
	}

	// provider must be merged, not clobbered.
	if got := gjson.GetBytes(body, "provider.data_collection").String(); got != "deny" {
		t.Fatalf("provider.data_collection = %q, want deny", got)
	}
	if got := gjson.GetBytes(body, "provider.order.0").String(); got != "freebuff" {
		t.Fatalf("existing provider object was clobbered: %s", body)
	}

	runRequests := backend.requestsForMethod(http.MethodPost, freebuffAgentRunsPath)
	start := runRequests[0]
	runID := gjson.GetBytes(start.body, "runId")
	if runID.Exists() {
		t.Fatalf("START request unexpectedly carries a runId: %s", start.body)
	}

	expectedKeys := []string{
		"freebuff_instance_id",
		"trace_session_id",
		"repo_snapshot",
		"llm_step_number",
		"run_id",
		"client_id",
		"cost_mode",
	}
	metadata := gjson.GetBytes(body, "codebuff_metadata")
	if !metadata.Exists() || !metadata.IsObject() {
		t.Fatalf("codebuff_metadata missing: %s", body)
	}
	for _, key := range expectedKeys {
		if !gjson.GetBytes(body, "codebuff_metadata."+key).Exists() {
			t.Fatalf("codebuff_metadata.%s missing from %s", key, body)
		}
	}
	if got := len(metadata.Map()); got != len(expectedKeys) {
		t.Fatalf("codebuff_metadata has %d keys, want %d: %s", got, len(expectedKeys), metadata.Raw)
	}
	if got := gjson.GetBytes(body, "codebuff_metadata.freebuff_instance_id").String(); got != "inst-1" {
		t.Fatalf("freebuff_instance_id = %q, want inst-1", got)
	}
	if got := gjson.GetBytes(body, "codebuff_metadata.llm_step_number").String(); got != "1" {
		t.Fatalf("llm_step_number = %q, want 1", got)
	}
	if got := gjson.GetBytes(body, "codebuff_metadata.cost_mode").String(); got != "free" {
		t.Fatalf("cost_mode = %q, want free", got)
	}
	// run_id must be the run the START call opened.
	finishes := backend.requestsForMethod(http.MethodPost, freebuffAgentRunsPath)
	finishRunID := gjson.GetBytes(finishes[len(finishes)-1].body, "runId").String()
	if got := gjson.GetBytes(body, "codebuff_metadata.run_id").String(); got == "" || got != finishRunID {
		t.Fatalf("run_id = %q, want the opened run %q", got, finishRunID)
	}
	if got := gjson.GetBytes(body, "codebuff_metadata.trace_session_id").String(); !uuidPattern.MatchString(got) {
		t.Fatalf("trace_session_id = %q, want a UUID", got)
	}
	if got := gjson.GetBytes(body, "codebuff_metadata.client_id").String(); !clientIDPattern.MatchString(got) {
		t.Fatalf("client_id = %q, want 11 lowercase base36 characters", got)
	}
}

var (
	uuidPattern     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	clientIDPattern = regexp.MustCompile(`^[0-9a-z]{11}$`)
)

func TestFreebuffExecutorClientIdentityIsStablePerCredential(t *testing.T) {
	backend := newFreebuffTestBackend()
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

	const model = "deepseek/deepseek-v4-pro"
	payload := freebuffTestPayload(model)
	for i := 0; i < 2; i++ {
		if _, err := freebuffTestExecute(t, executor, auth, model, payload); err != nil {
			t.Fatalf("Execute() #%d error = %v", i+1, err)
		}
	}

	bodies := freebuffTestChatBodies(t, backend)
	if len(bodies) != 2 {
		t.Fatalf("chat call count = %d, want 2", len(bodies))
	}
	first := gjson.GetBytes(bodies[0], "codebuff_metadata.client_id").String()
	second := gjson.GetBytes(bodies[1], "codebuff_metadata.client_id").String()
	if first == "" || first != second {
		t.Fatalf("client_id changed between calls on the same credential: %q then %q", first, second)
	}

	// The trace session identifies the conversation, so the same conversation keeps
	// its trace id, and a different one gets a different id.
	traceFirst := gjson.GetBytes(bodies[0], "codebuff_metadata.trace_session_id").String()
	traceSecond := gjson.GetBytes(bodies[1], "codebuff_metadata.trace_session_id").String()
	if traceFirst == "" || traceFirst != traceSecond {
		t.Fatalf("trace_session_id must be stable for one conversation: %q then %q", traceFirst, traceSecond)
	}

	other := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"a different question"}],"stream":false}`)
	if _, err := freebuffTestExecute(t, executor, auth, model, other); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	bodies = freebuffTestChatBodies(t, backend)
	traceOther := gjson.GetBytes(bodies[2], "codebuff_metadata.trace_session_id").String()
	if traceOther == "" || traceOther == traceFirst {
		t.Fatalf("a different conversation must get a fresh trace_session_id: %q then %q", traceFirst, traceOther)
	}
	if got := gjson.GetBytes(bodies[2], "codebuff_metadata.client_id").String(); got != first {
		t.Fatalf("client_id = %q, want the credential's stable id %q", got, first)
	}
}

func TestFreebuffExecutorStepNumberIncrementsWithinSession(t *testing.T) {
	backend := newFreebuffTestBackend()
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

	const model = "deepseek/deepseek-v4-pro"
	payload := freebuffTestPayload(model)
	for i := 0; i < 3; i++ {
		if _, err := freebuffTestExecute(t, executor, auth, model, payload); err != nil {
			t.Fatalf("Execute() #%d error = %v", i+1, err)
		}
	}

	bodies := freebuffTestChatBodies(t, backend)
	if len(bodies) != 3 {
		t.Fatalf("chat call count = %d, want 3", len(bodies))
	}
	for index, body := range bodies {
		want := strconv.Itoa(index + 1)
		if got := gjson.GetBytes(body, "codebuff_metadata.llm_step_number").String(); got != want {
			t.Fatalf("call %d llm_step_number = %q, want %q", index+1, got, want)
		}
	}
}

func TestFreebuffExecutorSystemPrompt(t *testing.T) {
	tests := []struct {
		name             string
		messages         string
		wantMessageCount int
		wantClientText   string
		wantArrayParts   int
	}{
		{
			name:             "no system message is inserted",
			messages:         `[{"role":"user","content":"hi"}]`,
			wantMessageCount: 2,
		},
		{
			name:             "existing system message is merged",
			messages:         `[{"role":"system","content":"Always answer in French."},{"role":"user","content":"hi"}]`,
			wantMessageCount: 2,
			wantClientText:   "Always answer in French.",
		},
		{
			name:             "developer message is merged and normalized",
			messages:         `[{"role":"developer","content":"Use tools sparingly."},{"role":"user","content":"hi"}]`,
			wantMessageCount: 2,
			wantClientText:   "Use tools sparingly.",
		},
		{
			name:             "array content system message keeps every client part",
			messages:         `[{"role":"system","content":[{"type":"text","text":"Follow the house style."},{"type":"text","text":"Never invent APIs."}]},{"role":"user","content":"hi"}]`,
			wantMessageCount: 2,
			wantClientText:   "Follow the house style.",
			wantArrayParts:   3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := newFreebuffTestBackend()
			executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

			const model = "deepseek/deepseek-v4-pro"
			payload := []byte(`{"model":"` + model + `","messages":` + tt.messages + `,"stream":false}`)
			if _, err := freebuffTestExecute(t, executor, auth, model, payload); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}

			bodies := freebuffTestChatBodies(t, backend)
			if len(bodies) != 1 {
				t.Fatalf("chat call count = %d, want 1", len(bodies))
			}
			body := bodies[0]
			messages := gjson.GetBytes(body, "messages").Array()
			if len(messages) != tt.wantMessageCount {
				t.Fatalf("messages count = %d, want %d; body=%s", len(messages), tt.wantMessageCount, body)
			}
			if got := strings.ToLower(messages[0].Get("role").String()); got != "system" {
				t.Fatalf("messages[0].role = %q, want system; body=%s", got, body)
			}
			if got := messages[0].Get("content"); got.Type == gjson.String {
				if !strings.HasPrefix(got.String(), freebuffIdentityPrompt) {
					t.Fatalf("identity line is not first: %q", got.String())
				}
				if !strings.HasPrefix(got.String(), freebuffSystemPreamble(time.Now())) {
					t.Fatalf("system content does not open with the official preamble: %q", got.String())
				}
				if tt.wantClientText != "" && !strings.Contains(got.String(), tt.wantClientText) {
					t.Fatalf("client system content was dropped: %q", got.String())
				}
				want := nativeSystemJoin(freebuffSystemPreamble(time.Now()), tt.wantClientText)
				if got.String() != want {
					t.Fatalf("system content = %q, want the preamble joined with the client text %q", got.String(), want)
				}
				return
			}
			parts := messages[0].Get("content").Array()
			if tt.wantArrayParts != 0 && len(parts) != tt.wantArrayParts {
				t.Fatalf("system content parts = %d, want %d; body=%s", len(parts), tt.wantArrayParts, body)
			}
			if !strings.HasPrefix(parts[0].Get("text").String(), freebuffIdentityPrompt) {
				t.Fatalf("identity line is not first: %s", parts[0].Raw)
			}
			for _, part := range parts[1:] {
				if tt.wantClientText != "" && part.Get("text").String() == tt.wantClientText {
					return
				}
			}
			t.Fatalf("client system content was dropped: %s", body)
		})
	}
}

func TestFreebuffExecutorAgentRunLifecycle(t *testing.T) {
	tests := []struct {
		name            string
		chatFailures    map[int]freebuffTestChatFailure
		wantErr         bool
		wantFinish      string
		wantChatCalls   int
		wantSessionCall int
	}{
		{
			name:            "successful call finishes the run as completed",
			wantFinish:      freebuffRunStatusCompleted,
			wantChatCalls:   1,
			wantSessionCall: 1,
		},
		{
			name: "failed upstream call still finishes the run",
			chatFailures: map[int]freebuffTestChatFailure{
				1: {status: http.StatusInternalServerError, body: `{"error":"upstream boom"}`},
			},
			wantErr:         true,
			wantFinish:      freebuffRunStatusError,
			wantChatCalls:   1,
			wantSessionCall: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := newFreebuffTestBackend()
			backend.chatFailures = tt.chatFailures
			executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

			const model = "deepseek/deepseek-v4-pro"
			_, err := freebuffTestExecute(t, executor, auth, model, freebuffTestPayload(model))
			if tt.wantErr && err == nil {
				t.Fatal("Execute() error = nil, want an upstream failure")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("Execute() error = %v", err)
			}

			runRequests := backend.requestsForMethod(http.MethodPost, freebuffAgentRunsPath)
			var starts, finishes []freebuffTestRequest
			for _, request := range runRequests {
				switch gjson.GetBytes(request.body, "action").String() {
				case "START":
					starts = append(starts, request)
				case "FINISH":
					finishes = append(finishes, request)
				}
			}
			if len(starts) != 1 {
				t.Fatalf("START count = %d, want 1", len(starts))
			}
			if len(finishes) != 1 {
				t.Fatalf("FINISH count = %d, want 1 (FINISH must not be skipped or duplicated)", len(finishes))
			}
			if got := backend.count(http.MethodPost, freebuffChatCompletionsURL); got != tt.wantChatCalls {
				t.Fatalf("chat call count = %d, want %d", got, tt.wantChatCalls)
			}
			if got := backend.count(http.MethodPost, freebuffSessionPath); got != tt.wantSessionCall {
				t.Fatalf("session POST count = %d, want %d", got, tt.wantSessionCall)
			}

			// START must precede the model call, and FINISH must follow it.
			startIndex := -1
			finishIndex := -1
			for index, request := range backend.snapshot() {
				if request.path == freebuffAgentRunsPath && gjson.GetBytes(request.body, "action").String() == "START" && startIndex < 0 {
					startIndex = index
				}
				if request.path == freebuffAgentRunsPath && gjson.GetBytes(request.body, "action").String() == "FINISH" {
					finishIndex = index
				}
			}
			chatIndex := backend.chatRequestIndex(1)
			if !(startIndex >= 0 && chatIndex > startIndex) {
				t.Fatalf("START (index %d) must precede the model call (index %d)", startIndex, chatIndex)
			}
			if !(finishIndex > chatIndex) {
				t.Fatalf("FINISH (index %d) must follow the model call (index %d)", finishIndex, chatIndex)
			}

			finish := finishes[0]
			if got := gjson.GetBytes(finish.body, "status").String(); got != tt.wantFinish {
				t.Fatalf("FINISH status = %q, want %q; body=%s", got, tt.wantFinish, finish.body)
			}
			// The captured CLI closes the run with a realistic single-step payload:
			// one step whose number matches the call, and totalSteps counting the
			// follow-up step it would take next.
			if got := gjson.GetBytes(finish.body, "totalSteps").Int(); got != 2 {
				t.Fatalf("FINISH totalSteps = %d, want 2 (one finished step plus the next one)", got)
			}
			if got := gjson.GetBytes(finish.body, "directCredits").Int(); got != 0 {
				t.Fatalf("FINISH directCredits = %d, want 0", got)
			}
			if got := gjson.GetBytes(finish.body, "totalCredits").Int(); got != 0 {
				t.Fatalf("FINISH totalCredits = %d, want 0", got)
			}
			steps := gjson.GetBytes(finish.body, "steps")
			if !steps.Exists() || !steps.IsArray() || len(steps.Array()) != 1 {
				t.Fatalf("FINISH steps = %s, want exactly one step entry", steps.Raw)
			}
			step := steps.Array()[0]
			for _, key := range []string{"id", "stepNumber", "credits", "childRunIds", "messageId", "status", "startTime"} {
				if !step.Get(key).Exists() {
					t.Fatalf("FINISH step is missing %q: %s", key, step.Raw)
				}
			}
			if got := step.Get("stepNumber").Int(); got != 1 {
				t.Fatalf("FINISH step stepNumber = %d, want 1", got)
			}
			if got := step.Get("status").String(); got != tt.wantFinish {
				t.Fatalf("FINISH step status = %q, want %q", got, tt.wantFinish)
			}
			if got := step.Get("childRunIds"); !got.IsArray() || len(got.Array()) != 0 {
				t.Fatalf("FINISH step childRunIds = %s, want an empty array", got.Raw)
			}
			if got := step.Get("startTime").String(); got == "" {
				t.Fatalf("FINISH step startTime is empty: %s", step.Raw)
			}
			// The step reports the completion id of the model call it belongs to.
			chatBodies := freebuffTestChatBodies(t, backend)
			if got := gjson.GetBytes(chatBodies[0], "codebuff_metadata.llm_step_number").String(); got != "1" {
				t.Fatalf("llm_step_number = %q, want 1", got)
			}
			if got := step.Get("messageId").String(); !strings.HasPrefix(got, "chatcmpl-") {
				t.Fatalf("FINISH step messageId = %q, want the model call's completion id", got)
			}
			if got := gjson.GetBytes(finish.body, "runId").String(); got == "" {
				t.Fatalf("FINISH runId is empty: %s", finish.body)
			}
			if got := finish.header.Get("Authorization"); got != "Bearer "+freebuffTestToken {
				t.Fatalf("FINISH Authorization = %q", got)
			}
			if got := finish.header.Get("x-freebuff-acting-user-id"); got != freebuffTestUserId() {
				t.Fatalf("FINISH x-freebuff-acting-user-id = %q", got)
			}
			if got := finish.header.Get("User-Agent"); got != freebuffRunUserAgent {
				t.Fatalf("FINISH User-Agent = %q, want %q", got, freebuffRunUserAgent)
			}
			if got := starts[0].header.Get("User-Agent"); got != freebuffRunUserAgent {
				t.Fatalf("START User-Agent = %q, want %q", got, freebuffRunUserAgent)
			}
		})
	}
}

func TestFreebuffExecutorRetriesOnceWithFreshSession(t *testing.T) {
	tests := []struct {
		name          string
		failure       freebuffTestChatFailure
		persistent    bool
		wantErr       bool
		wantChatCalls int
		wantCreates   int
	}{
		{
			name:          "session superseded",
			failure:       freebuffTestChatFailure{status: http.StatusConflict, body: `{"error":"session_superseded"}`},
			wantChatCalls: 2,
			wantCreates:   2,
		},
		{
			name:          "free mode requires the coding agent",
			failure:       freebuffTestChatFailure{status: http.StatusForbidden, body: `{"error":"free_mode_cli_required"}`},
			wantChatCalls: 2,
			wantCreates:   2,
		},
		{
			name:          "persistent supersede does not retry more than once",
			failure:       freebuffTestChatFailure{status: http.StatusConflict, body: `{"error":"session_superseded"}`},
			persistent:    true,
			wantErr:       true,
			wantChatCalls: 2,
			wantCreates:   2,
		},
		{
			name:          "persistent free mode rejection does not retry more than once",
			failure:       freebuffTestChatFailure{status: http.StatusForbidden, body: `{"error":"free_mode_cli_required"}`},
			persistent:    true,
			wantErr:       true,
			wantChatCalls: 2,
			wantCreates:   2,
		},
		{
			name:          "a non retryable failure is not retried",
			failure:       freebuffTestChatFailure{status: http.StatusBadRequest, body: `{"error":"invalid_request"}`},
			persistent:    true,
			wantErr:       true,
			wantChatCalls: 1,
			wantCreates:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := newFreebuffTestBackend()
			failures := map[int]freebuffTestChatFailure{}
			if tt.persistent {
				failures[1] = tt.failure
				failures[2] = tt.failure
			} else {
				failures[1] = tt.failure
			}
			backend.chatFailures = failures
			executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

			const model = "deepseek/deepseek-v4-pro"
			_, err := freebuffTestExecute(t, executor, auth, model, freebuffTestPayload(model))
			if tt.wantErr && err == nil {
				t.Fatal("Execute() error = nil, want the retry to fail")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("Execute() error = %v", err)
			}

			if got := backend.count(http.MethodPost, freebuffChatCompletionsURL); got != tt.wantChatCalls {
				t.Fatalf("chat call count = %d, want %d (retry must happen exactly once)", got, tt.wantChatCalls)
			}
			if got := backend.count(http.MethodPost, freebuffSessionPath); got != tt.wantCreates {
				t.Fatalf("session POST count = %d, want %d", got, tt.wantCreates)
			}

			bodies := freebuffTestChatBodies(t, backend)
			if len(bodies) > 1 {
				first := gjson.GetBytes(bodies[0], "codebuff_metadata.freebuff_instance_id").String()
				second := gjson.GetBytes(bodies[1], "codebuff_metadata.freebuff_instance_id").String()
				if first == second {
					t.Fatalf("retry reused the stale session %q", first)
				}
				if second != "inst-2" {
					t.Fatalf("retry session = %q, want the freshly created inst-2", second)
				}
			}

			runRequests := backend.requestsForMethod(http.MethodPost, freebuffAgentRunsPath)
			var statuses []string
			starts := 0
			for _, request := range runRequests {
				switch gjson.GetBytes(request.body, "action").String() {
				case "START":
					starts++
				case "FINISH":
					statuses = append(statuses, gjson.GetBytes(request.body, "status").String())
				}
			}
			if starts != tt.wantChatCalls {
				t.Fatalf("START count = %d, want one per model call (%d)", starts, tt.wantChatCalls)
			}
			if len(statuses) != tt.wantChatCalls {
				t.Fatalf("FINISH count = %d, want one per model call (%d); statuses=%v", len(statuses), tt.wantChatCalls, statuses)
			}
			if statuses[0] != freebuffRunStatusError {
				t.Fatalf("first FINISH status = %q, want error (the failed call is still closed)", statuses[0])
			}
			if !tt.wantErr && statuses[1] != freebuffRunStatusCompleted {
				t.Fatalf("retried FINISH status = %q, want completed", statuses[1])
			}
		})
	}
}

// freebuffMessageSystemText joins the text of a message content, which may be a
// plain string or an array of content parts.
func freebuffMessageSystemText(content gjson.Result) string {
	if content.Type == gjson.String {
		return content.String()
	}
	var text strings.Builder
	for _, part := range content.Array() {
		text.WriteString(part.Get("text").String())
		text.WriteString("\n")
	}
	return text.String()
}

// TestFreebuffExecutorNonOpenAISourceKeepsClientSystemPrompt covers the real
// client protocols: a Claude or Gemini request must reach the upstream as an
// OpenAI payload whose leading system message carries the identity line first and
// still contains the client's own system instructions.
func TestFreebuffExecutorNonOpenAISourceKeepsClientSystemPrompt(t *testing.T) {
	tests := []struct {
		name             string
		source           sdktranslator.Format
		responseFormat   sdktranslator.Format
		requestModel     string
		payload          string
		clientSystemText string
		assertResponse   func(t *testing.T, payload []byte)
	}{
		{
			name:             "claude client",
			source:           sdktranslator.FormatClaude,
			responseFormat:   sdktranslator.FormatClaude,
			requestModel:     "anthropic/claude-fable-5",
			payload:          `{"model":"anthropic/claude-fable-5","max_tokens":64,"system":[{"type":"text","text":"Always answer in French."}],"messages":[{"role":"user","content":"hi"}]}`,
			clientSystemText: "Always answer in French.",
			assertResponse: func(t *testing.T, payload []byte) {
				t.Helper()
				if got := gjson.GetBytes(payload, "type").String(); got != "message" {
					t.Fatalf("response type = %q, want message; payload=%s", got, payload)
				}
				if got := gjson.GetBytes(payload, "content.0.text").String(); got != "hello" {
					t.Fatalf("response content = %q, want hello; payload=%s", got, payload)
				}
			},
		},
		{
			name:             "gemini client",
			source:           sdktranslator.FormatGemini,
			responseFormat:   sdktranslator.FormatGemini,
			requestModel:     "google/gemini-3.8-flash",
			payload:          `{"model":"google/gemini-3.8-flash","systemInstruction":{"parts":[{"text":"Always answer in German."}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			clientSystemText: "Always answer in German.",
			assertResponse: func(t *testing.T, payload []byte) {
				t.Helper()
				// Reasoning is emitted as a leading thought part, so the answer part
				// is located rather than assumed to be first.
				found := false
				for _, part := range gjson.GetBytes(payload, "candidates.0.content.parts").Array() {
					if part.Get("text").String() == "hello" && !part.Get("thought").Bool() {
						found = true
					}
				}
				if !found {
					t.Fatalf("response has no answer part; payload=%s", payload)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := newFreebuffTestBackend()
			executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

			payload := []byte(tt.payload)
			response, err := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model:   tt.requestModel,
				Payload: payload,
			}, cliproxyexecutor.Options{
				SourceFormat:    tt.source,
				ResponseFormat:  tt.responseFormat,
				OriginalRequest: payload,
			})
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}

			bodies := freebuffTestChatBodies(t, backend)
			if len(bodies) != 1 {
				t.Fatalf("chat call count = %d, want 1", len(bodies))
			}
			messages := gjson.GetBytes(bodies[0], "messages").Array()
			if len(messages) == 0 {
				t.Fatalf("upstream payload has no messages: %s", bodies[0])
			}
			if got := strings.ToLower(messages[0].Get("role").String()); got != "system" {
				t.Fatalf("messages[0].role = %q, want system; body=%s", got, bodies[0])
			}
			systemText := freebuffMessageSystemText(messages[0].Get("content"))
			if !strings.HasPrefix(systemText, freebuffIdentityPrompt) {
				t.Fatalf("identity line is not first: %q", systemText)
			}
			if !strings.Contains(systemText, tt.clientSystemText) {
				t.Fatalf("client system instruction was dropped: %q", systemText)
			}
			tt.assertResponse(t, response.Payload)
		})
	}
}

func TestFreebuffExecutorBaseURLResolution(t *testing.T) {
	// The base URL is configurable through `freebuff.base-url`, and a per-credential
	// `base_url` wins over it.
	configBackend := newFreebuffTestBackend()
	configServer := httptest.NewServer(configBackend.handler(t))
	defer configServer.Close()
	credentialBackend := newFreebuffTestBackend()
	credentialServer := httptest.NewServer(credentialBackend.handler(t))
	defer credentialServer.Close()

	const model = "deepseek/deepseek-v4-pro"
	payload := freebuffTestPayload(model)

	t.Run("config base url is used without a credential override", func(t *testing.T) {
		executor := NewFreebuffExecutor(freebuffTestConfigWithBaseURL(t, configServer.URL))
		auth := newFreebuffTestAuth("")
		if _, err := freebuffTestExecute(t, executor, auth, model, payload); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if got := configBackend.count(http.MethodPost, freebuffSessionPath); got != 1 {
			t.Fatalf("session POST count on the configured base URL = %d, want 1", got)
		}
	})

	t.Run("credential base url wins over config", func(t *testing.T) {
		executor := NewFreebuffExecutor(freebuffTestConfigWithBaseURL(t, configServer.URL))
		auth := newFreebuffTestAuth(credentialServer.URL)
		if _, err := freebuffTestExecute(t, executor, auth, model, payload); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if got := credentialBackend.count(http.MethodPost, freebuffSessionPath); got != 1 {
			t.Fatalf("session POST count on the credential base URL = %d, want 1", got)
		}
		if got := configBackend.count(http.MethodPost, freebuffSessionPath); got != 1 {
			t.Fatalf("the configured base URL received %d extra calls, want 1 total", got)
		}
	})
}

func TestFreebuffExecutorEgressIgnoresProxyPool(t *testing.T) {
	// The backend rejects anonymous/VPN/hosting egress with
	// `403 {"status":"country_blocked","countryBlockReason":"anonymous_network"}`, so
	// the provider must not send its traffic through the proxy-wide pool unless the
	// credential opts back in through proxy_url.
	var proxyHits int32
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&proxyHits, 1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxyServer.Close)

	var logs bytes.Buffer
	previousOut := log.StandardLogger().Out
	previousLevel := log.GetLevel()
	log.SetOutput(&logs)
	log.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		log.SetOutput(previousOut)
		log.SetLevel(previousLevel)
	})

	t.Run("a credential without proxy settings egresses directly", func(t *testing.T) {
		logs.Reset()
		backend := newFreebuffTestBackend()
		executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)
		executor.cfg.ProxyURL = proxyServer.URL

		client := executor.newUpstreamHTTPClient(context.Background(), freebuffauth.Credentials{})
		transport, ok := client.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
		}
		if transport.Proxy != nil {
			t.Fatal("a credential without proxy settings must produce a direct transport")
		}
		// Positive control: the proxy-wide configuration is live, so a client built
		// without the override would have used the pool (and been country-blocked).
		poolClient := helps.NewProxyAwareHTTPClient(context.Background(), executor.cfg, auth, 0)
		poolTransport, ok := poolClient.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("pool transport type = %T, want *http.Transport", poolClient.Transport)
		}
		if poolTransport.Proxy == nil {
			t.Fatal("the proxy-wide configuration should still be honoured by other providers")
		}

		const model = "deepseek/deepseek-v4-pro"
		if _, err := freebuffTestExecute(t, executor, auth, model, freebuffTestPayload(model)); err != nil {
			t.Fatalf("Execute() error = %v, want direct egress to reach the backend", err)
		}
		if got := backend.count(http.MethodPost, freebuffSessionPath); got != 1 {
			t.Fatalf("session POST count on the backend = %d, want 1", got)
		}
		if got := atomic.LoadInt32(&proxyHits); got != 0 {
			t.Fatalf("the proxy pool received %d requests, want 0", got)
		}
		if output := logs.String(); !strings.Contains(output, "egress=direct") {
			t.Fatalf("egress mode log is missing:\n%s", output)
		}
	})

	t.Run("a credential proxy_url is honoured", func(t *testing.T) {
		logs.Reset()
		backend := newFreebuffTestBackend()
		executor, _, _ := freebuffTestExecutorAndAuth(t, backend)
		executor.cfg.ProxyURL = "http://global-pool.example.com:7896"

		client := executor.newUpstreamHTTPClient(context.Background(), freebuffauth.Credentials{ProxyURL: proxyServer.URL})
		transport, ok := client.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
		}
		if transport.Proxy == nil {
			t.Fatal("a credential proxy_url must configure a proxy function")
		}
		req := httptest.NewRequest(http.MethodPost, "https://www.codebuff.com"+freebuffSessionPath, nil)
		selected, err := transport.Proxy(req)
		if err != nil {
			t.Fatalf("proxy function error = %v", err)
		}
		if selected == nil || selected.String() != proxyServer.URL {
			t.Fatalf("selected proxy = %v, want the credential proxy %s", selected, proxyServer.URL)
		}

		output := logs.String()
		if !strings.Contains(output, "egress=credential-proxy") {
			t.Fatalf("egress mode log is missing:\n%s", output)
		}
		if strings.Contains(output, proxyServer.URL) {
			t.Fatalf("the egress log must not contain the proxy URL value:\n%s", output)
		}
	})
}

// TestFreebuffExecutorEgressFollowsGlobalProxy covers the freebuff.use-global-proxy
// opt-in. Both directions matter equally: with the flag on the global proxy-url
// must really be used, and with the flag off (or a credential override present)
// the pre-existing routes must stay exactly as they were - the flag changes the
// route on request, not the default for every deployment.
func TestFreebuffExecutorEgressFollowsGlobalProxy(t *testing.T) {
	const (
		globalProxy     = "http://global-proxy.example.com:7896"
		credentialProxy = "http://credential-proxy.example.com:8080"
	)

	newExecutor := func(t *testing.T, globalURL string, useGlobal bool) *FreebuffExecutor {
		t.Helper()
		executor, _, _ := freebuffTestExecutorAndAuth(t, newFreebuffTestBackend())
		executor.cfg.ProxyURL = globalURL
		executor.cfg.Freebuff.UseGlobalProxy = useGlobal
		return executor
	}

	// selectedProxy reports the proxy the transport would dial for a Freebuff
	// call, or "" when the transport egresses directly.
	selectedProxy := func(t *testing.T, executor *FreebuffExecutor, creds freebuffauth.Credentials) string {
		t.Helper()
		client := executor.newUpstreamHTTPClient(context.Background(), creds)
		transport, ok := client.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
		}
		if transport.Proxy == nil {
			return ""
		}
		req := httptest.NewRequest(http.MethodPost, "https://www.codebuff.com"+freebuffSessionPath, nil)
		selected, errProxy := transport.Proxy(req)
		if errProxy != nil {
			t.Fatalf("proxy function error = %v", errProxy)
		}
		if selected == nil {
			return ""
		}
		return selected.String()
	}

	t.Run("the flag routes Freebuff through the global proxy", func(t *testing.T) {
		executor := newExecutor(t, globalProxy, true)
		if got := selectedProxy(t, executor, freebuffauth.Credentials{}); got != globalProxy {
			t.Fatalf("selected proxy = %q, want the global proxy %q", got, globalProxy)
		}
		// resolveEgress must also label the route, so the decision is visible in
		// the logs instead of having to be inferred from configuration.
		if _, mode := executor.resolveEgress(freebuffauth.Credentials{}); mode != "global-proxy" {
			t.Fatalf("egress mode = %q, want %q", mode, "global-proxy")
		}
	})

	t.Run("without the flag the historical direct egress stands", func(t *testing.T) {
		executor := newExecutor(t, globalProxy, false)
		if got := selectedProxy(t, executor, freebuffauth.Credentials{}); got != "" {
			t.Fatalf("selected proxy = %q, want direct egress", got)
		}
	})

	t.Run("the flag without a configured global proxy still egresses directly", func(t *testing.T) {
		executor := newExecutor(t, "", true)
		if got := selectedProxy(t, executor, freebuffauth.Credentials{}); got != "" {
			t.Fatalf("selected proxy = %q, want direct egress when no global proxy is set", got)
		}
	})

	t.Run("a credential proxy_url outranks the global proxy", func(t *testing.T) {
		executor := newExecutor(t, globalProxy, true)
		creds := freebuffauth.Credentials{ProxyURL: credentialProxy}
		if got := selectedProxy(t, executor, creds); got != credentialProxy {
			t.Fatalf("selected proxy = %q, want the credential proxy %q", got, credentialProxy)
		}
	})

	t.Run("a credential direct still forces direct egress", func(t *testing.T) {
		executor := newExecutor(t, globalProxy, true)
		creds := freebuffauth.Credentials{ProxyURL: "direct"}
		if got := selectedProxy(t, executor, creds); got != "" {
			t.Fatalf("selected proxy = %q, want the credential override to keep egress direct", got)
		}
	})
}

func TestFreebuffExecutorAggregatesNonStreamResponse(t *testing.T) {
	tests := []struct {
		name           string
		sourceFormat   sdktranslator.Format
		responseFormat sdktranslator.Format
		assert         func(t *testing.T, payload []byte)
	}{
		{
			name:           "openai client receives an aggregated chat completion",
			sourceFormat:   sdktranslator.FormatOpenAI,
			responseFormat: sdktranslator.FormatOpenAI,
			assert: func(t *testing.T, payload []byte) {
				t.Helper()
				if got := gjson.GetBytes(payload, "object").String(); got != "chat.completion" {
					t.Fatalf("object = %q, want chat.completion; payload=%s", got, payload)
				}
				if got := gjson.GetBytes(payload, "choices.0.message.content").String(); got != "hello" {
					t.Fatalf("content = %q, want hello; payload=%s", got, payload)
				}
				if got := gjson.GetBytes(payload, "choices.0.message.reasoning_content").String(); got != "think" {
					t.Fatalf("reasoning_content = %q, want think", got)
				}
				if got := gjson.GetBytes(payload, "choices.0.finish_reason").String(); got != "stop" {
					t.Fatalf("finish_reason = %q, want stop", got)
				}
				if got := gjson.GetBytes(payload, "usage.total_tokens").Int(); got != 5 {
					t.Fatalf("usage.total_tokens = %d, want 5", got)
				}
			},
		},
		{
			name:           "claude client receives a translated message",
			sourceFormat:   sdktranslator.FormatOpenAI,
			responseFormat: sdktranslator.FormatClaude,
			assert: func(t *testing.T, payload []byte) {
				t.Helper()
				if got := gjson.GetBytes(payload, "type").String(); got != "message" {
					t.Fatalf("type = %q, want message; payload=%s", got, payload)
				}
				if got := gjson.GetBytes(payload, "content.0.text").String(); got != "hello" {
					t.Fatalf("content.0.text = %q, want hello; payload=%s", got, payload)
				}
				if got := gjson.GetBytes(payload, "stop_reason").String(); got != "end_turn" {
					t.Fatalf("stop_reason = %q, want end_turn", got)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := newFreebuffTestBackend()
			executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

			const model = "deepseek/deepseek-v4-pro"
			payload := freebuffTestPayload(model)
			response, err := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model:   model,
				Payload: payload,
			}, cliproxyexecutor.Options{
				SourceFormat:    tt.sourceFormat,
				ResponseFormat:  tt.responseFormat,
				OriginalRequest: payload,
			})
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if got := response.Headers.Get("Content-Type"); got != "application/json" {
				t.Fatalf("response Content-Type = %q, want application/json for the aggregated body", got)
			}
			tt.assert(t, response.Payload)
		})
	}
}

func TestFreebuffExecutorStreamsSSE(t *testing.T) {
	backend := newFreebuffTestBackend()
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

	const model = "deepseek/deepseek-v4-pro"
	payload := freebuffTestPayload(model)
	result, err := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAI,
		ResponseFormat:  sdktranslator.FormatOpenAI,
		Stream:          true,
		OriginalRequest: payload,
	})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	var content strings.Builder
	var reasoning strings.Builder
	var finishReasons []string
	chunks := 0
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		payload := strings.TrimSpace(string(chunk.Payload))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			continue
		}
		chunks++
		content.WriteString(gjson.Get(payload, "choices.0.delta.content").String())
		reasoning.WriteString(gjson.Get(payload, "choices.0.delta.reasoning_content").String())
		if finish := gjson.Get(payload, "choices.0.finish_reason").String(); finish != "" {
			finishReasons = append(finishReasons, finish)
		}
	}
	if chunks == 0 {
		t.Fatal("no stream chunks were forwarded to the client")
	}
	if got := content.String(); got != "hello" {
		t.Fatalf("streamed content = %q, want hello", got)
	}
	if got := reasoning.String(); got != "think" {
		t.Fatalf("streamed reasoning_content = %q, want think", got)
	}
	if len(finishReasons) != 1 || finishReasons[0] != "stop" {
		t.Fatalf("streamed finish reasons = %v, want a single stop", finishReasons)
	}

	// The upstream request must still be a decorated streaming call.
	bodies := freebuffTestChatBodies(t, backend)
	if len(bodies) != 1 {
		t.Fatalf("chat call count = %d, want 1", len(bodies))
	}
	if got := gjson.GetBytes(bodies[0], "stream").Bool(); !got {
		t.Fatalf("streaming call body stream = false: %s", bodies[0])
	}
	if got := gjson.GetBytes(bodies[0], "codebuff_metadata.cost_mode").String(); got != "free" {
		t.Fatalf("cost_mode = %q, want free", got)
	}
}

func TestFreebuffExecutorStreamDetectsUpstreamErrorPayload(t *testing.T) {
	backend := newFreebuffTestBackend()
	backend.sseBody = "data: {\"error\":\"free_mode_cli_required\"}\n\n"
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

	const model = "deepseek/deepseek-v4-pro"
	payload := freebuffTestPayload(model)
	result, err := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAI,
		ResponseFormat:  sdktranslator.FormatOpenAI,
		Stream:          true,
		OriginalRequest: payload,
	})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	if streamErr == nil {
		t.Fatal("stream chunk error = nil, want the upstream error payload to be reported")
	}

	// The run must still be finished, with an error status.
	statuses := freebuffTestFinishStatuses(t, backend)
	if len(statuses) != 1 || statuses[0] != freebuffRunStatusError {
		t.Fatalf("FINISH statuses = %v, want a single error", statuses)
	}
}

func TestFreebuffExecutorMissingCredentials(t *testing.T) {
	backend := newFreebuffTestBackend()
	server := httptest.NewServer(backend.handler(t))
	defer server.Close()
	executor := NewFreebuffExecutor(freebuffTestConfig(t))

	tests := []struct {
		name     string
		auth     *cliproxyauth.Auth
		wantWord string
	}{
		{
			name:     "missing auth token",
			auth:     &cliproxyauth.Auth{ID: "a", Provider: freebuffauth.ProviderKey, Metadata: map[string]any{"user_id": "user-1"}, Attributes: map[string]string{"base_url": server.URL}},
			wantWord: "auth token",
		},
		{
			name:     "missing user id",
			auth:     &cliproxyauth.Auth{ID: "a", Provider: freebuffauth.ProviderKey, Metadata: map[string]any{"auth_token": "test-token"}, Attributes: map[string]string{"base_url": server.URL}},
			wantWord: "user id",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const model = "deepseek/deepseek-v4-pro"
			_, err := freebuffTestExecute(t, executor, tt.auth, model, freebuffTestPayload(model))
			if err == nil {
				t.Fatal("Execute() error = nil, want a credential error")
			}
			if !strings.Contains(err.Error(), tt.wantWord) {
				t.Fatalf("Execute() error = %v, want it to mention %q", err, tt.wantWord)
			}
			if got := len(backend.snapshot()); got != 0 {
				t.Fatalf("recorded %d upstream requests, want 0 without credentials", got)
			}
		})
	}
}

func TestFreebuffExecutorRequestToFormatIsOpenAI(t *testing.T) {
	executor := NewFreebuffExecutor(freebuffTestConfig(t))
	for _, source := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, sdktranslator.FormatGemini} {
		if got := executor.RequestToFormat(cliproxyexecutor.Request{}, cliproxyexecutor.Options{SourceFormat: source}); got != sdktranslator.FormatOpenAI {
			t.Fatalf("RequestToFormat(%q) = %q, want openai", source, got)
		}
	}
}

func TestFreebuffExecutorMetadataKeysAreComplete(t *testing.T) {
	// Negative control for the decoration guard: a payload that already carries a
	// codebuff_metadata block must be overwritten with exactly the protocol keys.
	backend := newFreebuffTestBackend()
	executor, auth, _ := freebuffTestExecutorAndAuth(t, backend)

	const model = "deepseek/deepseek-v4-pro"
	payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"codebuff_metadata":{"stale":"value"}}`)
	if _, err := freebuffTestExecute(t, executor, auth, model, payload); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	bodies := freebuffTestChatBodies(t, backend)
	metadata := gjson.GetBytes(bodies[0], "codebuff_metadata")
	if metadata.Get("stale").Exists() {
		t.Fatalf("stale codebuff_metadata key survived: %s", metadata.Raw)
	}
	for key := range metadata.Map() {
		switch key {
		case "freebuff_instance_id", "trace_session_id", "repo_snapshot", "llm_step_number", "run_id", "client_id", "cost_mode":
		default:
			t.Fatalf("unexpected codebuff_metadata key %q in %s", key, metadata.Raw)
		}
	}
}

func freebuffTestFinishStatuses(t *testing.T, backend *freebuffTestBackend) []string {
	t.Helper()
	var statuses []string
	for _, request := range backend.requestsForMethod(http.MethodPost, freebuffAgentRunsPath) {
		if gjson.GetBytes(request.body, "action").String() == "FINISH" {
			statuses = append(statuses, gjson.GetBytes(request.body, "status").String())
		}
	}
	return statuses
}

func TestAggregateFreebuffSSE(t *testing.T) {
	tests := []struct {
		name    string
		stream  string
		wantErr bool
		assert  func(t *testing.T, payload []byte)
	}{
		{
			name:   "content reasoning and usage",
			stream: freebuffTestSSE(),
			assert: func(t *testing.T, payload []byte) {
				t.Helper()
				if got := gjson.GetBytes(payload, "choices.0.message.content").String(); got != "hello" {
					t.Fatalf("content = %q, want hello", got)
				}
				if got := gjson.GetBytes(payload, "choices.0.message.reasoning_content").String(); got != "think" {
					t.Fatalf("reasoning_content = %q, want think", got)
				}
				if got := gjson.GetBytes(payload, "usage.prompt_tokens").Int(); got != 3 {
					t.Fatalf("usage.prompt_tokens = %d, want 3", got)
				}
			},
		},
		{
			name:   "tool call deltas are merged by index",
			stream: "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"Read\",\"arguments\":\"{\\\"p\\\":\"}}]},\"finish_reason\":null}]}\n\ndata: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"1}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n",
			assert: func(t *testing.T, payload []byte) {
				t.Helper()
				if got := gjson.GetBytes(payload, "choices.0.message.tool_calls.0.id").String(); got != "call_1" {
					t.Fatalf("tool call id = %q, want call_1; payload=%s", got, payload)
				}
				if got := gjson.GetBytes(payload, "choices.0.message.tool_calls.0.function.arguments").String(); got != `{"p":1}` {
					t.Fatalf("tool call arguments = %q, want {\"p\":1}", got)
				}
				if got := gjson.GetBytes(payload, "choices.0.finish_reason").String(); got != "tool_calls" {
					t.Fatalf("finish_reason = %q, want tool_calls", got)
				}
			},
		},
		{
			name:    "error payload fails the aggregation",
			stream:  "data: {\"error\":\"session_superseded\"}\n\n",
			wantErr: true,
		},
		{
			name:    "empty stream fails the aggregation",
			stream:  "data: [DONE]\n\n",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, err := aggregateFreebuffSSE([]byte(tt.stream))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("aggregateFreebuffSSE() error = nil, payload=%s", payload)
				}
				return
			}
			if err != nil {
				t.Fatalf("aggregateFreebuffSSE() error = %v", err)
			}
			tt.assert(t, payload)
		})
	}
}
