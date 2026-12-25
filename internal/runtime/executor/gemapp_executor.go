package executor

// GemAppExecutor serves the Gemini app channel: requests are assembled here and
// executed inside the user's own browser through the websocket relay, so the
// upstream only ever sees traffic that carries the account's real cookie.
//
// Credential isolation is by auth ID. Page tokens and the model catalog are keyed
// on the runtime auth that owns the browser session, and a request never falls
// back to another session: the app channel has its own quota per account, so
// borrowing someone else's browser would spend their allowance and misreport the
// usage.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/wsrelay"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	// gemAppTokenTTL bounds how long a page token is reused. The `at` token lives
	// about an hour; fifteen minutes leaves room for clock skew.
	gemAppTokenTTL = 15 * time.Minute
	// gemAppCatalogTTL bounds the model catalog cache. The catalog only changes on
	// an upstream release or a plan upgrade.
	gemAppCatalogTTL = 10 * time.Minute
	// gemAppCatalogErrorTTL is the retry cooldown after a failed catalog read.
	gemAppCatalogErrorTTL = 90 * time.Second
	// gemAppCatalogTimeout bounds the catalog read so a stalled browser cannot
	// block auth registration.
	gemAppCatalogTimeout = 12 * time.Second
)

var (
	gemAppATRe  = regexp.MustCompile(`"SNlM0e":\s*"(.*?)"`)
	gemAppBLRe  = regexp.MustCompile(`"cfb2h":\s*"(.*?)"`)
	gemAppSIDRe = regexp.MustCompile(`"FdrFJe":\s*"(.*?)"`)
)

// gemAppToken is the token set the app page embeds for authenticated requests.
type gemAppToken struct {
	at      string
	bl      string
	fsid    string
	fetched time.Time
}

// gemAppCatalog is one account's model list.
type gemAppCatalog struct {
	models  []gemAppModel
	fetched time.Time
	err     error
}

// GemAppExecutor routes Gemini app requests through the websocket relay.
type GemAppExecutor struct {
	cfg   *config.Config
	relay *wsrelay.Manager

	mu       sync.Mutex
	tokens   map[string]*gemAppToken
	catalogs map[string]*gemAppCatalog
	reqID    atomic.Int64

	// onCatalogChange is notified (asynchronously) when a catalog read changes
	// the set of models advertised for a credential. The service installs it so
	// the registry can be re-registered without waiting for the browser to
	// reconnect: the scheduler snapshots each credential's model set at
	// registration time, and a snapshot that never sees the new catalog keeps
	// answering "no auth available" for models the account can select.
	onCatalogChange func(authID string)
}

// SetCatalogChangeHandler installs the callback invoked when a credential's
// model catalog changes. A nil handler disables notifications.
func (e *GemAppExecutor) SetCatalogChangeHandler(handler func(authID string)) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.onCatalogChange = handler
	e.mu.Unlock()
}

// UsesConfig reports whether this executor was built from cfg. Callers reuse an
// existing executor to keep its catalog cache, but a configuration reload
// replaces the pointer and the executor must then be rebuilt.
func (e *GemAppExecutor) UsesConfig(cfg *config.Config) bool {
	if e == nil {
		return false
	}
	return e.cfg == cfg
}

func (e *GemAppExecutor) notifyCatalogChange(authID string) {
	if e == nil || strings.TrimSpace(authID) == "" {
		return
	}
	e.mu.Lock()
	handler := e.onCatalogChange
	e.mu.Unlock()
	if handler == nil {
		return
	}
	// Run off the request path: a re-registration re-reads the catalog through
	// this same executor, and blocking here would hold the caller's goroutine
	// for the duration of that round trip.
	go handler(authID)
}

// NewGemAppExecutor creates a Gemini app executor bound to the browser relay.
func NewGemAppExecutor(cfg *config.Config, relay *wsrelay.Manager) *GemAppExecutor {
	return &GemAppExecutor{
		cfg:      cfg,
		relay:    relay,
		tokens:   make(map[string]*gemAppToken),
		catalogs: make(map[string]*gemAppCatalog),
	}
}

// Identifier returns the executor identifier.
func (e *GemAppExecutor) Identifier() string { return "gemapp" }

// PrepareRequest applies per-auth custom headers to an outgoing HTTP request.
func (e *GemAppExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest forwards an arbitrary HTTP request through the websocket relay.
func (e *GemAppExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("gemapp: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	if e.relay == nil {
		return nil, statusErr{code: http.StatusServiceUnavailable, msg: "gemapp: browser relay is not configured"}
	}
	if auth == nil || auth.ID == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "gemapp: missing relay session"}
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	if httpReq.URL == nil || strings.TrimSpace(httpReq.URL.String()) == "" {
		return nil, fmt.Errorf("gemapp: request URL is empty")
	}
	var body []byte
	if httpReq.Body != nil {
		read, errRead := io.ReadAll(httpReq.Body)
		if errRead != nil {
			return nil, errRead
		}
		body = read
		httpReq.Body = io.NopCloser(bytes.NewReader(read))
	}
	wsResp, errRelay := e.relay.NonStream(ctx, auth.ID, &wsrelay.HTTPRequest{
		Method:  httpReq.Method,
		URL:     httpReq.URL.String(),
		Headers: httpReq.Header.Clone(),
		Body:    body,
	})
	if errRelay != nil {
		return nil, errRelay
	}
	if wsResp == nil {
		return nil, fmt.Errorf("gemapp: relay returned no response")
	}
	statusText := http.StatusText(wsResp.Status)
	if statusText == "" {
		statusText = "Unknown"
	}
	return &http.Response{
		StatusCode:    wsResp.Status,
		Status:        fmt.Sprintf("%d %s", wsResp.Status, statusText),
		Header:        wsResp.Headers.Clone(),
		Body:          io.NopCloser(bytes.NewReader(wsResp.Body)),
		ContentLength: int64(len(wsResp.Body)),
		Request:       httpReq,
	}, nil
}

// Execute performs a non-streaming request.
func (e *GemAppExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if opts.Alt == "responses/compact" {
		return resp, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	geminiPayload, err := e.translateRequest(ctx, req, opts, false)
	if err != nil {
		return resp, err
	}
	prompt := gemAppPromptFromPayload(geminiPayload)
	if strings.TrimSpace(prompt) == "" {
		return resp, statusErr{code: http.StatusBadRequest, msg: "gemapp: the request contains no text content"}
	}
	spec, errModel := e.resolveModelForAuth(ctx, auth, baseModel)
	if errModel != nil {
		return resp, errModel
	}
	extended := gemAppExtendedFromPayload(geminiPayload)

	text, reasoning, errCollect := e.collect(ctx, auth, spec, prompt, extended)
	if errCollect != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errCollect)
		return resp, errCollect
	}
	if text == "" && reasoning == "" {
		return resp, statusErr{code: http.StatusBadGateway, msg: "gemapp: the upstream returned no content (the account may be restricted on the app side)"}
	}
	body := gemAppGeminiResponse(text, reasoning, prompt, spec.name)
	reporter.MarkFirstResponseByte()
	helps.AppendAPIResponseChunk(ctx, e.cfg, body)
	reporter.Publish(ctx, helps.ParseGeminiUsage(body))

	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	var param any
	out := sdktranslator.TranslateNonStream(ctx, sdktranslator.FromString("gemini"), responseFormat,
		req.Model, opts.OriginalRequest, geminiPayload, body, &param)
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	return cliproxyexecutor.Response{Payload: out}, nil
}

// ExecuteStream performs a streaming request.
func (e *GemAppExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	geminiPayload, err := e.translateRequest(ctx, req, opts, true)
	if err != nil {
		return nil, err
	}
	prompt := gemAppPromptFromPayload(geminiPayload)
	if strings.TrimSpace(prompt) == "" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "gemapp: the request contains no text content"}
	}
	spec, errModel := e.resolveModelForAuth(ctx, auth, baseModel)
	if errModel != nil {
		return nil, errModel
	}
	extended := gemAppExtendedFromPayload(geminiPayload)

	first, stream, errOpen := e.openStream(ctx, auth, spec, prompt, extended)
	if errOpen != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errOpen)
		return nil, errOpen
	}
	if first.Status != 0 && (first.Status < 200 || first.Status >= 300) {
		body := drainGemAppStream(stream, first)
		helps.RecordAPIResponseMetadata(ctx, e.cfg, first.Status, first.Headers.Clone())
		helps.RecordAPIResponseError(ctx, e.cfg, fmt.Errorf("gemapp: upstream status %d", first.Status))
		msg := strings.TrimSpace(body)
		if msg == "" {
			msg = fmt.Sprintf("gemapp: upstream returned status %d", first.Status)
		}
		return nil, statusErr{code: first.Status, msg: msg}
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, first.Status, first.Headers.Clone())
	reporter.StartResponseTTFT()

	out := make(chan cliproxyexecutor.StreamChunk)
	go func(initial wsrelay.StreamEvent, events <-chan wsrelay.StreamEvent) {
		defer close(out)
		defer reporter.EnsurePublished(ctx)

		toFormat := sdktranslator.FromString("gemini")
		responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
		originalRequest := opts.OriginalRequest
		if len(originalRequest) == 0 {
			originalRequest = req.Payload
		}
		var param any
		parser := newGemAppFrameParser()

		emit := func(delta gemAppDelta) error {
			frame := gemAppGeminiDeltaFrame(delta)
			lines := sdktranslator.TranslateStream(ctx, toFormat, responseFormat, req.Model, originalRequest, geminiPayload, frame, &param)
			for _, line := range lines {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: line}:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}

		fail := func(err error) {
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			reporter.PublishFailure(ctx, err)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: err}:
			case <-ctx.Done():
			}
		}

		handle := func(event wsrelay.StreamEvent) bool {
			switch event.Type {
			case wsrelay.MessageTypeStreamStart:
				return true
			case wsrelay.MessageTypeStreamChunk:
				if len(event.Payload) == 0 {
					return true
				}
				reporter.MarkFirstResponseByte()
				helps.AppendAPIResponseChunk(ctx, e.cfg, event.Payload)
				if errFeed := parser.Feed(event.Payload, emit); errFeed != nil {
					fail(errFeed)
					return false
				}
				return true
			case wsrelay.MessageTypeHTTPResp:
				if len(event.Payload) > 0 {
					reporter.MarkFirstResponseByte()
					helps.AppendAPIResponseChunk(ctx, e.cfg, event.Payload)
					if errFeed := parser.Feed(event.Payload, emit); errFeed != nil {
						fail(errFeed)
						return false
					}
				}
				return false
			case wsrelay.MessageTypeStreamEnd:
				return false
			case wsrelay.MessageTypeError:
				eventErr := event.Err
				if eventErr == nil {
					eventErr = fmt.Errorf("gemapp: relay reported an upstream error")
				}
				fail(eventErr)
				return false
			}
			return true
		}

		done := false
		if !handle(initial) {
			done = true
		}
		if !done {
			for event := range events {
				if !handle(event) {
					break
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		if parser.state.text == "" && parser.state.reasoning == "" {
			fail(fmt.Errorf("gemapp: the upstream returned no content (the account may be restricted on the app side)"))
			return
		}
		finish := gemAppGeminiFinishFrame(parser.state.text, prompt, spec.name)
		for _, line := range sdktranslator.TranslateStream(ctx, toFormat, responseFormat, req.Model, originalRequest, geminiPayload, finish, &param) {
			select {
			case out <- cliproxyexecutor.StreamChunk{Payload: line}:
			case <-ctx.Done():
				return
			}
		}
		reporter.Publish(ctx, helps.ParseGeminiUsage(finish))
	}(first, stream)

	return &cliproxyexecutor.StreamResult{Headers: first.Headers.Clone(), Chunks: out}, nil
}

// CountTokens estimates the prompt size. The app exposes no token counter, so
// this is the usual four-characters-per-token approximation and is reported as
// such by the caller path.
func (e *GemAppExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	geminiPayload, err := e.translateRequest(ctx, req, opts, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	prompt := gemAppPromptFromPayload(geminiPayload)
	count := int64(len([]rune(prompt))) / 4
	if count <= 0 {
		count = 1
	}
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	translated := sdktranslator.TranslateTokenCount(ctx, sdktranslator.FromString("gemini"), responseFormat, count, nil)
	return cliproxyexecutor.Response{Payload: translated}, nil
}

// Refresh is a no-op: the credential is the browser session, refreshed by the
// connector that owns it.
func (e *GemAppExecutor) Refresh(_ context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	return auth, nil
}

// Models returns the live catalog for one credential. It is consulted when the
// auth is registered so that /v1/models reflects what the account can actually
// select instead of a hardcoded guess.
func (e *GemAppExecutor) Models(ctx context.Context, auth *cliproxyauth.Auth) []*registry.ModelInfo {
	models, err := e.catalogForAuth(ctx, auth)
	if err != nil {
		// Keep the builtin entries addressable while the live read is broken:
		// an account that cannot be read is not an account without models.
		models = gemAppBuiltinModels
	} else {
		models = mergeGemAppModels(models, gemAppBuiltinModels)
	}
	out := make([]*registry.ModelInfo, 0, len(models))
	now := time.Now().Unix()
	for _, model := range models {
		out = append(out, &registry.ModelInfo{
			ID:          model.name,
			Object:      "model",
			Created:     now,
			OwnedBy:     "google",
			Type:        "gemini",
			DisplayName: model.display,
			Name:        model.name,
			Description: fmt.Sprintf("Gemini app channel (%s)", model.category),
			SupportedGenerationMethods: []string{
				"generateContent",
				"streamGenerateContent",
			},
		})
	}
	return out
}

// ---------------------------------------------------------------- request building

func (e *GemAppExecutor) translateRequest(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool) ([]byte, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	if from == "" {
		from = sdktranslator.FromString("openai")
	}
	to := sdktranslator.FromString("gemini")
	payload := helps.TranslateRequestWithCodexMultiAgentV2(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, stream)
	if len(payload) == 0 {
		payload = req.Payload
	}
	// The app channel carries text only. Provider-only knobs are removed here so
	// the body cannot imply capabilities the upstream does not have.
	for _, path := range []string{"tools", "toolConfig", "generationConfig", "safetySettings", "cachedContent"} {
		payload, _ = sjson.DeleteBytes(payload, path)
	}
	return payload, nil
}

// gemAppPromptFromPayload flattens Gemini contents into the single text prompt the
// app expects.
func gemAppPromptFromPayload(payload []byte) string {
	var builder strings.Builder
	if system := gjson.GetBytes(payload, "systemInstruction.parts"); system.IsArray() {
		text := gemAppPartsText(system)
		if text != "" {
			builder.WriteString(text)
		}
	}
	contents := gjson.GetBytes(payload, "contents")
	if !contents.IsArray() {
		return strings.TrimSpace(builder.String())
	}
	if contents.Get("#").Int() == 1 {
		role := strings.ToLower(contents.Get("0.role").String())
		text := gemAppPartsText(contents.Get("0.parts"))
		if (role == "user" || role == "") && text != "" {
			if builder.Len() == 0 {
				return text
			}
			return strings.TrimSpace(builder.String() + "\n\n" + text)
		}
	}
	contents.ForEach(func(_, content gjson.Result) bool {
		text := gemAppPartsText(content.Get("parts"))
		if text == "" {
			return true
		}
		if builder.Len() > 0 {
			builder.WriteString("\n\n")
		}
		switch strings.ToLower(content.Get("role").String()) {
		case "model", "assistant":
			builder.WriteString("[Assistant]\n")
		case "system":
			builder.WriteString("[System]\n")
		default:
			builder.WriteString("[User]\n")
		}
		builder.WriteString(text)
		return true
	})
	return strings.TrimSpace(builder.String())
}

func gemAppPartsText(parts gjson.Result) string {
	if !parts.IsArray() {
		return ""
	}
	var builder strings.Builder
	parts.ForEach(func(_, part gjson.Result) bool {
		if text := part.Get("text").String(); text != "" {
			builder.WriteString(text)
			return true
		}
		if part.Get("inlineData").Exists() || part.Get("fileData").Exists() {
			builder.WriteString("[attachment omitted: the Gemini app channel carries text only]")
		}
		return true
	})
	return builder.String()
}

// gemAppExtendedFromPayload reads the thinking budget. The app only exposes an
// on/off switch, so any positive budget means extended thinking.
func gemAppExtendedFromPayload(payload []byte) bool {
	budget := gjson.GetBytes(payload, "generationConfig.thinkingConfig.thinkingBudget")
	if budget.Exists() && budget.Type == gjson.Number && budget.Int() == 0 {
		return false
	}
	return true
}

func (e *GemAppExecutor) nextReqID() int64 {
	return 10000 + e.reqID.Add(100003)%90000
}

// buildStreamRequest assembles the form body, query and headers for one call.
//
// Cookie, User-Agent, Accept-Encoding and Origin are deliberately absent: the
// request is executed by a page on gemini.google.com, so the browser supplies
// them and rejects attempts to override them anyway.
func (e *GemAppExecutor) buildStreamRequest(token *gemAppToken, spec gemAppModel, prompt string, extended bool) (string, http.Header, []byte) {
	sessionUUID := newGemAppUUID()
	inner := gemAppBuildInner(prompt, spec, sessionUUID, extended)
	innerJSON, err := json.Marshal(inner)
	if err != nil {
		innerJSON = []byte("[]")
	}
	outer, err := json.Marshal([]any{nil, string(innerJSON)})
	if err != nil {
		outer = []byte("[]")
	}
	form := url.Values{}
	form.Set("at", token.at)
	form.Set("f.req", string(outer))

	query := url.Values{}
	query.Set("hl", "en")
	query.Set("_reqid", strconv.FormatInt(e.nextReqID(), 10))
	query.Set("rt", "c")
	if token.bl != "" {
		query.Set("bl", token.bl)
	}
	if token.fsid != "" {
		query.Set("f.sid", token.fsid)
	}

	headers := http.Header{}
	headers.Set("Content-Type", "application/x-www-form-urlencoded;charset=utf-8")
	headers.Set("Origin", gemAppOrigin)
	headers.Set("Referer", gemAppOrigin+"/")
	headers.Set("X-Same-Domain", "1")
	headers.Set("Accept-Language", "en-US,en;q=0.9")
	headers.Set(gemAppModelHeader, gemAppModelHeaderValue(spec, sessionUUID, extended))
	headers.Set(gemAppTraceHeader, fmt.Sprintf(`["%s",1]`, sessionUUID))
	headers.Set("x-goog-ext-73010989-jspb", "[0]")
	headers.Set("x-goog-ext-73010990-jspb", "[0,0,0]")
	return gemAppStreamURL + "?" + query.Encode(), headers, []byte(form.Encode())
}

// ---------------------------------------------------------------- relay plumbing

// openStream issues a StreamGenerate call, retrying once with a refreshed page
// token when the upstream rejects the session.
func (e *GemAppExecutor) openStream(ctx context.Context, auth *cliproxyauth.Auth, spec gemAppModel, prompt string, extended bool) (wsrelay.StreamEvent, <-chan wsrelay.StreamEvent, error) {
	if e.relay == nil {
		return wsrelay.StreamEvent{}, nil, statusErr{code: http.StatusServiceUnavailable, msg: "gemapp: browser relay is not configured"}
	}
	if auth == nil || auth.ID == "" {
		return wsrelay.StreamEvent{}, nil, statusErr{code: http.StatusUnauthorized, msg: "gemapp: missing relay session"}
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		token, errToken := e.sessionToken(ctx, auth, attempt > 0)
		if errToken != nil {
			return wsrelay.StreamEvent{}, nil, errToken
		}
		endpoint, headers, body := e.buildStreamRequest(token, spec, prompt, extended)
		helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
			URL:       endpoint,
			Method:    http.MethodPost,
			Headers:   headers.Clone(),
			Body:      body,
			Provider:  e.Identifier(),
			AuthID:    auth.ID,
			AuthLabel: auth.Label,
		})
		events, errStream := e.relay.Stream(ctx, auth.ID, &wsrelay.HTTPRequest{
			Method:  http.MethodPost,
			URL:     endpoint,
			Headers: headers,
			Body:    body,
		})
		if errStream != nil {
			lastErr = errStream
			e.forgetToken(auth.ID)
			continue
		}
		first, ok := <-events
		if !ok {
			lastErr = fmt.Errorf("gemapp: relay closed before the first event")
			e.forgetToken(auth.ID)
			continue
		}
		if attempt == 0 && gemAppRetryableStatus(first.Status) {
			drainGemAppStream(events, first)
			e.forgetToken(auth.ID)
			continue
		}
		return first, events, nil
	}
	if lastErr == nil {
		lastErr = statusErr{code: http.StatusBadGateway, msg: "gemapp: the relay session rejected the request"}
	}
	return wsrelay.StreamEvent{}, nil, lastErr
}

// collect runs a non-streaming call and returns the assembled answer.
func (e *GemAppExecutor) collect(ctx context.Context, auth *cliproxyauth.Auth, spec gemAppModel, prompt string, extended bool) (string, string, error) {
	if e.relay == nil {
		return "", "", statusErr{code: http.StatusServiceUnavailable, msg: "gemapp: browser relay is not configured"}
	}
	if auth == nil || auth.ID == "" {
		return "", "", statusErr{code: http.StatusUnauthorized, msg: "gemapp: missing relay session"}
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		token, errToken := e.sessionToken(ctx, auth, attempt > 0)
		if errToken != nil {
			return "", "", errToken
		}
		endpoint, headers, body := e.buildStreamRequest(token, spec, prompt, extended)
		helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
			URL:       endpoint,
			Method:    http.MethodPost,
			Headers:   headers.Clone(),
			Body:      body,
			Provider:  e.Identifier(),
			AuthID:    auth.ID,
			AuthLabel: auth.Label,
		})
		resp, errRelay := e.relay.NonStream(ctx, auth.ID, &wsrelay.HTTPRequest{
			Method:  http.MethodPost,
			URL:     endpoint,
			Headers: headers,
			Body:    body,
		})
		if errRelay != nil {
			lastErr = errRelay
			e.forgetToken(auth.ID)
			continue
		}
		helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.Status, resp.Headers.Clone())
		if resp.Status != http.StatusOK {
			detail := strings.TrimSpace(string(resp.Body))
			if len(detail) > 500 {
				detail = detail[:500]
			}
			if attempt == 0 && gemAppRetryableStatus(resp.Status) {
				e.forgetToken(auth.ID)
				lastErr = statusErr{code: resp.Status, msg: detail}
				continue
			}
			return "", "", statusErr{code: resp.Status, msg: detail}
		}
		parser := newGemAppFrameParser()
		if errFeed := parser.Feed(resp.Body, nil); errFeed != nil {
			return "", "", errFeed
		}
		return parser.state.text, parser.state.reasoning, nil
	}
	if lastErr == nil {
		lastErr = statusErr{code: http.StatusBadGateway, msg: "gemapp: the relay session rejected the request"}
	}
	return "", "", lastErr
}

// drainGemAppStream reads until the terminal event and returns whatever payload
// the upstream had already emitted, so the error message keeps the detail.
func drainGemAppStream(events <-chan wsrelay.StreamEvent, first wsrelay.StreamEvent) string {
	var body bytes.Buffer
	if len(first.Payload) > 0 {
		body.Write(first.Payload)
	}
	if events == nil {
		return body.String()
	}
	for event := range events {
		if len(event.Payload) > 0 {
			body.Write(event.Payload)
		}
		if event.Type == wsrelay.MessageTypeStreamEnd || event.Type == wsrelay.MessageTypeHTTPResp || event.Type == wsrelay.MessageTypeError {
			break
		}
	}
	return body.String()
}

func gemAppRetryableStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return true
	}
	return false
}

// ---------------------------------------------------------------- tokens and catalog

// sessionToken returns the page token for one credential.
//
// The connector that owns the browser publishes fresh tokens on the auth
// attributes; anything else is read from the page through the relay. Both are
// scoped to this auth ID, so one account's token can never be used for another.
func (e *GemAppExecutor) sessionToken(ctx context.Context, auth *cliproxyauth.Auth, force bool) (*gemAppToken, error) {
	if auth == nil || auth.ID == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "gemapp: missing relay session"}
	}
	if !force {
		if attrs := auth.Attributes; attrs != nil {
			if at := strings.TrimSpace(attrs[gemAppAttrAT]); at != "" {
				return &gemAppToken{
					at:      at,
					bl:      strings.TrimSpace(attrs[gemAppAttrBL]),
					fsid:    strings.TrimSpace(attrs[gemAppAttrSID]),
					fetched: time.Now(),
				}, nil
			}
		}
		e.mu.Lock()
		cached := e.tokens[auth.ID]
		e.mu.Unlock()
		if cached != nil && time.Since(cached.fetched) < gemAppTokenTTL {
			return cached, nil
		}
	}
	token, err := e.fetchPageToken(ctx, auth.ID)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.tokens[auth.ID] = token
	e.mu.Unlock()
	return token, nil
}

func (e *GemAppExecutor) forgetToken(authID string) {
	e.mu.Lock()
	delete(e.tokens, authID)
	delete(e.catalogs, authID)
	e.mu.Unlock()
}

// fetchPageToken reads the token set out of the app page HTML.
func (e *GemAppExecutor) fetchPageToken(ctx context.Context, authID string) (*gemAppToken, error) {
	if e.relay == nil {
		return nil, statusErr{code: http.StatusServiceUnavailable, msg: "gemapp: browser relay is not configured"}
	}
	headers := http.Header{}
	headers.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	headers.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err := e.relay.NonStream(ctx, authID, &wsrelay.HTTPRequest{
		Method:  http.MethodGet,
		URL:     gemAppPageURL,
		Headers: headers,
	})
	if err != nil {
		return nil, fmt.Errorf("gemapp: read the app page: %w", err)
	}
	if resp.Status != http.StatusOK {
		return nil, statusErr{code: resp.Status, msg: fmt.Sprintf("gemapp: the app page returned status %d (is the browser still signed in?)", resp.Status)}
	}
	page := string(resp.Body)
	at := gemAppATRe.FindStringSubmatch(page)
	if len(at) < 2 || strings.TrimSpace(at[1]) == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "gemapp: the app page carries no session token (the browser session expired, sign in again)"}
	}
	token := &gemAppToken{at: at[1], fetched: time.Now()}
	if match := gemAppBLRe.FindStringSubmatch(page); len(match) >= 2 {
		token.bl = match[1]
	}
	if match := gemAppSIDRe.FindStringSubmatch(page); len(match) >= 2 {
		token.fsid = match[1]
	}
	return token, nil
}

// resolveModelForAuth looks the requested name up in this credential's catalog.
//
// A name the catalog does not contain is a client error, not an upstream failure:
// the account simply cannot select that model. Falling back to a different model
// would answer with something the caller did not ask for.
func (e *GemAppExecutor) resolveModelForAuth(ctx context.Context, auth *cliproxyauth.Auth, requested string) (gemAppModel, error) {
	models, catalogErr := e.catalogForAuth(ctx, auth)
	if catalogErr == nil && len(models) > 0 {
		if model, ok := matchGemAppModel(models, requested); ok {
			return model, nil
		}
	}
	if catalogErr != nil {
		// A broken egress or an expired session must not be reported as "model not
		// found": the caller would go fix the model name while the real problem is
		// the browser session.
		var status statusErr
		if asStatusErr(catalogErr, &status) && status.code >= 500 {
			return gemAppModel{}, catalogErr
		}
		if model, ok := matchGemAppModel(gemAppBuiltinModels, requested); ok {
			return model, nil
		}
		return gemAppModel{}, statusErr{code: http.StatusBadGateway, msg: "gemapp: read the model catalog: " + catalogErr.Error()}
	}
	if model, ok := matchGemAppModel(gemAppBuiltinModels, requested); ok {
		return model, nil
	}
	available := make([]string, 0, len(models))
	for _, model := range models {
		available = append(available, model.name)
	}
	if len(available) == 0 {
		available = gemAppModelNames()
	}
	return gemAppModel{}, statusErr{
		code: http.StatusBadRequest,
		msg: fmt.Sprintf("gemapp: this account has no model %q (available: %s)",
			requested, strings.Join(available, ", ")),
	}
}

// catalogForAuth returns the model list for one credential, cached per auth ID.
func (e *GemAppExecutor) catalogForAuth(ctx context.Context, auth *cliproxyauth.Auth) ([]gemAppModel, error) {
	if auth == nil || auth.ID == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "gemapp: missing relay session"}
	}
	e.mu.Lock()
	cached := e.catalogs[auth.ID]
	e.mu.Unlock()

	ttl := gemAppCatalogTTL
	if cached != nil && cached.err != nil {
		ttl = gemAppCatalogErrorTTL
	}
	if cached != nil && time.Since(cached.fetched) < ttl {
		return cached.models, cached.err
	}
	// A stalled browser must not hold up auth registration: the catalog read is
	// bounded, and a timeout degrades to the builtin entries.
	discoveryCtx, cancel := context.WithTimeout(ctx, gemAppCatalogTimeout)
	defer cancel()
	models, err := e.discoverCatalog(discoveryCtx, auth)
	if err != nil {
		log.Infof("gemapp: catalog read failed for %s: %v (falling back to builtin models)", auth.ID, err)
	}
	entry := &gemAppCatalog{models: models, fetched: time.Now(), err: err}
	// A later read that changes the advertised set has to reach the registry:
	// re-registration is what refreshes the scheduler's per-credential model
	// snapshot. The first read never notifies, because the registration that
	// triggered it already publishes this same catalog.
	previous := ""
	if cached != nil {
		previous = gemAppModelFingerprint(cached.models)
	}
	e.mu.Lock()
	e.catalogs[auth.ID] = entry
	e.mu.Unlock()
	if cached != nil && err == nil && gemAppModelFingerprint(models) != previous {
		e.notifyCatalogChange(auth.ID)
	}
	return models, err
}

// discoverCatalog runs the model-picker RPC for this credential.
func (e *GemAppExecutor) discoverCatalog(ctx context.Context, auth *cliproxyauth.Auth) ([]gemAppModel, error) {
	token, errToken := e.sessionToken(ctx, auth, false)
	if errToken != nil {
		return nil, errToken
	}
	body := url.Values{}
	body.Set("f.req", `[[["`+gemAppStatusRPC+`","[]",null,"generic"]]]`)
	body.Set("at", token.at)

	query := url.Values{}
	query.Set("rpcids", gemAppStatusRPC)
	query.Set("source-path", "/app")
	query.Set("hl", "en")
	query.Set("rt", "c")
	query.Set("_reqid", strconv.FormatInt(e.nextReqID(), 10))
	if token.bl != "" {
		query.Set("bl", token.bl)
	}
	if token.fsid != "" {
		query.Set("f.sid", token.fsid)
	}

	headers := http.Header{}
	headers.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	headers.Set("Accept-Language", "en-US,en;q=0.9")
	headers.Set("Origin", gemAppOrigin)
	headers.Set("Referer", gemAppPageURL)
	headers.Set("X-Same-Domain", "1")

	resp, err := e.relay.NonStream(ctx, auth.ID, &wsrelay.HTTPRequest{
		Method:  http.MethodPost,
		URL:     gemAppBatchURL + "?" + query.Encode(),
		Headers: headers,
		Body:    []byte(body.Encode()),
	})
	if err != nil {
		return nil, fmt.Errorf("gemapp: read the model catalog: %w", err)
	}
	if resp.Status != http.StatusOK {
		detail := strings.TrimSpace(string(resp.Body))
		if len(detail) > 200 {
			detail = detail[:200]
		}
		return nil, statusErr{code: resp.Status, msg: fmt.Sprintf("gemapp: catalog RPC returned status %d: %s", resp.Status, detail)}
	}
	payload, errFind := gemAppFindRPCResult(resp.Body, gemAppStatusRPC)
	if errFind != nil {
		return nil, errFind
	}
	return parseGemAppUserStatus(payload)
}

// ---------------------------------------------------------------- response shaping

// gemAppGeminiDeltaFrame wraps one delta as a Gemini generateContent chunk.
func gemAppGeminiDeltaFrame(delta gemAppDelta) []byte {
	parts := make([]any, 0, 2)
	if delta.Reasoning != "" {
		parts = append(parts, map[string]any{"text": delta.Reasoning, "thought": true})
	}
	if delta.Text != "" {
		parts = append(parts, map[string]any{"text": delta.Text})
	}
	frame := map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{"parts": parts, "role": "model"},
			"index":   0,
		}},
	}
	encoded, err := json.Marshal(frame)
	if err != nil {
		return []byte(`{"candidates":[]}`)
	}
	return encoded
}

// gemAppGeminiFinishFrame closes the stream with a finish reason and estimated usage.
func gemAppGeminiFinishFrame(text, prompt, model string) []byte {
	frame := map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"parts": []any{}, "role": "model"},
			"finishReason": "STOP",
			"index":        0,
		}},
		"modelVersion":  model,
		"usageMetadata": gemAppUsage(prompt, text),
	}
	encoded, err := json.Marshal(frame)
	if err != nil {
		return []byte(`{"candidates":[]}`)
	}
	return encoded
}

// gemAppGeminiResponse builds a complete non-streaming response.
func gemAppGeminiResponse(text, reasoning, prompt, model string) []byte {
	parts := make([]any, 0, 2)
	if reasoning != "" {
		parts = append(parts, map[string]any{"text": reasoning, "thought": true})
	}
	parts = append(parts, map[string]any{"text": text})
	resp := map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"parts": parts, "role": "model"},
			"finishReason": "STOP",
			"index":        0,
		}},
		"modelVersion":  model,
		"usageMetadata": gemAppUsage(prompt, text),
	}
	encoded, err := json.Marshal(resp)
	if err != nil {
		return []byte(`{"candidates":[]}`)
	}
	return encoded
}

// gemAppUsage approximates token counts. The app frames carry no counters, so the
// estimate is the standard four-characters-per-token ratio; it exists so clients
// that require a usage block do not choke, not as a billing figure.
func gemAppUsage(prompt, text string) map[string]any {
	promptTokens := int64(len([]rune(prompt))) / 4
	outputTokens := int64(len([]rune(text))) / 4
	if promptTokens <= 0 {
		promptTokens = 1
	}
	if outputTokens <= 0 {
		outputTokens = 1
	}
	return map[string]any{
		"promptTokenCount":     promptTokens,
		"candidatesTokenCount": outputTokens,
		"totalTokenCount":      promptTokens + outputTokens,
	}
}

// asStatusErr unwraps a statusErr through the error chain.
func asStatusErr(err error, target *statusErr) bool {
	for err != nil {
		if value, ok := err.(statusErr); ok {
			*target = value
			return true
		}
		unwrapper, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = unwrapper.Unwrap()
	}
	return false
}
