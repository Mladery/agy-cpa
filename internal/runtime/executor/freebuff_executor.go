package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	freebuffauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/freebuff"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	freebuffSessionPath        = "/api/v1/freebuff/session"
	freebuffAgentRunsPath      = "/api/v1/agent-runs"
	freebuffChatCompletionsURL = "/api/v1/chat/completions"

	// freebuffChatUserAgent mirrors the official client's chat call identity.
	freebuffChatUserAgent = "ai-sdk/openai-compatible/0.0.0-test/codebuff ai-sdk/provider-utils/3.0.25 runtime/browser"
	// freebuffRunUserAgent mirrors the official client's agent-run call identity.
	freebuffRunUserAgent = "Bun/1.3.14"

	// freebuffSSEGzipRecoveryHeader/Value is the stream opt-in the official client
	// always sends on its chat call, and the free tier's request gate reads it as
	// the CLI fingerprint. Without it the backend answers the chat call with the
	// misleading HTTP 410 freebuff_update_required ("This version of Freebuff is
	// out of date") even when the released client IS the latest and the session
	// was admitted a moment earlier.
	//
	// Measured 2026-10-16 against a live account, one header at a time on top of
	// an otherwise byte identical production shaped call (legacy session, legacy
	// model id, official preamble, official stop list, codebuff_metadata):
	//   nothing added                -> 410 freebuff_update_required  x3
	//   x-freebuff-env               -> 410 freebuff_update_required  x3
	//   x-freebuff-model             -> 410 freebuff_update_required  x3
	//   x-freebuff-sse-gzip-recovery -> 200, live SSE stream          x3
	// so this single header is both necessary and sufficient.
	freebuffSSEGzipRecoveryHeader = "x-freebuff-sse-gzip-recovery"
	freebuffSSEGzipRecoveryValue  = "1"

	// freebuffModelAliasPrefix is stripped from a requested model name so both the
	// raw upstream id and the provider-prefixed alias resolve to the same model.
	freebuffModelAliasPrefix = freebuffauth.ModelAliasPrefix

	// freebuffIdentityPrompt is the system prompt the free tier requires. A model
	// call without it is rejected with 403 free_mode_cli_required.
	freebuffIdentityPrompt = "You are Buffy, the coding agent behind Codebuff."

	// freebuffSessionRefreshLead is how long before expiry a cached instance is
	// refreshed instead of reused.
	freebuffSessionRefreshLead = 60 * time.Second
	// freebuffSessionFallbackTTL covers session responses without expiry fields.
	freebuffSessionFallbackTTL = time.Hour

	freebuffControlRequestTimeout = 30 * time.Second
	freebuffFinishRunTimeout      = 15 * time.Second
	freebuffMaxErrorBodyBytes     = 1 << 20

	// freebuffDirectEgress is the helper's documented override value that disables
	// the proxy function entirely, so the provider ignores the proxy-wide pool.
	freebuffDirectEgress = "direct"

	// freebuffRateLimitFallbackCooldown bounds the cooldown of a rate limited
	// credential whose response reported no usable reset time.
	freebuffRateLimitFallbackCooldown = 15 * time.Minute
)

// Freebuff error codes that require special retry handling.
const (
	freebuffErrSessionSuperseded   = "session_superseded"
	freebuffErrFreeModeCLIRequired = "free_mode_cli_required"
	// freebuffErrBanned is reported when the backend banned the account. It
	// disables the credential permanently, because every further call would only
	// deepen the ban.
	freebuffErrBanned = "banned"
	// freebuffErrRateLimited is the daily/rolling allowance rejection. The
	// credential cools down until the reset the backend reports.
	freebuffErrRateLimited = "rate_limited"
	// freebuffErrCountryBlocked is the egress rejection: the backend saw a VPN,
	// hosting or otherwise anonymous IP and refused the request.
	freebuffErrCountryBlocked = "country_blocked"
	// freebuffErrModelLocked is reported as HTTP 409 when the account already holds
	// an active free session for a different model. The provider never releases a
	// running session to take the lock over: the request is refused locally while
	// the hour runs.
	freebuffErrModelLocked = "model_locked"
	// freebuffErrSessionModelMismatch is reported as HTTP 409 when the chat call
	// names a model the admitted session is not bound to.
	freebuffErrSessionModelMismatch = "session_model_mismatch"
	// freebuffErrIPCap is the per-egress rejection: the backend counts active users
	// behind one IP and refuses every credential once that count reaches the limit.
	// It is a property of the egress, not of the credential, so it is handled with a
	// provider wide pause instead of a per credential cooldown.
	freebuffErrIPCap = "ip_capped"
	// freebuffErrUpdateRequired is the HTTP 410 the backend answers when it refuses
	// the call as coming from an out of date client. The message is misleading (the
	// released client is already the newest), so the credential is only cooled down
	// instead of being disabled.
	freebuffErrUpdateRequired = "freebuff_update_required"
	// freebuffErrUnauthorized is the HTTP 401 the backend answers when the auth token
	// itself was rejected, which is the one rejection that means the stored
	// credential is really gone.
	freebuffErrUnauthorized = "unauthorized"
	// freebuffSessionStatusActive is the status an admitted free session reports.
	freebuffSessionStatusActive = "active"
)

// freebuffReleaseReason* label why a free session was released. They are part of
// the operator-facing session lifecycle logs.
const (
	freebuffReleaseReasonExpired       = "expired"
	freebuffReleaseReasonSuperseded    = "superseded"
	freebuffReleaseReasonRefreshFailed = "refresh-failed"
)

// freebuffInvalidSessionCodes are treated as a missing/expired session.
var freebuffInvalidSessionCodes = map[string]struct{}{
	"session_expired":   {},
	"session_not_found": {},
	"session_missing":   {},
	"session_invalid":   {},
}

// FreebuffExecutor reverse-proxies the Freebuff free tier. It establishes a
// per-auth, per-model free session, opens an agent run for every model call and
// decorates the OpenAI chat-completions payload the way the official client does.
//
// The provider is deliberately unaggressive: the backend bans credentials that
// churn sessions, burst, switch models mid-hour or look like a bare API caller, so
// a guard (pace, circuit breaker, stable identity) and a telemetry reporter (the
// CLI's own background calls) shape everything that leaves this executor.
type FreebuffExecutor struct {
	cfg       *config.Config
	sessions  *freebuffSessionCache
	guard     *freebuffGuard
	telemetry *freebuffTelemetryRegistry

	guardOnce     sync.Once
	telemetryOnce sync.Once
}

// NewFreebuffExecutor creates a new Freebuff executor.
func NewFreebuffExecutor(cfg *config.Config) *FreebuffExecutor {
	return &FreebuffExecutor{cfg: cfg, sessions: newFreebuffSessionCache()}
}

// freebuffGuard returns the provider's guard, creating it on first use. Creation
// only reads configuration and the state file: no upstream call happens here.
func (e *FreebuffExecutor) freebuffGuard() *freebuffGuard {
	e.guardOnce.Do(func() {
		e.guard = newFreebuffGuard(e)
	})
	return e.guard
}

// freebuffTelemetry returns the telemetry registry, creating it on first use.
func (e *FreebuffExecutor) freebuffTelemetry() *freebuffTelemetryRegistry {
	e.telemetryOnce.Do(func() {
		e.telemetry = newFreebuffTelemetryRegistry()
	})
	return e.telemetry
}

// Identifier returns the executor identifier.
func (e *FreebuffExecutor) Identifier() string { return freebuffauth.ProviderKey }

// RequestToFormat reports the upstream request format. The backend speaks OpenAI
// chat completions, so every source protocol is translated to OpenAI first.
func (e *FreebuffExecutor) RequestToFormat(_ cliproxyexecutor.Request, _ cliproxyexecutor.Options) sdktranslator.Format {
	return sdktranslator.FormatOpenAI
}

// PrepareRequest injects Freebuff credentials into the outgoing HTTP request.
func (e *FreebuffExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	creds, err := freebuffauth.Parse(freebuffAuthMetadata(auth), freebuffAuthAttributes(auth))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+creds.AuthToken)
	req.Header.Set("x-freebuff-acting-user-id", creds.UserID)
	util.ApplyCustomHeadersFromAttrs(req, freebuffAuthAttributes(auth))
	return nil
}

// HttpRequest injects Freebuff credentials into the request and executes it.
func (e *FreebuffExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("freebuff executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	creds, err := e.resolveCredentials(auth)
	if err != nil {
		return nil, err
	}
	httpClient := e.newUpstreamHTTPClient(ctx, creds)
	return httpClient.Do(httpReq)
}

// newUpstreamHTTPClient builds the client used for every Freebuff upstream call.
//
// The backend rejects anonymous/VPN/hosting egress with
// `403 {"status":"country_blocked","countryBlockReason":"anonymous_network",...}`
// and pays a direct connection a larger daily allowance than a proxied one ("On
// a VPN or proxy: 20 Freebucks a day, not 25"). So the provider egresses directly
// by default. Two opt-ins exist, both resolved by resolveEgress: a credential
// that sets proxy_url, and freebuff.use-global-proxy, which follows the global
// "proxy-url".
func (e *FreebuffExecutor) newUpstreamHTTPClient(ctx context.Context, creds freebuffauth.Credentials) *http.Client {
	proxyURL, mode := e.resolveEgress(creds)
	log.WithFields(log.Fields{
		"provider":  freebuffauth.ProviderKey,
		"egress":    mode,
		"proxy_set": proxyURL != freebuffDirectEgress,
	}).Debug("freebuff executor: upstream egress selected")
	return helps.NewProxyAwareHTTPClient(ctx, e.cfg, &cliproxyauth.Auth{ProxyURL: proxyURL}, 0)
}

// resolveEgress decides how one Freebuff upstream call leaves the host. It
// returns the proxy URL to hand to the shared helper plus a label for the log,
// so the selected route is visible without inferring it from configuration.
//
// Priority:
//  1. the credential's own proxy_url ("direct" included, as an escape hatch)
//  2. freebuff.use-global-proxy -> the global "proxy-url"
//  3. direct egress
//
// Case 2 with no global proxy configured falls back to direct rather than to the
// helper's context transport: the flag says "use the global proxy", and when
// there is none, connecting directly is what the operator means.
func (e *FreebuffExecutor) resolveEgress(creds freebuffauth.Credentials) (string, string) {
	if credentialProxy := strings.TrimSpace(creds.ProxyURL); credentialProxy != "" {
		if credentialProxy == freebuffDirectEgress {
			return credentialProxy, "direct"
		}
		return credentialProxy, "credential-proxy"
	}
	if e.cfg != nil && e.cfg.Freebuff.UseGlobalProxy {
		if globalProxy := strings.TrimSpace(e.cfg.ProxyURL); globalProxy != "" {
			return globalProxy, "global-proxy"
		}
	}
	return freebuffDirectEgress, "direct"
}

// Execute performs a non-streaming chat completion request. The upstream call is
// always streamed (the free tier requires it) and the SSE body is aggregated into
// a single chat completion before it is translated back to the client format.
func (e *FreebuffExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	prepared, err := e.prepare(ctx, auth, req, opts)
	if err != nil {
		return resp, err
	}
	defer prepared.reporter.TrackFailure(ctx, &err)

	httpClient := e.newUpstreamHTTPClient(ctx, prepared.creds)
	httpClient = prepared.reporter.TrackHTTPClient(httpClient)

	call, err := e.runChat(ctx, httpClient, auth, prepared)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	headers := freebuffClientResponseHeaders(call.response.Header)

	streamBody, errRead := io.ReadAll(call.response.Body)
	if errClose := call.response.Body.Close(); errClose != nil {
		log.Errorf("freebuff executor: close response body error: %v", errClose)
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, streamBody)
	if errRead != nil {
		call.finish(freebuffRunStatusError)
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		return resp, errRead
	}

	aggregated, errAggregate := aggregateFreebuffSSE(streamBody)
	if errAggregate != nil {
		call.finish(freebuffRunStatusError)
		helps.RecordAPIResponseError(ctx, e.cfg, errAggregate)
		return resp, errAggregate
	}
	// The completion id the aggregated body carries is reported back to the run as
	// the step's messageId, exactly like the CLI reports its own.
	call.noteCompletionID(gjson.GetBytes(aggregated, "id").String())
	call.finish(freebuffRunStatusCompleted)

	prepared.reporter.Publish(ctx, helps.ParseOpenAIUsage(aggregated))
	prepared.reporter.EnsurePublished(ctx)

	var param any
	out := sdktranslator.TranslateNonStream(ctx, prepared.to, prepared.responseFormat, req.Model, opts.OriginalRequest, prepared.body, aggregated, &param)
	if prepared.responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	return cliproxyexecutor.Response{Payload: out, Headers: headers}, nil
}

// ExecuteStream performs a streaming chat completion request. The upstream SSE
// stream is translated to the client format and passed through chunk by chunk.
func (e *FreebuffExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	prepared, err := e.prepare(ctx, auth, req, opts)
	if err != nil {
		return nil, err
	}
	defer prepared.reporter.TrackFailure(ctx, &err)

	httpClient := e.newUpstreamHTTPClient(ctx, prepared.creds)
	httpClient = prepared.reporter.TrackHTTPClient(httpClient)

	call, err := e.runChat(ctx, httpClient, auth, prepared)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	headers := call.response.Header.Clone()

	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		defer func() {
			if errClose := call.response.Body.Close(); errClose != nil {
				log.Errorf("freebuff executor: close response body error: %v", errClose)
			}
		}()
		runStatus := freebuffRunStatusCompleted
		var streamUsage helps.StreamUsageBuffer
		defer func() {
			streamUsage.Publish(ctx, prepared.reporter)
			prepared.reporter.EnsurePublished(ctx)
			// FINISH must be recorded for every model call, including failed and
			// client-aborted streams, so it uses a detached context.
			call.finish(runStatus)
		}()

		scanner := bufio.NewScanner(call.response.Body)
		scanner.Buffer(nil, 1_048_576) // 1MB
		claudeInputTokens := helps.NewClaudeInputTokenState(prepared.from, prepared.to, prepared.responseFormat, prepared.originalPayload)
		var param any
		publish := func(chunks [][]byte) bool {
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
				case <-ctx.Done():
					runStatus = freebuffRunStatusError
					return false
				}
			}
			return true
		}

		for scanner.Scan() {
			line := scanner.Bytes()
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			streamUsage.ObserveOpenAIStream(line)
			// The first chunk carries the completion id, which the run reports back as
			// the step's messageId.
			call.noteCompletionID(freebuffStreamChunkID(line))
			if streamErr, isError := freebuffSSELineError(line); isError {
				runStatus = freebuffRunStatusError
				helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				prepared.reporter.PublishFailure(ctx, streamErr)
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: streamErr}:
				case <-ctx.Done():
				}
				return
			}
			chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, prepared.to, prepared.responseFormat, req.Model, opts.OriginalRequest, prepared.body, bytes.Clone(line), &param, claudeInputTokens)
			if !publish(chunks) {
				return
			}
		}
		doneChunks := helps.TranslateStreamWithClaudeInputTokens(ctx, prepared.to, prepared.responseFormat, req.Model, opts.OriginalRequest, prepared.body, []byte("[DONE]"), &param, claudeInputTokens)
		if !publish(doneChunks) {
			return
		}
		if errScan := scanner.Err(); errScan != nil {
			runStatus = freebuffRunStatusError
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
			prepared.reporter.PublishFailure(ctx, errScan)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
			case <-ctx.Done():
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}

// CountTokens estimates the token count locally, mirroring the other
// OpenAI-compatible executors. No upstream call is made, so no free session or
// agent run is required.
func (e *FreebuffExecutor) CountTokens(ctx context.Context, _ *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("openai")
	translated := helps.TranslateRequestWithCodexMultiAgentV2(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, false)
	translated, err := helps.ApplyRequestThinking(translated, req, opts, from.String(), to.String(), e.Identifier())
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	enc, err := helps.TokenizerForModel(baseModel)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("freebuff executor: tokenizer init failed: %w", err)
	}
	count, err := helps.CountOpenAIChatTokens(enc, translated)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("freebuff executor: token counting failed: %w", err)
	}
	usageJSON := helps.BuildOpenAIUsageJSON(count)
	translatedUsage := sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, usageJSON)
	return cliproxyexecutor.Response{Payload: translatedUsage}, nil
}

// Refresh is a no-op: Freebuff credentials are static auth tokens that the
// backend does not rotate, so there is nothing to exchange.
func (e *FreebuffExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if auth == nil {
		return nil, fmt.Errorf("freebuff executor: auth is nil")
	}
	return auth, nil
}

// freebuffPreparedRequest carries the translated payload and the values needed to
// translate the response back to the client protocol.
type freebuffPreparedRequest struct {
	creds           freebuffauth.Credentials
	session         freebuffSessionScope
	target          freebuffModelTarget
	body            []byte
	from            sdktranslator.Format
	to              sdktranslator.Format
	responseFormat  sdktranslator.Format
	originalPayload []byte
	reporter        *helps.UsageReporter
}

func (e *FreebuffExecutor) prepare(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*freebuffPreparedRequest, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	creds, err := e.resolveCredentials(auth)
	if err != nil {
		return nil, err
	}
	target := resolveFreebuffModelTarget(req.Model)
	if !target.Known {
		log.WithFields(log.Fields{
			"provider": freebuffauth.ProviderKey,
			"model":    req.Model,
			"agent_id": target.AgentID,
		}).Warn("freebuff executor: unknown model, forwarding with the default free agent")
	}

	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := bytes.Clone(originalPayloadSource)
	// The upstream call is always streamed, so the request translators must build
	// a streaming payload in both modes.
	originalTranslated := helps.TranslateRequestWithCodexMultiAgentV2(ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, true)
	body := helps.TranslateRequestWithCodexMultiAgentV2(ctx, opts.Headers, e.cfg, from, to, baseModel, bytes.Clone(req.Payload), true)

	body, err = helps.ApplyRequestThinking(body, req, opts, from.String(), to.String(), e.Identifier())
	if err != nil {
		return nil, err
	}
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	body = helps.ApplyPayloadConfigWithRequest(e.cfg, baseModel, to.String(), from.String(), "", body, originalTranslated, requestedModel, requestPath, opts.Headers)

	body, err = sjson.SetBytes(body, "model", target.Model)
	if err != nil {
		return nil, fmt.Errorf("freebuff executor: failed to set model in payload: %w", err)
	}
	if body, err = sjson.SetBytes(body, "stream", true); err != nil {
		return nil, fmt.Errorf("freebuff executor: failed to enable upstream streaming: %w", err)
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	reporter.SetTranslatedReasoningEffort(body, to.String())

	return &freebuffPreparedRequest{
		creds:           creds,
		session:         newFreebuffSessionScope(auth, creds.AuthToken, target.Model),
		target:          target,
		body:            body,
		from:            from,
		to:              to,
		responseFormat:  cliproxyexecutor.ResponseFormatOrSource(opts),
		originalPayload: originalPayload,
		reporter:        reporter,
	}, nil
}

// resolveCredentials reads the Freebuff credential tuple from an auth record.
func (e *FreebuffExecutor) resolveCredentials(auth *cliproxyauth.Auth) (freebuffauth.Credentials, error) {
	creds, err := freebuffauth.Parse(freebuffAuthMetadata(auth), freebuffAuthAttributes(auth))
	if err != nil {
		return freebuffauth.Credentials{}, err
	}
	creds.BaseURL = e.resolveBaseURL(creds.BaseURL)
	return creds, nil
}

// resolveBaseURL picks the backend base URL. A per-credential override wins over
// the optional `freebuff.base-url` config value, which wins over the default.
func (e *FreebuffExecutor) resolveBaseURL(credentialBaseURL string) string {
	if base := strings.TrimSpace(credentialBaseURL); base != "" {
		return strings.TrimRight(base, "/")
	}
	if e != nil && e.cfg != nil {
		if base := strings.TrimSpace(e.cfg.Freebuff.BaseURL); base != "" {
			return strings.TrimRight(base, "/")
		}
	}
	return freebuffauth.DefaultBaseURL
}

// freebuffTransport performs the Freebuff control-plane and data-plane calls.
type freebuffTransport struct {
	executor *FreebuffExecutor
	http     *http.Client
	creds    freebuffauth.Credentials
	// authKey groups everything that belongs to one credential: the session cache,
	// the guard counters, the persisted state and the single-flight lock.
	authKey string
	// authPath is the credential's auth file path (attribute "path"). It is set
	// by runChat so an upstream ban can write the permanent disable straight into
	// the file the pool watches. Transports built for flows without an auth file
	// (the telemetry heartbeat) leave it empty and simply skip that write.
	authPath string
}

// guard returns the provider guard.
func (t *freebuffTransport) guard() *freebuffGuard {
	if t == nil || t.executor == nil {
		return nil
	}
	return t.executor.freebuffGuard()
}

// allowUpstream takes the credential's single-flight lock and applies the random
// inter-request delay, so two upstream calls of one credential never burst.
func (t *freebuffTransport) allowUpstream(ctx context.Context) (func(), error) {
	return t.guard().beginUpstream(ctx, t.authKey)
}

// state returns the persisted state of this credential.
func (t *freebuffTransport) state() freebuffCredentialState {
	return t.guard().state(t.authKey)
}

// freebuffModelTarget is the upstream model id plus the free agent that serves it.
type freebuffModelTarget struct {
	Model   string
	AgentID string
	Known   bool
}

// resolveFreebuffModelTarget strips the framework's thinking suffix and the
// optional "freebuff-" alias prefix before mapping the model to its agent id.
func resolveFreebuffModelTarget(requested string) freebuffModelTarget {
	name := strings.TrimSpace(thinking.ParseSuffix(requested).ModelName)
	if name == "" {
		name = strings.TrimSpace(requested)
	}
	if len(name) > len(freebuffModelAliasPrefix) && strings.HasPrefix(strings.ToLower(name), freebuffModelAliasPrefix) {
		name = strings.TrimSpace(name[len(freebuffModelAliasPrefix):])
	}
	// Claude Code style long-context marker.
	if strings.HasSuffix(strings.ToLower(name), "[1m]") {
		name = strings.TrimSpace(name[:len(name)-len("[1m]")])
	}
	if agentID, ok := freebuffauth.AgentIDForModelID(name); ok {
		return freebuffModelTarget{Model: name, AgentID: agentID, Known: true}
	}
	return freebuffModelTarget{Model: name, AgentID: freebuffauth.FallbackAgentID}
}

// freebuffSessionState is a cached free session. lastHeartbeat carries the
// credential's heartbeat clock into the cache, so a session adopted from the state
// file is judged by the same freshness rule as one this process created.
type freebuffSessionState struct {
	instanceID    string
	clientID      string
	expiresAt     time.Time
	lastHeartbeat time.Time
}

func (s freebuffSessionState) remaining(now time.Time) time.Duration {
	if s.expiresAt.IsZero() {
		return 0
	}
	return s.expiresAt.Sub(now)
}

// freebuffSessionScope identifies the free session a request needs. The auth key
// groups the sessions of one credential, because the backend locks an account to
// a single model at a time and switching models requires releasing its siblings.
type freebuffSessionScope struct {
	authKey string
	model   string
	key     string
}

// newFreebuffSessionScope builds the scope of a model call.
func newFreebuffSessionScope(auth *cliproxyauth.Auth, authToken, upstreamModel string) freebuffSessionScope {
	authKey := freebuffAuthKey(auth, authToken)
	return freebuffSessionScope{
		authKey: authKey,
		model:   upstreamModel,
		key:     freebuffSessionKey(authKey, upstreamModel),
	}
}

// freebuffSessionKey is the session cache key of one credential and model.
func freebuffSessionKey(authKey, upstreamModel string) string {
	return authKey + "\x00" + upstreamModel
}

// freebuffSessionEntry is a cached free session together with the scope it
// belongs to, so siblings of the same auth can be found and released.
type freebuffSessionEntry struct {
	authKey string
	model   string
	key     string
	state   freebuffSessionState
}

func (e freebuffSessionEntry) scope() freebuffSessionScope {
	return freebuffSessionScope{authKey: e.authKey, model: e.model, key: e.key}
}

// freebuffSessionCache caches free sessions per auth, indexed both by
// auth+model (for reuse) and by auth (for sibling releases on a model lock).
type freebuffSessionCache struct {
	mu      sync.Mutex
	entries map[string]freebuffSessionEntry
	byAuth  map[string]map[string]struct{}
}

func newFreebuffSessionCache() *freebuffSessionCache {
	return &freebuffSessionCache{
		entries: make(map[string]freebuffSessionEntry),
		byAuth:  make(map[string]map[string]struct{}),
	}
}

func (c *freebuffSessionCache) get(key string) (freebuffSessionEntry, bool) {
	if c == nil {
		return freebuffSessionEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	return entry, ok
}

// getActive returns a cached session that has not expired yet.
func (c *freebuffSessionCache) getActive(key string, now time.Time) (freebuffSessionEntry, bool) {
	entry, ok := c.get(key)
	if !ok || entry.state.remaining(now) <= 0 {
		return freebuffSessionEntry{}, false
	}
	return entry, true
}

func (c *freebuffSessionCache) put(entry freebuffSessionEntry) {
	if c == nil || entry.key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[entry.key] = entry
	if entry.authKey != "" {
		keys := c.byAuth[entry.authKey]
		if keys == nil {
			keys = make(map[string]struct{})
			c.byAuth[entry.authKey] = keys
		}
		keys[entry.key] = struct{}{}
	}
}

func (c *freebuffSessionCache) drop(key string) (freebuffSessionEntry, bool) {
	if c == nil {
		return freebuffSessionEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dropLocked(key)
}

// dropLocked removes an entry from both indexes. The caller must hold c.mu.
func (c *freebuffSessionCache) dropLocked(key string) (freebuffSessionEntry, bool) {
	entry, ok := c.entries[key]
	if !ok {
		return freebuffSessionEntry{}, false
	}
	delete(c.entries, key)
	if keys := c.byAuth[entry.authKey]; keys != nil {
		delete(keys, key)
		if len(keys) == 0 {
			delete(c.byAuth, entry.authKey)
		}
	}
	return entry, true
}

// takeSiblings removes and returns every cached session of the same auth except
// keepKey. The caller owns the returned entries and must release them.
func (c *freebuffSessionCache) takeSiblings(authKey, keepKey string) []freebuffSessionEntry {
	if c == nil || authKey == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := make([]string, 0, len(c.byAuth[authKey]))
	for key := range c.byAuth[authKey] {
		if key == keepKey {
			continue
		}
		keys = append(keys, key)
	}
	// Deterministic order keeps the release calls and their logs reproducible.
	sort.Strings(keys)
	siblings := make([]freebuffSessionEntry, 0, len(keys))
	for _, key := range keys {
		if entry, ok := c.dropLocked(key); ok {
			siblings = append(siblings, entry)
		}
	}
	return siblings
}

// activeSibling returns the credential's unexpired session for another model, if
// any. Such a session occupies the account's running hour, so a request for a
// different model must be refused locally instead of releasing it.
func (c *freebuffSessionCache) activeSibling(authKey, keepKey string, now time.Time) (freebuffSessionEntry, bool) {
	if c == nil || authKey == "" {
		return freebuffSessionEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := make([]string, 0, len(c.byAuth[authKey]))
	for key := range c.byAuth[authKey] {
		if key == keepKey {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var found freebuffSessionEntry
	for _, key := range keys {
		entry, ok := c.entries[key]
		if !ok || entry.state.remaining(now) <= 0 {
			continue
		}
		// The entry with the latest expiry owns the account hour the longest.
		if found.key == "" || entry.state.expiresAt.After(found.state.expiresAt) {
			found = entry
		}
	}
	return found, found.key != ""
}

// freebuffSessionPayload is the JSON shape returned by the session endpoints.
type freebuffSessionPayload struct {
	Status      string `json:"status"`
	InstanceID  string `json:"instanceId"`
	Model       string `json:"model"`
	AdmittedAt  string `json:"admittedAt"`
	ExpiresAt   string `json:"expiresAt"`
	RemainingMS int64  `json:"remainingMs"`
}

func parseFreebuffSession(body []byte, now time.Time) (freebuffSessionState, error) {
	var payload freebuffSessionPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return freebuffSessionState{}, fmt.Errorf("freebuff executor: decode session response: %w", err)
	}
	instanceID := strings.TrimSpace(payload.InstanceID)
	if instanceID == "" {
		return freebuffSessionState{}, fmt.Errorf("freebuff executor: session response is missing instanceId")
	}
	if status := strings.TrimSpace(payload.Status); status != "" && !strings.EqualFold(status, freebuffSessionStatusActive) {
		return freebuffSessionState{}, fmt.Errorf("freebuff executor: session is not active (status %q)", status)
	}
	expiresAt := time.Time{}
	switch {
	case strings.TrimSpace(payload.ExpiresAt) != "":
		if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(payload.ExpiresAt)); err == nil {
			expiresAt = parsed
		}
	case payload.RemainingMS > 0:
		expiresAt = now.Add(time.Duration(payload.RemainingMS) * time.Millisecond)
	}
	if expiresAt.IsZero() {
		expiresAt = now.Add(freebuffSessionFallbackTTL)
	}
	return freebuffSessionState{instanceID: instanceID, expiresAt: expiresAt}, nil
}

// freebuffSessionRequest describes what ensureSession should do for a call.
type freebuffSessionRequest struct {
	// releaseReason labels the release of a dropped cached session in the logs.
	releaseReason string
	// forceFresh retires the cached instance before a replacement is created.
	forceFresh bool
	// skipAdoption suppresses the discovery probe. Callers set it when the account
	// state was just probed (for example by a model-lock recovery), so the retry
	// does not pay for a second round trip.
	skipAdoption bool
}

// ensureSession returns a usable free session for the given scope, adopting,
// refreshing or creating one as needed.
//
// The credential's session hour is protected: while an admitted session is still
// running, a request for a different model is refused locally instead of releasing
// the session. Only sessions the backend itself reports as superseded or invalid
// are cleaned up.
func (t *freebuffTransport) ensureSession(ctx context.Context, scope freebuffSessionScope, request freebuffSessionRequest) (freebuffSessionState, error) {
	cache := t.executor.sessions
	now := time.Now()

	if !request.forceFresh {
		if blocked, errSwitch := t.refuseModelSwitch(scope, now); blocked {
			return freebuffSessionState{}, errSwitch
		}
	}

	if request.forceFresh {
		// The cached instance was rejected as superseded or as unusable for the free
		// CLI flow, so it is retired before a replacement is created.
		if stale, ok := cache.drop(scope.key); ok {
			t.releaseSession(ctx, scope, stale.state, request.releaseReason)
		}
	} else if entry, ok := cache.getActive(scope.key, now); ok {
		settled, refreshed, errSettle := t.settleSession(ctx, scope, entry.state, now)
		if errSettle != nil {
			return freebuffSessionState{}, errSettle
		}
		if settled.instanceID != "" {
			if refreshed {
				t.noteSessionActive(scope, settled)
				t.logSessionRefreshed(scope, settled, time.Now())
			} else {
				t.noteSessionActive(scope, settled)
				t.logSessionReused(scope, settled, now)
			}
			return settled, nil
		}
		// The session could not be carried over, so the cached instance is retired
		// before a replacement is created.
		cache.drop(scope.key)
		t.releaseSession(ctx, scope, entry.state, freebuffReleaseReasonRefreshFailed)
	}

	// A session may already exist for this credential even though the cache is
	// empty: the official CLI created one, another process holds it, or this process
	// restarted. The persisted bookkeeping is consulted first (no upstream call at
	// all), then the account is asked which session is active.
	if restored, ok := t.adoptPersistedSession(scope); ok {
		// An adopted session runs through the same heartbeat rule as a cached one,
		// because the touch that keeps it alive is due whether the session was
		// restored from the state file or found in the cache.
		settled, refreshed, errSettle := t.settleSession(ctx, scope, restored, now)
		if errSettle != nil {
			return freebuffSessionState{}, errSettle
		}
		if settled.instanceID != "" {
			if refreshed {
				t.logSessionRefreshed(scope, settled, time.Now())
			} else {
				t.logSessionAdopted(scope, settled, time.Now())
			}
			t.noteSessionActive(scope, settled)
			return settled, nil
		}
	}
	if !request.skipAdoption {
		discovered, ok, errRefuse := t.discoverSessionForAdoption(ctx, scope)
		if errRefuse != nil {
			return freebuffSessionState{}, errRefuse
		}
		if ok {
			cache.put(freebuffSessionEntry{authKey: scope.authKey, model: scope.model, key: scope.key, state: discovered})
			t.logSessionAdopted(scope, discovered, time.Now())
			t.noteSessionActive(scope, discovered)
			t.noteHeartbeat(scope, discovered, time.Now())
			return discovered, nil
		}
	}

	created, err := t.createSession(ctx, scope.model)
	if err != nil {
		return freebuffSessionState{}, err
	}
	cache.put(freebuffSessionEntry{authKey: scope.authKey, model: scope.model, key: scope.key, state: created})
	t.logSessionCreated(scope, created)
	t.noteSessionActive(scope, created)
	// The session POST is the first touch of the session, so the heartbeat clock
	// starts here.
	t.noteHeartbeat(scope, created, time.Now())
	return created, nil
}

// settleSession decides what happens to a live session a caller wants to use: it
// is reused as-is, touched with the compact-session heartbeat when that touch is
// due, or given up on when it cannot be kept.
//
// The two "empty instance id" cases are deliberate. An expired session is already
// gone on the backend, so it is never released upstream, while a live session whose
// heartbeat failed is retired so the caller can create a replacement.
func (t *freebuffTransport) settleSession(ctx context.Context, scope freebuffSessionScope, state freebuffSessionState, now time.Time) (freebuffSessionState, bool, error) {
	if state.remaining(now) <= 0 {
		return freebuffSessionState{}, false, nil
	}
	if !t.heartbeatDue(state, now) {
		return state, false, nil
	}
	// The session is either close to its expiry or its heartbeat is overdue: the CLI
	// touches the session regularly, and that touch is also what keeps it alive, so
	// it is sent before the model call.
	refreshed, errRefresh := t.refreshSession(ctx, state)
	if errRefresh != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff executor: session refresh failed, creating a fresh session: %v", errRefresh)
		return freebuffSessionState{}, false, nil
	}
	if refreshed.remaining(time.Now()) <= freebuffSessionRefreshLead {
		return freebuffSessionState{}, false, nil
	}
	t.executor.sessions.put(freebuffSessionEntry{authKey: scope.authKey, model: scope.model, key: scope.key, state: refreshed})
	t.noteHeartbeat(scope, refreshed, time.Now())
	return refreshed, true, nil
}

// refuseModelSwitch reports whether the credential's session hour forbids the
// requested model. The backend admits one model per account per hour, so a switch
// is only legal once the running session expired, and the caller is told exactly
// how long that takes. Nothing is sent upstream.
func (t *freebuffTransport) refuseModelSwitch(scope freebuffSessionScope, now time.Time) (bool, error) {
	entry, ok := t.executor.sessions.activeSibling(scope.authKey, scope.key, now)
	if !ok {
		return false, nil
	}
	remaining := entry.state.remaining(now)
	log.WithFields(log.Fields{
		"provider":  freebuffauth.ProviderKey,
		"guard":     freebuffGuardModel,
		"model":     scope.model,
		"current":   entry.model,
		"instance":  entry.state.instanceID,
		"remaining": remaining.Round(time.Second).String(),
		"until":     entry.state.expiresAt.UTC().Format(time.RFC3339),
	}).Warn("freebuff guard: refusing a model switch while the session hour is running")
	retryAfter := remaining
	return true, statusErr{
		code: http.StatusTooManyRequests,
		msg: fmt.Sprintf(
			"freebuff model switch refused: this credential's session for %s is active until %s (%s remaining); model switching is allowed only after the session hour elapses",
			entry.model, entry.state.expiresAt.UTC().Format(time.RFC3339), remaining.Round(time.Second)),
		retryAfter: &retryAfter,
	}
}

// heartbeatDue reports whether the cached session needs a heartbeat or a refresh.
// The heartbeat clock travels with the session state, so a session restored from
// the state file after a restart is judged by the touch it recorded rather than by
// the moment this process happened to start.
func (t *freebuffTransport) heartbeatDue(state freebuffSessionState, now time.Time) bool {
	if state.remaining(now) <= freebuffSessionRefreshLead {
		return true
	}
	interval := t.executor.cfg.FreebuffSettings().HeartbeatInterval
	if interval <= 0 {
		return false
	}
	if state.lastHeartbeat.IsZero() {
		return true
	}
	return !now.Before(state.lastHeartbeat.Add(interval))
}

// noteSessionActive records the credential's current session in the persisted
// state, so a restart resumes it, and starts the telemetry reporter, which is only
// ever started once a session exists.
func (t *freebuffTransport) noteSessionActive(scope freebuffSessionScope, state freebuffSessionState) {
	guard := t.guard()
	guard.noteSession(t.authKey, state.instanceID, scope.model, state.expiresAt, 0)
	t.noteFingerprint()
	if t.executor != nil {
		t.executor.freebuffTelemetry().ensure(t.executor, t.authKey, t.creds, guard)
	}
}

// noteHeartbeat records the moment the session was last touched.
func (t *freebuffTransport) noteHeartbeat(scope freebuffSessionScope, state freebuffSessionState, now time.Time) {
	t.guard().noteHeartbeat(t.authKey, state.instanceID, now)
	if entry, ok := t.executor.sessions.get(scope.key); ok {
		entry.state.lastHeartbeat = now
		t.executor.sessions.put(entry)
	}
}

// noteFingerprint persists the credential's device fingerprint with the rest of
// the stable client identity.
func (t *freebuffTransport) noteFingerprint() {
	t.guard().noteFingerprint(t.authKey, t.creds)
}

// adoptPersistedSession restores the credential's session from the state file
// after a restart, which avoids paying for a second hourly session.
func (t *freebuffTransport) adoptPersistedSession(scope freebuffSessionScope) (freebuffSessionState, bool) {
	book, ok := t.guard().adoptedSession(t.authKey, scope.model)
	if !ok {
		return freebuffSessionState{}, false
	}
	expiresAt := freebuffStateTime(book.ExpiresAt)
	state := freebuffSessionState{
		instanceID:    book.InstanceID,
		clientID:      t.guard().clientID(t.authKey),
		expiresAt:     expiresAt,
		lastHeartbeat: freebuffStateTime(book.LastHeartbeat),
	}
	log.WithFields(log.Fields{
		"provider":    freebuffauth.ProviderKey,
		"model":       scope.model,
		"instance_id": state.instanceID,
		"remaining":   state.remaining(time.Now()).Round(time.Second).String(),
	}).Debug("freebuff session restored from the state file")
	return state, true
}

// logSessionCreated reports a newly admitted free session. One created line per
// model is the operator's evidence that the hourly charge was not duplicated.
func (t *freebuffTransport) logSessionCreated(scope freebuffSessionScope, state freebuffSessionState) {
	log.WithFields(log.Fields{
		"provider":    freebuffauth.ProviderKey,
		"model":       scope.model,
		"instance_id": state.instanceID,
		"expires_at":  state.expiresAt.UTC().Format(time.RFC3339),
	}).Debug("freebuff session created")
}

// logSessionReused reports a cached free session that was reused as-is.
func (t *freebuffTransport) logSessionReused(scope freebuffSessionScope, state freebuffSessionState, now time.Time) {
	log.WithFields(log.Fields{
		"provider":    freebuffauth.ProviderKey,
		"model":       scope.model,
		"instance_id": state.instanceID,
		"remaining":   state.remaining(now).Round(time.Second).String(),
	}).Debug("freebuff session reused")
}

// logSessionRefreshed reports a cached free session extended through the compact
// session endpoint.
func (t *freebuffTransport) logSessionRefreshed(scope freebuffSessionScope, state freebuffSessionState, now time.Time) {
	log.WithFields(log.Fields{
		"provider":    freebuffauth.ProviderKey,
		"model":       scope.model,
		"instance_id": state.instanceID,
		"remaining":   state.remaining(now).Round(time.Second).String(),
	}).Debug("freebuff session refreshed")
}

// logSessionAdopted reports a session that already existed on the backend and was
// adopted instead of paying for a new one.
func (t *freebuffTransport) logSessionAdopted(scope freebuffSessionScope, state freebuffSessionState, now time.Time) {
	log.WithFields(log.Fields{
		"provider":    freebuffauth.ProviderKey,
		"model":       scope.model,
		"instance_id": state.instanceID,
		"remaining":   state.remaining(now).Round(time.Second).String(),
	}).Debug("freebuff session adopted")
}

// logSessionDiscovered reports the account's current session, including the
// instance the cache did not know about.
func (t *freebuffTransport) logSessionDiscovered(discovered freebuffDiscoveredSession) {
	log.WithFields(log.Fields{
		"provider":    freebuffauth.ProviderKey,
		"model":       discovered.model,
		"instance_id": discovered.state.instanceID,
		"remaining":   discovered.state.remaining(time.Now()).Round(time.Second).String(),
	}).Debug("freebuff session discovered")
}

func (t *freebuffTransport) createSession(ctx context.Context, upstreamModel string) (freebuffSessionState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.creds.BaseURL+freebuffSessionPath, nil)
	if err != nil {
		return freebuffSessionState{}, err
	}
	req.Header.Set("Authorization", "Bearer "+t.creds.AuthToken)
	req.Header.Set("x-freebuff-model", upstreamModel)

	body, status, err := t.do(req)
	if err != nil {
		return freebuffSessionState{}, err
	}
	if status < 200 || status >= 300 {
		return freebuffSessionState{}, statusErr{code: status, msg: string(body)}
	}
	state, err := parseFreebuffSession(body, time.Now())
	if err != nil {
		return freebuffSessionState{}, err
	}
	state.clientID = t.guard().clientID(t.authKey)
	return state, nil
}

// freebuffDiscoveredSession is the account's current free session as reported by
// the bare session GET.
type freebuffDiscoveredSession struct {
	state freebuffSessionState
	model string
}

// discoverSession asks the account which free session is currently active. The
// request carries no instance id, which is what makes the backend report the
// account's current session rather than one instance.
func (t *freebuffTransport) discoverSession(ctx context.Context) (freebuffDiscoveredSession, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.creds.BaseURL+freebuffSessionPath, nil)
	if err != nil {
		return freebuffDiscoveredSession{}, false, err
	}
	req.Header.Set("Authorization", "Bearer "+t.creds.AuthToken)
	req.Header.Set("x-freebuff-compact-session", "1")
	// Deliberately no x-freebuff-instance-id: the bare GET reports the account's
	// current active session, while an unknown instance id reports "superseded".

	body, status, err := t.do(req)
	if err != nil {
		return freebuffDiscoveredSession{}, false, err
	}
	if status < 200 || status >= 300 {
		return freebuffDiscoveredSession{}, false, statusErr{code: status, msg: string(body)}
	}

	var payload freebuffSessionPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return freebuffDiscoveredSession{}, false, fmt.Errorf("freebuff executor: decode session discovery response: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(payload.Status), freebuffSessionStatusActive) {
		return freebuffDiscoveredSession{}, false, nil
	}
	instanceID := strings.TrimSpace(payload.InstanceID)
	if instanceID == "" {
		return freebuffDiscoveredSession{}, false, nil
	}
	state, err := parseFreebuffSession(body, time.Now())
	if err != nil {
		return freebuffDiscoveredSession{}, false, err
	}
	return freebuffDiscoveredSession{state: state, model: strings.TrimSpace(payload.Model)}, true, nil
}

// discoverSessionForAdoption returns the account's current session when it already
// serves the requested model. A session for another model is not adopted and not
// released either: it is a running session hour, so the request is refused locally.
// Discovery failures are logged and treated as "nothing to adopt", so the caller
// falls back to creating a session.
func (t *freebuffTransport) discoverSessionForAdoption(ctx context.Context, scope freebuffSessionScope) (freebuffSessionState, bool, error) {
	discovered, ok, err := t.discoverSession(ctx)
	if err != nil {
		log.WithFields(log.Fields{
			"provider": freebuffauth.ProviderKey,
			"model":    scope.model,
		}).Debugf("freebuff executor: session discovery failed, creating a new session: %v", err)
		return freebuffSessionState{}, false, nil
	}
	if !ok {
		return freebuffSessionState{}, false, nil
	}
	t.logSessionDiscovered(discovered)
	if !freebuffSameModel(discovered.model, scope.model) {
		now := time.Now()
		remaining := discovered.state.remaining(now)
		log.WithFields(log.Fields{
			"provider":  freebuffauth.ProviderKey,
			"guard":     freebuffGuardModel,
			"model":     scope.model,
			"current":   discovered.model,
			"instance":  discovered.state.instanceID,
			"remaining": remaining.Round(time.Second).String(),
			"until":     discovered.state.expiresAt.UTC().Format(time.RFC3339),
		}).Warn("freebuff guard: refusing a model switch while the account's session hour is running")
		retryAfter := remaining
		return freebuffSessionState{}, false, statusErr{
			code: http.StatusTooManyRequests,
			msg: fmt.Sprintf(
				"freebuff model switch refused: the account's session for %s (instance %s) is active until %s (%s remaining); model switching is allowed only after the session hour elapses",
				firstNonEmptyFreebuff(discovered.model, "another model"), discovered.state.instanceID,
				discovered.state.expiresAt.UTC().Format(time.RFC3339), remaining.Round(time.Second)),
			retryAfter: &retryAfter,
		}
	}
	state := discovered.state
	state.clientID = t.guard().clientID(t.authKey)
	return state, true, nil
}

// freebuffModelEquivalents folds the upstream ids the backend serves as one model
// onto the id it reports back. The backend answers a discovery for
// "deepseek/deepseek-v4.1-flash" with "deepseek/deepseek-v4-flash" and accepts
// either id on the chat call, so comparing the raw strings refuses an account that
// is not actually switching models.
var freebuffModelEquivalents = map[string]string{
	"deepseek/deepseek-v4.1-flash":      "deepseek/deepseek-v4-flash",
	"deepseek/deepseek-v4.1-flash-fast": "deepseek/deepseek-v4-flash-fast",
}

// freebuffCanonicalModel folds an upstream model id onto the id the backend uses
// when it reports a session back.
func freebuffCanonicalModel(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	if canonical, ok := freebuffModelEquivalents[name]; ok {
		return canonical
	}
	return name
}

// freebuffSameModel compares a discovered model with the requested upstream model.
func freebuffSameModel(discovered, requested string) bool {
	discovered = freebuffCanonicalModel(discovered)
	return discovered != "" && discovered == freebuffCanonicalModel(requested)
}

func (t *freebuffTransport) refreshSession(ctx context.Context, cached freebuffSessionState) (freebuffSessionState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.creds.BaseURL+freebuffSessionPath, nil)
	if err != nil {
		return freebuffSessionState{}, err
	}
	req.Header.Set("Authorization", "Bearer "+t.creds.AuthToken)
	req.Header.Set("x-freebuff-instance-id", cached.instanceID)
	req.Header.Set("x-freebuff-compact-session", "1")
	// The CLI sends its Bun identity on the session endpoints, so this control call
	// carries it too rather than Go's transport default.
	req.Header.Set("User-Agent", freebuffTelemetryUserAgent)

	body, status, err := t.do(req)
	if err != nil {
		return freebuffSessionState{}, err
	}
	if status < 200 || status >= 300 {
		return freebuffSessionState{}, statusErr{code: status, msg: string(body)}
	}
	state, err := parseFreebuffSession(body, time.Now())
	if err != nil {
		return freebuffSessionState{}, err
	}
	state.clientID = cached.clientID
	if state.clientID == "" {
		state.clientID = newFreebuffClientID()
	}
	return state, nil
}

// releaseSession retires an instance on the backend and logs the release with
// the reason it happened. The call is bounded by the control-request timeout so a
// slow backend can never block the request path indefinitely, and failures are
// logged only.
func (t *freebuffTransport) releaseSession(ctx context.Context, scope freebuffSessionScope, state freebuffSessionState, reason string) {
	if strings.TrimSpace(state.instanceID) == "" {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), freebuffControlRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(releaseCtx, http.MethodDelete, t.creds.BaseURL+freebuffSessionPath, nil)
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Debugf("freebuff executor: build session release request failed: %v", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+t.creds.AuthToken)
	req.Header.Set("x-freebuff-instance-id", state.instanceID)
	req.Header.Set("User-Agent", freebuffTelemetryUserAgent)

	body, status, err := t.do(req)
	if err != nil {
		log.WithFields(log.Fields{
			"provider":    freebuffauth.ProviderKey,
			"model":       scope.model,
			"instance_id": state.instanceID,
			"reason":      reason,
		}).Debugf("freebuff executor: session release failed: %v", err)
		return
	}
	if status < 200 || status >= 300 {
		log.WithFields(log.Fields{
			"provider":    freebuffauth.ProviderKey,
			"model":       scope.model,
			"instance_id": state.instanceID,
			"reason":      reason,
			"body":        helps.SummarizeErrorBody("application/json", body),
		}).Debug(fmt.Sprintf("freebuff executor: session release was rejected with HTTP %d", status))
		return
	}
	log.WithFields(log.Fields{
		"provider":    freebuffauth.ProviderKey,
		"model":       scope.model,
		"instance_id": state.instanceID,
		"reason":      reason,
	}).Debug("freebuff session released")
	// The session is gone, so the persisted bookkeeping and the telemetry reporter
	// that mirrors it must stop with it.
	t.guard().clearSession(t.authKey, state.instanceID)
	if t.executor != nil {
		t.executor.freebuffTelemetry().stop(t.authKey)
	}
}

// freebuffModelLockedModel reads the model that currently holds the account lock
// from a model_locked response, so the refusal can name it.
func freebuffModelLockedModel(body []byte) string {
	for _, path := range []string{"currentModel", "error.currentModel"} {
		if model := strings.TrimSpace(gjson.GetBytes(body, path).String()); model != "" {
			return model
		}
	}
	return ""
}

// firstNonEmptyFreebuff returns the first non-blank value.
func firstNonEmptyFreebuff(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// freebuffRunStatus* are the FINISH statuses accepted by the agent-runs endpoint.
const (
	freebuffRunStatusCompleted = "completed"
	freebuffRunStatusError     = "error"
)

// startAgentRun opens the per-request agent run the backend requires.
func (t *freebuffTransport) startAgentRun(ctx context.Context, agentID string) (string, error) {
	payload, err := json.Marshal(map[string]any{
		"action":         "START",
		"agentId":        agentID,
		"ancestorRunIds": []string{},
	})
	if err != nil {
		return "", fmt.Errorf("freebuff executor: encode agent run start: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.creds.BaseURL+freebuffAgentRunsPath, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	t.applyRunHeaders(req)

	body, status, err := t.do(req)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", statusErr{code: status, msg: string(body)}
	}
	runID := strings.TrimSpace(gjson.GetBytes(body, "runId").String())
	if runID == "" {
		return "", fmt.Errorf("freebuff executor: agent run response is missing runId")
	}
	return runID, nil
}

// finishAgentRun closes an agent run. Failures are logged only, because the
// client response has already been produced by the time it runs.
//
// The captured CLI sends a realistic step entry rather than an empty list:
//
//	{"action":"FINISH","runId":..,"status":"completed","totalSteps":2,
//	 "directCredits":0,"totalCredits":0,
//	 "steps":[{"id":..,"stepNumber":1,"credits":0,"childRunIds":[],
//	           "messageId":"chatcmpl-..","status":"completed","startTime":..}]}
//
// totalSteps counts the finished step plus the follow-up step the CLI would take,
// which is why a single step reports 2.
func (t *freebuffTransport) finishAgentRun(runID, status, messageID string) {
	if strings.TrimSpace(runID) == "" {
		return
	}
	if status == "" {
		status = freebuffRunStatusError
	}
	stepNumber := 1
	if t != nil && t.executor != nil && t.authKey != "" {
		if state := t.state(); state.Session != nil && state.Session.Step > 0 {
			stepNumber = state.Session.Step
		}
	}
	if strings.TrimSpace(messageID) == "" {
		messageID = "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	payload, err := json.Marshal(map[string]any{
		"action":        "FINISH",
		"runId":         runID,
		"status":        status,
		"totalSteps":    stepNumber + 1,
		"directCredits": 0,
		"totalCredits":  0,
		"steps": []any{map[string]any{
			"id":          uuid.NewString(),
			"stepNumber":  stepNumber,
			"credits":     0,
			"childRunIds": []string{},
			"messageId":   messageID,
			"status":      status,
			"startTime":   time.Now().UTC().Format(time.RFC3339Nano),
		}},
	})
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Warnf("freebuff executor: encode agent run finish failed: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), freebuffFinishRunTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.creds.BaseURL+freebuffAgentRunsPath, bytes.NewReader(payload))
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Warnf("freebuff executor: build agent run finish request failed: %v", err)
		return
	}
	t.applyRunHeaders(req)

	body, statusCode, err := t.do(req)
	if err != nil {
		log.WithField("provider", freebuffauth.ProviderKey).Warnf("freebuff executor: agent run finish failed: %v", err)
		return
	}
	if statusCode < 200 || statusCode >= 300 {
		log.WithFields(log.Fields{
			"provider": freebuffauth.ProviderKey,
			"status":   statusCode,
			"body":     helps.SummarizeErrorBody("application/json", body),
		}).Warn("freebuff executor: agent run finish was rejected")
	}
}

func (t *freebuffTransport) applyRunHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+t.creds.AuthToken)
	req.Header.Set("x-freebuff-acting-user-id", t.creds.UserID)
	req.Header.Set("User-Agent", freebuffRunUserAgent)
}

// do executes a control-plane call and returns the body and status code. The call
// is serialized with every other upstream call of the credential and paced by the
// guard.
func (t *freebuffTransport) do(req *http.Request) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(req.Context(), freebuffControlRequestTimeout)
	defer cancel()
	req = req.WithContext(ctx)
	release, err := t.allowUpstream(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer release()
	resp, err := t.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("freebuff executor: close response body error: %v", errClose)
		}
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, freebuffMaxErrorBodyBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

// doChat issues the model call through the credential's single-flight lock. The
// lock is held until the response headers arrive and then released, because the
// body of a streamed completion can take minutes: holding it for the whole stream
// would starve the session heartbeat that keeps the session alive.
func (t *freebuffTransport) doChat(ctx context.Context, req *http.Request) (*http.Response, error) {
	release, err := t.allowUpstream(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return t.http.Do(req)
}

// freebuffChatCall is an in-flight model call: its upstream response plus the
// agent run that must be finished once the call is consumed.
type freebuffChatCall struct {
	transport *freebuffTransport
	response  *http.Response
	runID     string
	// stepNumber is the llm_step_number of this call, repeated in the FINISH body.
	stepNumber int
	startedAt  time.Time
	// completionID is the upstream completion id, reported as the step messageId.
	completionID string
	finished     bool
}

// finish closes the agent run for this call exactly once. messageID is the id of
// the completion the step produced, which the CLI reports as messageId.
func (c *freebuffChatCall) finish(status string) {
	if c == nil || c.transport == nil || c.finished {
		return
	}
	c.finished = true
	messageID := c.completionID
	if strings.TrimSpace(messageID) == "" {
		messageID = "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	c.transport.finishAgentRun(c.runID, status, messageID)
}

// noteCompletionID records the upstream completion id of a streamed response.
func (c *freebuffChatCall) noteCompletionID(id string) {
	if c == nil || strings.TrimSpace(id) == "" || c.completionID != "" {
		return
	}
	c.completionID = strings.TrimSpace(id)
}

// runChat establishes the free session and the agent run, decorates the payload
// and performs the upstream model call. A session the backend reports as
// superseded is retried exactly once with a fresh session; every abuse signal
// (ban, rate limit, country block, missing CLI flow) arms the circuit breaker
// instead of retrying.
func (e *FreebuffExecutor) runChat(ctx context.Context, httpClient *http.Client, auth *cliproxyauth.Auth, prepared *freebuffPreparedRequest) (*freebuffChatCall, error) {
	transport := &freebuffTransport{
		executor: e,
		http:     httpClient,
		creds:    prepared.creds,
		authKey:  prepared.session.authKey,
		authPath: freebuffAuthPath(auth),
	}
	attrs := freebuffAuthAttributes(auth)

	// The guard refuses a banned or cooling credential before anything leaves the
	// process, and it decides the stable client identity of the call.
	guard := e.freebuffGuard()
	if err := guard.check(transport.authKey, prepared.target.Model); err != nil {
		return nil, err
	}
	guard.noteFingerprint(transport.authKey, prepared.creds)

	// retry tells the next ensureSession call how the previous attempt failed.
	retry := freebuffRetryNone
	// adoptionProbed records that the account's current session was already queried.
	adoptionProbed := false
	for attempt := 1; ; attempt++ {
		sessionRequest := freebuffSessionRequest{
			forceFresh:    retry == freebuffRetryFreshSession,
			releaseReason: freebuffReleaseReasonSuperseded,
			skipAdoption:  adoptionProbed,
		}
		session, err := transport.ensureSession(ctx, prepared.session, sessionRequest)
		if err != nil {
			// A rejection of the session call is an abuse signal exactly like a model
			// call rejection: a ban, a rate limit or a blocked egress can surface here
			// first, and it must arm the breaker instead of being retried.
			if breakerErr, tripped := transport.noteSessionFailure(err); tripped {
				return nil, breakerErr
			}
			// The free CLI flow requirement is honoured once with a fresh session
			// before the caller is told the credential is unusable.
			if attempt == 1 && freebuffRetryActionForError(err) == freebuffRetryFreshSession {
				log.WithFields(log.Fields{
					"provider": freebuffauth.ProviderKey,
					"model":    prepared.target.Model,
				}).Warn("freebuff executor: retrying the session call once after a rejected session")
				retry = freebuffRetryFreshSession
				adoptionProbed = true
				continue
			}
			return nil, err
		}
		runID, err := transport.startAgentRun(ctx, prepared.target.AgentID)
		if err != nil {
			return nil, err
		}
		step := guard.nextStepNumber(transport.authKey, session.instanceID)
		conversationKey := freebuffConversationKey(prepared.body, freebuffSystemPreamble(time.Now()))
		body, err := prepareFreebuffChatBody(prepared.body, session, runID, freebuffChatMetadata{
			clientID:       guard.clientID(transport.authKey),
			traceSessionID: guard.traceSessionID(conversationKey),
			stepNumber:     step,
		})
		if err != nil {
			transport.finishAgentRun(runID, freebuffRunStatusError, "")
			return nil, err
		}
		// The step is persisted as soon as it is used, so a restart inside the same
		// session continues counting instead of repeating step 1.
		guard.noteSession(transport.authKey, session.instanceID, prepared.target.Model, session.expiresAt, step)
		req, err := newFreebuffChatRequest(ctx, prepared.creds, body)
		if err != nil {
			transport.finishAgentRun(runID, freebuffRunStatusError, "")
			return nil, err
		}
		util.ApplyCustomHeadersFromAttrs(req, attrs)
		helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
			URL:      req.URL.String(),
			Method:   http.MethodPost,
			Headers:  req.Header.Clone(),
			Body:     body,
			Provider: e.Identifier(),
		})

		resp, err := transport.doChat(ctx, req)
		if err != nil {
			transport.finishAgentRun(runID, freebuffRunStatusError, "")
			return nil, err
		}
		helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone())

		if resp.StatusCode >= 400 {
			errBody, errRead := io.ReadAll(io.LimitReader(resp.Body, freebuffMaxErrorBodyBytes))
			if errClose := resp.Body.Close(); errClose != nil {
				log.Errorf("freebuff executor: close response body error: %v", errClose)
			}
			if errRead != nil {
				transport.finishAgentRun(runID, freebuffRunStatusError, "")
				return nil, errRead
			}
			helps.AppendAPIResponseChunk(ctx, e.cfg, errBody)
			// The run is always closed with an error status, even when the call is
			// retried with a fresh session.
			transport.finishAgentRun(runID, freebuffRunStatusError, "")
			// An abuse signal is never retried: it arms the breaker so the credential
			// stops being used, which is the only way to keep it from being banned.
			if breakerErr, tripped := transport.noteAbuseSignal(resp.StatusCode, errBody, attempt > 1, prepared.target.Model); tripped {
				return nil, breakerErr
			}
			action := freebuffRetryNone
			if attempt == 1 {
				action = freebuffRetryActionFor(resp.StatusCode, errBody)
			}
			switch action {
			case freebuffRetryFreshSession:
				log.WithFields(log.Fields{
					"provider": freebuffauth.ProviderKey,
					"status":   resp.StatusCode,
					"model":    prepared.target.Model,
				}).Warn("freebuff executor: retrying the model call with a fresh free session")
				retry = freebuffRetryFreshSession
				continue
			}
			return nil, statusErr{code: resp.StatusCode, msg: string(errBody)}
		}

		return &freebuffChatCall{
			transport:  transport,
			response:   resp,
			runID:      runID,
			stepNumber: step,
			startedAt:  time.Now(),
		}, nil
	}
}

// noteSessionFailure classifies a failed session call. Only a status error carries
// an upstream body; transport errors and local refusals are left alone.
func (t *freebuffTransport) noteSessionFailure(err error) (error, bool) {
	var statusErrValue statusErr
	if !errors.As(err, &statusErrValue) {
		return nil, false
	}
	return t.noteAbuseSignal(statusErrValue.code, []byte(statusErrValue.msg), false, t.currentModelHint())
}

// currentModelHint reports the model of the credential's cached session, for logs.
func (t *freebuffTransport) currentModelHint() string {
	if state := t.state(); state.Session != nil {
		return state.Session.Model
	}
	return ""
}

// noteAbuseSignal classifies an upstream rejection, arms the circuit breaker and
// returns the local error to surface. The returned bool reports whether the
// failure was a rejection the provider must not retry.
//
// finalAttempt matters for "free_mode_cli_required": the single retry of the CLI
// flow is allowed first, and only the retry that fails again arms the cooldown.
func (t *freebuffTransport) noteAbuseSignal(status int, body []byte, finalAttempt bool, requestedModel string) (error, bool) {
	code := freebuffErrorCode(body)
	settings := t.executor.cfg.FreebuffSettings()
	now := time.Now()
	switch {
	case status == http.StatusConflict && code == freebuffErrModelLocked:
		// The account already holds a session for another model. A running session is
		// never released to take the lock over: the request is refused locally, with
		// the lock holder named.
		holder := freebuffModelLockedModel(body)
		if holder == "" {
			holder = t.currentModelHint()
		}
		log.WithFields(log.Fields{
			"provider":  freebuffauth.ProviderKey,
			"guard":     freebuffGuardModel,
			"current":   holder,
			"requested": requestedModel,
		}).Warn("freebuff guard: the account is locked to another model, refusing the request")
		return statusErr{
			code: http.StatusTooManyRequests,
			msg: fmt.Sprintf(
				"freebuff model switch refused: the account is locked to %s by another session; model switching is allowed only after that session's hour elapses (nothing was released)",
				firstNonEmptyFreebuff(holder, "another model")),
		}, true
	case code == freebuffErrBanned || status == http.StatusForbidden && code == "banned":
		if settings.DisableOnBanEnabled() {
			t.guard().noteDisabled(t.authKey, freebuffErrBanned)
			// The guard state only refuses calls inside this process. Writing the
			// disable into the auth file is what takes the credential out of
			// rotation for good: the pool watcher stops offering it, a restart
			// cannot resurrect it from a stale in-memory snapshot, and the
			// gateway portal shows the ban instead of a healthy credential.
			markFreebuffCredentialBanned(t.authPath, body)
		}
		log.WithFields(log.Fields{
			"provider": freebuffauth.ProviderKey,
			"guard":    freebuffGuardBanned,
			"status":   status,
		}).Error("freebuff guard: the credential was banned by the backend and is disabled")
		return statusErr{
			code: http.StatusForbidden,
			msg: "freebuff credential was banned by the backend" +
				"; it is disabled permanently and no further request is sent for it",
		}, true
	case code == freebuffErrRateLimited:
		until := freebuffRateLimitResetAt(body, now)
		if cap := settings.RateLimitCooldownCap; cap > 0 && until.Sub(now) > cap {
			until = now.Add(cap)
		}
		t.guard().noteCooldown(t.authKey, freebuffErrRateLimited, until)
		remaining := until.Sub(now)
		log.WithFields(log.Fields{
			"provider":  freebuffauth.ProviderKey,
			"guard":     freebuffGuardCooldown,
			"reason":    freebuffErrRateLimited,
			"status":    status,
			"remaining": remaining.Round(time.Second).String(),
			"until":     until.UTC().Format(time.RFC3339),
		}).Warn("freebuff guard: rate limited, the credential is cooling down")
		retryAfter := remaining
		return statusErr{
			code:       http.StatusTooManyRequests,
			msg:        fmt.Sprintf("freebuff rate limited: the credential is cooling down until %s (%s remaining)", until.UTC().Format(time.RFC3339), remaining.Round(time.Second)),
			retryAfter: &retryAfter,
		}, true
	case code == freebuffErrCountryBlocked:
		until := now.Add(settings.CountryBlockedCooldown)
		t.guard().noteCooldown(t.authKey, freebuffErrCountryBlocked, until)
		log.WithFields(log.Fields{
			"provider":           freebuffauth.ProviderKey,
			"guard":              freebuffGuardCooldown,
			"reason":             freebuffErrCountryBlocked,
			"ip_privacy_signals": freebuffIPPrivacySignals(body),
			"cooldown":           settings.CountryBlockedCooldown.String(),
		}).Warn("freebuff guard: the egress IP was rejected, the credential is cooling down")
		retryAfter := settings.CountryBlockedCooldown
		return statusErr{
			code:       http.StatusTooManyRequests,
			msg:        fmt.Sprintf("freebuff country_blocked: the backend rejected this egress IP (%s); the credential is cooling down for %s", freebuffIPPrivacySignals(body), settings.CountryBlockedCooldown),
			retryAfter: &retryAfter,
		}, true
	case code == freebuffErrIPCap:
		// The egress IP is full, not the credential. Every other credential behind
		// the same egress gets the same answer, so the pause is provider wide: the
		// callers fail fast instead of each one burning an upstream slot on a wall
		// they cannot pass. The pause honours the retryAfterMs the backend reports.
		// It is measured on the guard's clock, which is the clock the pause is read
		// back with.
		pauseNow := t.guard().now()
		until := freebuffRateLimitResetAt(body, pauseNow)
		t.guard().noteEgressPause(until, freebuffErrIPCap)
		remaining := until.Sub(pauseNow)
		if remaining < 0 {
			remaining = 0
		}
		log.WithFields(log.Fields{
			"provider":            freebuffauth.ProviderKey,
			"guard":               freebuffGuardEgress,
			"reason":              freebuffErrIPCap,
			"remaining":           remaining.Round(time.Second).String(),
			"until":               until.UTC().Format(time.RFC3339),
			"active_users_for_ip": gjson.GetBytes(body, "activeUsersForIp").Int(),
			"ip_limit":            gjson.GetBytes(body, "limit").Int(),
			"country":             gjson.GetBytes(body, "pickerCountryCode").String(),
		}).Warn(fmt.Sprintf("freebuff guard: the egress IP is full (HTTP %d, %d of %d users, country %s), every upstream call is paused",
			status,
			gjson.GetBytes(body, "activeUsersForIp").Int(),
			gjson.GetBytes(body, "limit").Int(),
			firstNonEmptyFreebuff(gjson.GetBytes(body, "pickerCountryCode").String(), "?")))
		retryAfter := remaining
		return statusErr{
			code: http.StatusTooManyRequests,
			msg: fmt.Sprintf(
				"freebuff ip_capped: the egress IP holds %d of %d allowed users; every upstream call is held back for %s",
				gjson.GetBytes(body, "activeUsersForIp").Int(), gjson.GetBytes(body, "limit").Int(),
				remaining.Round(time.Second)),
			retryAfter: &retryAfter,
		}, true
	case code == freebuffErrUpdateRequired:
		// A 410 "update required" is not a credential problem and not fixable by
		// another credential either, so the credential only steps aside briefly.
		until := now.Add(settings.AbuseCooldown)
		t.guard().noteCooldown(t.authKey, freebuffErrUpdateRequired, until)
		log.WithFields(log.Fields{
			"provider": freebuffauth.ProviderKey,
			"guard":    freebuffGuardCooldown,
			"reason":   freebuffErrUpdateRequired,
			"cooldown": settings.AbuseCooldown.String(),
		}).Warn(fmt.Sprintf("freebuff guard: the backend answered that the client is out of date (HTTP %d), the credential is cooling down", status))
		retryAfter := settings.AbuseCooldown
		return statusErr{
			code:       http.StatusTooManyRequests,
			msg:        fmt.Sprintf("freebuff freebuff_update_required: the backend refused the call as out of date (HTTP %d); the credential is cooling down for %s", status, settings.AbuseCooldown),
			retryAfter: &retryAfter,
		}, true
	case status == http.StatusConflict && code == freebuffErrSessionModelMismatch:
		// The session is bound to another model and only a new session can change
		// that, so the request is refused locally while the session hour runs.
		current := strings.TrimSpace(gjson.GetBytes(body, "message").String())
		log.WithFields(log.Fields{
			"provider":  freebuffauth.ProviderKey,
			"guard":     freebuffGuardModel,
			"current":   current,
			"requested": requestedModel,
		}).Warn("freebuff guard: the session is bound to another model, refusing the request")
		return statusErr{
			code: http.StatusTooManyRequests,
			msg: fmt.Sprintf(
				"freebuff model switch refused: the admitted session is bound to another model; model switching is allowed only after that session's hour elapses (nothing was released): %s",
				firstNonEmptyFreebuff(current, "no detail")),
		}, true
	case code == freebuffErrFreeModeCLIRequired && finalAttempt:
		until := now.Add(settings.AbuseCooldown)
		t.guard().noteCooldown(t.authKey, freebuffErrFreeModeCLIRequired, until)
		log.WithFields(log.Fields{
			"provider": freebuffauth.ProviderKey,
			"guard":    freebuffGuardCooldown,
			"reason":   freebuffErrFreeModeCLIRequired,
			"cooldown": settings.AbuseCooldown.String(),
		}).Warn("freebuff guard: the free CLI flow was required again, the credential is cooling down")
		retryAfter := settings.AbuseCooldown
		return statusErr{
			code:       http.StatusTooManyRequests,
			msg:        fmt.Sprintf("freebuff free_mode_cli_required: the backend rejected the call twice; the credential is cooling down for %s", settings.AbuseCooldown),
			retryAfter: &retryAfter,
		}, true
	}
	return nil, false
}

func newFreebuffChatRequest(ctx context.Context, creds freebuffauth.Credentials, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, creds.BaseURL+freebuffChatCompletionsURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+creds.AuthToken)
	req.Header.Set("x-freebuff-acting-user-id", creds.UserID)
	// The free tier's request gate fingerprints the CLI on this header; omitting it
	// gets a 410 freebuff_update_required that has nothing to do with the version.
	req.Header.Set(freebuffSSEGzipRecoveryHeader, freebuffSSEGzipRecoveryValue)
	req.Header.Set("User-Agent", freebuffChatUserAgent)
	return req, nil
}

// freebuffRepoSnapshot is the repository summary the official client always sends
// inside codebuff_metadata. Its schema was extracted from a captured CLI session;
// the values describe a working directory without an indexed repository, which is
// the truthful description of the proxy process and matches how the CLI reports a
// non-repository directory.
const freebuffRepoSnapshot = `{"gitAvailable":false,"repositoryVisibility":"unknown","fileCount":0,` +
	`"fileCountIsLowerBound":false,"testFileCount":0,"commitCount":0,"historyIsShallow":false,` +
	`"historyScanTruncated":false,"mergedPullRequestCount":0,"humanContributorCount":0,` +
	`"botContributorCount":0,"changedFileCount":0,"changedFileScanTruncated":false}`

// freebuffStopSequence is the stop list the official client always sends. The
// value is the literal quoted token, exactly as it appears on the wire.
const freebuffStopSequence = `"\"cb_easp\""`

// freebuffChatMetadata carries the identities a decorated chat call needs.
type freebuffChatMetadata struct {
	clientID       string
	traceSessionID string
	stepNumber     int
}

// prepareFreebuffChatBody applies the free-tier request requirements: the official
// agent system prompt, the data-collection policy, the stop sequence and the
// codebuff_metadata block.
func prepareFreebuffChatBody(body []byte, session freebuffSessionState, runID string, meta freebuffChatMetadata) ([]byte, error) {
	out, err := applyFreebuffSystemPrompt(body)
	if err != nil {
		return nil, err
	}
	out, err = setFreebuffProviderDataCollection(out)
	if err != nil {
		return nil, err
	}
	// The official client always sends its own stop sequence; a client supplied
	// stop list is replaced rather than forwarded.
	updated, errStop := sjson.SetRawBytes(out, "stop", []byte("["+freebuffStopSequence+"]"))
	if errStop != nil {
		return nil, fmt.Errorf("freebuff executor: failed to set stop sequences: %w", errStop)
	}
	out = updated
	clientID := strings.TrimSpace(meta.clientID)
	if clientID == "" {
		clientID = newFreebuffClientID()
	}
	traceSessionID := strings.TrimSpace(meta.traceSessionID)
	if traceSessionID == "" {
		traceSessionID = uuid.NewString()
	}
	step := meta.stepNumber
	if step < 1 {
		step = 1
	}
	// The block is written as a whole so a client supplied codebuff_metadata cannot
	// leak stale keys into the decorated call.
	metadata, errMarshal := json.Marshal(map[string]string{
		"freebuff_instance_id": session.instanceID,
		"trace_session_id":     traceSessionID,
		"repo_snapshot":        freebuffRepoSnapshot,
		"llm_step_number":      strconv.Itoa(step),
		"run_id":               runID,
		"client_id":            clientID,
		"cost_mode":            "free",
	})
	if errMarshal != nil {
		return nil, fmt.Errorf("freebuff executor: encode codebuff_metadata: %w", errMarshal)
	}
	if out, err = sjson.SetRawBytes(out, "codebuff_metadata", metadata); err != nil {
		return nil, fmt.Errorf("freebuff executor: failed to set codebuff_metadata: %w", err)
	}
	return out, nil
}

// setFreebuffProviderDataCollection merges the official client's provider policy
// into an existing provider object instead of replacing it.
func setFreebuffProviderDataCollection(body []byte) ([]byte, error) {
	provider := gjson.GetBytes(body, "provider")
	if provider.Exists() && provider.IsObject() {
		updated, err := sjson.SetBytes(body, "provider.data_collection", "deny")
		if err != nil {
			return nil, fmt.Errorf("freebuff executor: failed to set provider.data_collection: %w", err)
		}
		return updated, nil
	}
	updated, err := sjson.SetRawBytes(body, "provider", []byte(`{"data_collection":"deny"}`))
	if err != nil {
		return nil, fmt.Errorf("freebuff executor: failed to set provider: %w", err)
	}
	return updated, nil
}

// applyFreebuffSystemPrompt guarantees the upstream payload opens with the
// official Freebuff agent preamble. The client's own system message is merged
// rather than dropped: the preamble comes first and the client's instructions
// follow it, using the same joining semantics as the Antigravity cloaking path
// (see nativeSystemJoin), because both backends fingerprint the leading system
// text. Claude style top-level "system", OpenAI system/developer messages and
// Gemini systemInstruction all arrive here as translated system messages, so one
// implementation covers every source format.
func applyFreebuffSystemPrompt(body []byte) ([]byte, error) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return body, nil
	}
	preamble := freebuffSystemPreamble(time.Now())
	messages := gjson.GetBytes(body, "messages")
	if messages.Exists() && !messages.IsArray() {
		log.WithField("provider", freebuffauth.ProviderKey).Warn("freebuff executor: messages is not an array, leaving the payload unchanged")
		return body, nil
	}
	items := messages.Array()

	systemIndex := -1
	var systemContent gjson.Result
	for index, item := range items {
		role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
		if role == "system" || role == "developer" {
			systemIndex = index
			systemContent = item.Get("content")
			break
		}
	}
	if systemIndex < 0 {
		raw, err := json.Marshal(map[string]any{"role": "system", "content": preamble})
		if err != nil {
			return nil, fmt.Errorf("freebuff executor: encode system message: %w", err)
		}
		raws := make([]string, 0, len(items)+1)
		raws = append(raws, string(raw))
		for _, item := range items {
			if strings.TrimSpace(item.Raw) == "" {
				continue
			}
			raws = append(raws, item.Raw)
		}
		updated, errSet := sjson.SetRawBytes(body, "messages", helps.JoinRawJSONStrings(raws))
		if errSet != nil {
			return nil, fmt.Errorf("freebuff executor: failed to insert the identity system message: %w", errSet)
		}
		return updated, nil
	}

	path := fmt.Sprintf("messages.%d", systemIndex)
	updated, err := sjson.SetBytes(body, path+".role", "system")
	if err != nil {
		return nil, fmt.Errorf("freebuff executor: failed to normalize the system role: %w", err)
	}

	if systemContent.IsArray() {
		parts := systemContent.Array()
		raws := make([]string, 0, len(parts)+1)
		// Keep every client part verbatim and prepend the preamble as its own text
		// part, so the identity line still opens the system message.
		prefix, errMarshal := json.Marshal(map[string]any{"type": "text", "text": preamble + "\n"})
		if errMarshal != nil {
			return nil, fmt.Errorf("freebuff executor: encode identity text part: %w", errMarshal)
		}
		raws = append(raws, string(prefix))
		for _, part := range parts {
			if strings.TrimSpace(part.Raw) == "" {
				continue
			}
			raws = append(raws, part.Raw)
		}
		updated, err = sjson.SetRawBytes(updated, path+".content", helps.JoinRawJSONStrings(raws))
		if err != nil {
			return nil, fmt.Errorf("freebuff executor: failed to merge the system message parts: %w", err)
		}
		return updated, nil
	}

	clientText := ""
	if systemContent.Type == gjson.String {
		clientText = systemContent.String()
	}
	merged := nativeSystemJoin(preamble, clientText)
	updated, err = sjson.SetBytes(updated, path+".content", merged)
	if err != nil {
		return nil, fmt.Errorf("freebuff executor: failed to merge the system message: %w", err)
	}
	return updated, nil
}

// freebuffRetryAction classifies an upstream failure for the single retry the
// executor performs.
type freebuffRetryAction int

const (
	// freebuffRetryNone means the failure is surfaced to the client unchanged.
	freebuffRetryNone freebuffRetryAction = iota
	// freebuffRetryFreshSession means the cached session must be replaced, because
	// the backend reported it as superseded or invalid.
	freebuffRetryFreshSession
)

// freebuffRetryActionFor reports whether an upstream failure means one retry may
// succeed. Only an invalidated session qualifies: the run is replaced with a fresh
// session, while a model lock is never resolved by releasing a running session.
func freebuffRetryActionFor(status int, body []byte) freebuffRetryAction {
	code := freebuffErrorCode(body)
	switch {
	case status == http.StatusConflict && code == freebuffErrSessionSuperseded:
		return freebuffRetryFreshSession
	case status == http.StatusForbidden && code == freebuffErrFreeModeCLIRequired:
		return freebuffRetryFreshSession
	}
	if _, ok := freebuffInvalidSessionCodes[code]; ok {
		return freebuffRetryFreshSession
	}
	return freebuffRetryNone
}

// freebuffRateLimitResetAt reports when a rate limited credential may be used
// again: the reported reset time when it is in the future, otherwise the reported
// retry-after delay, and as a last resort a short fallback.
func freebuffRateLimitResetAt(body []byte, now time.Time) time.Time {
	candidates := []string{
		"resetAt", "daily.resetAt", "error.resetAt", "limit.resetAt",
		"reset_at", "error.reset_at",
	}
	for _, path := range candidates {
		raw := strings.TrimSpace(gjson.GetBytes(body, path).String())
		if raw == "" {
			continue
		}
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			if parsed.After(now) {
				return parsed
			}
			break
		}
	}
	for _, path := range []string{"retryAfterMs", "retry_after_ms", "error.retryAfterMs"} {
		if ms := gjson.GetBytes(body, path).Int(); ms > 0 {
			return now.Add(time.Duration(ms) * time.Millisecond)
		}
	}
	for _, path := range []string{"retryAfter", "retry_after", "error.retryAfter"} {
		if seconds := gjson.GetBytes(body, path).Float(); seconds > 0 {
			return now.Add(time.Duration(seconds * float64(time.Second)))
		}
	}
	return now.Add(freebuffRateLimitFallbackCooldown)
}

// freebuffIPPrivacySignals renders the ipPrivacySignals list the backend reports
// with a country block, for the warning that explains why the egress was refused.
func freebuffIPPrivacySignals(body []byte) string {
	signals := gjson.GetBytes(body, "ipPrivacySignals")
	if !signals.IsArray() {
		return "unknown"
	}
	values := make([]string, 0, len(signals.Array()))
	for _, signal := range signals.Array() {
		if text := strings.TrimSpace(signal.String()); text != "" {
			values = append(values, text)
		}
	}
	if len(values) == 0 {
		return "unknown"
	}
	return strings.Join(values, ",")
}

// freebuffRetryActionForError applies freebuffRetryActionFor to a session error.
func freebuffRetryActionForError(err error) freebuffRetryAction {
	var sessionErr statusErr
	if !errors.As(err, &sessionErr) {
		return freebuffRetryNone
	}
	return freebuffRetryActionFor(sessionErr.code, []byte(sessionErr.msg))
}

// freebuffStatusErrBody returns the upstream body an error carries, if any.
func freebuffStatusErrBody(err error) []byte {
	var sessionErr statusErr
	if !errors.As(err, &sessionErr) {
		return nil
	}
	return []byte(sessionErr.msg)
}

// freebuffErrorCode extracts the error code from the flat {"error":"<code>"} shape
// the backend uses, from the nested {"error":{"code":"..."}} shape, and from the
// top-level "status" the session endpoints report (for example
// {"status":"model_locked","currentModel":"..."}).
func freebuffErrorCode(body []byte) string {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return ""
	}
	if errorNode := gjson.GetBytes(body, "error"); errorNode.Exists() {
		if errorNode.Type == gjson.String {
			return strings.ToLower(strings.TrimSpace(errorNode.String()))
		}
	}
	for _, path := range []string{"error.code", "error.type", "code", "status"} {
		if code := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, path).String())); code != "" {
			return code
		}
	}
	return ""
}

// freebuffStreamChunkID extracts the completion id from one SSE line, tolerating
// the "data:" prefix and non-JSON lines such as the initial comment frame.
func freebuffStreamChunkID(line []byte) string {
	payload := bytes.TrimSpace(line)
	if bytes.HasPrefix(payload, []byte("data:")) {
		payload = bytes.TrimSpace(payload[len("data:"):])
	}
	if len(payload) == 0 || !json.Valid(payload) {
		return ""
	}
	return strings.TrimSpace(gjson.GetBytes(payload, "id").String())
}

// freebuffSSELineError detects an error payload in an SSE line. The line may carry
// the "data:" prefix.
func freebuffSSELineError(line []byte) (statusErr, bool) {
	payload := bytes.TrimSpace(line)
	if bytes.HasPrefix(payload, []byte("data:")) {
		payload = bytes.TrimSpace(payload[len("data:"):])
	}
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) || !json.Valid(payload) {
		return statusErr{}, false
	}
	return freebuffStreamPayloadError(payload)
}

func freebuffStreamPayloadError(payload []byte) (statusErr, bool) {
	if len(payload) == 0 || !json.Valid(payload) {
		return statusErr{}, false
	}
	errorNode := gjson.GetBytes(payload, "error")
	if !errorNode.Exists() || errorNode.Type == gjson.Null {
		return statusErr{}, false
	}
	// A successful chunk may echo an empty error field; only treat a chunk without
	// choices as a failed call.
	if gjson.GetBytes(payload, "choices").Exists() {
		return statusErr{}, false
	}
	status := int(gjson.GetBytes(payload, "error.status").Int())
	if status < http.StatusBadRequest || status > 599 {
		status = http.StatusBadGateway
	}
	return statusErr{code: status, msg: string(payload)}, true
}

// freebuffClientResponseHeaders adapts the upstream SSE response headers for the
// aggregated JSON body returned to a non-streaming client.
func freebuffClientResponseHeaders(header http.Header) http.Header {
	out := header.Clone()
	out.Set("Content-Type", "application/json")
	out.Del("Content-Length")
	out.Del("Content-Encoding")
	out.Del("Transfer-Encoding")
	return out
}

// newFreebuffClientID returns a fresh 11-character lowercase base36 identifier,
// mirroring the per-session client id of the official client.
func newFreebuffClientID() string {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	const size = 11
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		seed := uint64(time.Now().UnixNano())
		for i := range buf {
			buf[i] = byte(seed >> (uint(i%8) * 8))
		}
	}
	out := make([]byte, size)
	for i, value := range buf {
		out[i] = alphabet[int(value)%len(alphabet)]
	}
	return string(out)
}

// freebuffAuthKey identifies the credential a session belongs to. The auth id is
// used when present; otherwise only a digest of the token is kept so no credential
// value is ever stored in a key.
func freebuffAuthKey(auth *cliproxyauth.Auth, authToken string) string {
	if auth != nil {
		if id := strings.TrimSpace(auth.ID); id != "" {
			return id
		}
	}
	sum := sha256.Sum256([]byte("freebuff\x00" + authToken))
	return hex.EncodeToString(sum[:8])
}

// freebuffAuthPath returns the credential's auth file path, when the auth record
// carries one. The ban auto-disable writes through this path; without it the
// provider can only refuse the credential in-process.
func freebuffAuthPath(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	return strings.TrimSpace(auth.Attributes[cliproxyauth.AttributePath])
}

// markFreebuffCredentialBanned permanently disables a credential that upstream
// reported as banned by writing metadata.disabled=true plus a short 403 note
// into its auth file. This mirrors the Antigravity 403 auto-disable: the pool
// watcher drops the file from rotation, the management API reports it disabled,
// and the gateway portal syncs the state and the reason onto the owner's
// credential record.
//
// It is idempotent and decision-only-on-disk: a credential already disabled on
// disk is left untouched, so re-observing the ban cannot rewrite the file.
func markFreebuffCredentialBanned(path string, body []byte) {
	path = strings.TrimSpace(path)
	if path == "" {
		// No auth file (e.g. a test transport): the guard state still refuses
		// every call in-process, so only the durable half is skipped.
		log.WithField("provider", freebuffauth.ProviderKey).Warn("freebuff executor: credential banned but has no auth file path; disable not persisted")
		return
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		log.Warnf("freebuff executor: auto-disable after ban: read auth file %s: %v", path, errRead)
		return
	}
	metadata := make(map[string]any)
	if len(bytes.TrimSpace(raw)) > 0 {
		if errUnmarshal := json.Unmarshal(raw, &metadata); errUnmarshal != nil {
			log.Warnf("freebuff executor: auto-disable after ban: invalid auth file %s: %v", path, errUnmarshal)
			return
		}
	}
	if metadata == nil {
		metadata = make(map[string]any)
	}
	cliproxyauth.NormalizeCredentialMetadata(metadata)
	if disabled, _ := metadata["disabled"].(bool); disabled {
		return
	}
	note := freebuffBanNote(body)
	metadata["disabled"] = true
	metadata["note"] = note
	out, errMarshal := json.Marshal(metadata)
	if errMarshal != nil {
		log.Warnf("freebuff executor: auto-disable after ban: marshal auth file %s: %v", path, errMarshal)
		return
	}
	if errWrite := os.WriteFile(path, out, 0o600); errWrite != nil {
		log.Warnf("freebuff executor: auto-disable after ban: write auth file %s: %v", path, errWrite)
		return
	}
	log.Infof("freebuff executor: auth file %s permanently disabled after upstream ban (%s)", path, note)
}

// freebuffBanNote builds the short note stored on a banned credential, e.g.
// "403 banned: <upstream message>". It always starts with "403 banned" so the
// shared 403-disable recognizers (sdk Is403DisableNote and the management API's
// authFileIs403DisableNote) treat it as an authoritative credential death, and
// so a later manual re-enable clears it like any other 403 note.
func freebuffBanNote(body []byte) string {
	detail := strings.TrimSpace(gjson.GetBytes(body, "message").String())
	if detail == "" {
		detail = strings.TrimSpace(gjson.GetBytes(body, "error.message").String())
	}
	if detail == "" {
		if code := freebuffErrorCode(body); code != "" && code != freebuffErrBanned {
			detail = code
		}
	}
	note := "403 banned"
	if detail == "" {
		return note
	}
	runes := []rune(detail)
	if len(runes) > 90 {
		runes = runes[:90]
	}
	return note + ": " + string(runes)
}

func freebuffAuthMetadata(auth *cliproxyauth.Auth) map[string]any {
	if auth == nil {
		return nil
	}
	return auth.Metadata
}

func freebuffAuthAttributes(auth *cliproxyauth.Auth) map[string]string {
	if auth == nil {
		return nil
	}
	return auth.Attributes
}
