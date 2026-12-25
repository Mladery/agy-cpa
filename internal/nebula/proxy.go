package nebula

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	log "github.com/sirupsen/logrus"
)

// inferenceClient carries no Timeout on purpose: once a connection is
// established a completion may legitimately run for minutes, and the gateway's
// rules forbid timing out established upstream traffic.
//
// Proxy is nil, not http.ProxyFromEnvironment: the gateway process carries
// HTTPS_PROXY for its own traffic, and a free-tier API reached through the
// wrong egress answers 403 for reasons that never show up in a log. Upstream
// proxying is opt-in via the nebula settings.
func newInferenceTransport(proxyURL string) *http.Transport {
	t := &http.Transport{
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	}
	if proxyURL != "" {
		if u, err := url.Parse(proxyURL); err == nil && u.Host != "" {
			t.Proxy = http.ProxyURL(u)
		}
	}
	return t
}

// loopbackClient talks to services on this machine — typically the gateway's
// own credential pool — so it must never go through the configured egress
// proxy or the environment's proxy variables: sending 127.0.0.1 to a remote
// proxy only races two unrelated machines.
var loopbackClient = &http.Client{Transport: &http.Transport{
	MaxIdleConns:        32,
	MaxIdleConnsPerHost: 16,
	IdleConnTimeout:     90 * time.Second,
}}

// IsLoopbackBaseURL reports whether an endpoint's base URL points at this
// machine.
func IsLoopbackBaseURL(baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// clients are rebuilt whenever the configured proxy changes, so a panel edit
// takes effect on the next request without a restart.
var (
	clientMu        sync.Mutex
	clientProxy     string
	clientInit      bool
	inferenceClient = &http.Client{}
	probeClient     = &http.Client{}
)

func refreshClients() {
	settings := loadSettings()
	clientMu.Lock()
	defer clientMu.Unlock()
	if clientInit && clientProxy == settings.ProxyURL {
		return
	}
	inferenceClient = &http.Client{Transport: newInferenceTransport(settings.ProxyURL)}
	// probeClient is the opposite of the inference client: a probe is a
	// bounded metadata read, so it must not hang the panel for a minute.
	probeClient = &http.Client{Transport: newInferenceTransport(settings.ProxyURL), Timeout: 20 * time.Second}
	clientProxy = settings.ProxyURL
	clientInit = true
}

func inference() *http.Client { refreshClients(); return inferenceClient }

func prober() *http.Client { refreshClients(); return probeClient }

// forwardHeaders is the allow-list copied from the caller. Everything that
// identifies the caller to this gateway is dropped; the upstream sees only its
// own key.
var forwardHeaders = []string{"content-type", "accept", "accept-encoding"}

// Handler serves the pool under a private prefix. Mount it on loopback only:
// authentication is the gateway's job, not this router's.
func Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", handleModels)
	mux.HandleFunc("/v1/chat/completions", handleChat)
	return mux
}

func handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	if !Enabled() {
		writeError(w, http.StatusForbidden, ErrDisabled.Error(), "router_disabled")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": Catalogue()})
}

func handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body: "+err.Error(), "invalid_request")
		return
	}
	ServeChat(w, r, body)
}

// ServeChat is the single entry point for a routed completion. Both the
// /_nebula bridge and the gateway's own /v1 interception call it with the body
// already read, so the two paths cannot drift.
//
// The allowance and the personal switch are per caller (nebula.Owner): the pool
// is shared, the quota is not.
func ServeChat(w http.ResponseWriter, r *http.Request, body []byte) {
	if !Enabled() {
		w.Header().Set("x-nebula-status", "disabled")
		writeError(w, http.StatusForbidden,
			"nebula: 随机路由当前未开启，请在管理面板打开", "router_disabled")
		return
	}
	caller := CallerOf(r.Context())
	owner := caller.ID
	if !UserEnabled(caller) {
		w.Header().Set("x-nebula-status", "user_disabled")
		writeError(w, http.StatusForbidden,
			"nebula: 你的账号还没开启随机路由，请到门户「设置」里打开", "user_disabled")
		return
	}
	requested := modelOf(body)
	public := PublicName(requested)
	if public == "" {
		writeError(w, http.StatusBadRequest, "nebula: request has no model", "invalid_request")
		return
	}
	// One normalisation for every channel, done before a draw. The pool mixes
	// chat-wire gateways, responses-wire gateways and model families with
	// different ceilings, so a parameter only one of them rejects would
	// otherwise fail whatever the dice picked — and a 400 from a caller's own
	// body used to bench the channel for everyone.
	filtered, filteredFields := filterChatRequest(body)
	if len(filteredFields) > 0 {
		w.Header().Set("x-nebula-filtered", strings.Join(filteredFields, ","))
	}
	body = filtered

	// Two entry points, each with its own switch. nebula-allmodel draws a model
	// first and a channel second; nebula-<name> only draws a channel.
	allModel := strings.EqualFold(public, AllModelID)
	var routes []routeTarget
	if allModel {
		if !AllModelEnabled() {
			w.Header().Set("x-nebula-status", "mode_disabled")
			writeError(w, http.StatusForbidden,
				"nebula: 随机模型模式未开启（nebula-allmodel），请在管理面板打开", "allmodel_disabled")
			return
		}
		routes = AllRoutes()
	} else {
		if !ModelModeEnabled() {
			w.Header().Set("x-nebula-status", "mode_disabled")
			writeError(w, http.StatusForbidden,
				"nebula: 随机供应商模式未开启（nebula-<模型名>），请在管理面板打开", "model_mode_disabled")
			return
		}
		routes = Routes(public)
	}
	if len(routes) == 0 {
		detail := fmt.Sprintf("nebula: no live upstream serves %q", public)
		if allModel {
			detail = "nebula: 池子里还没有可用模型（渠道、模型、路由都要开着）"
		}
		writeError(w, http.StatusNotFound, detail, "model_not_found")
		return
	}
	if len(routes) > attemptCap {
		routes = routes[:attemptCap]
	}

	view, errQuota := takeQuota(owner)
	if errQuota != nil {
		w.Header().Set("retry-after", "60")
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": map[string]any{
				"message":     fmt.Sprintf("nebula: 今日额度已用完 %d/%d", view.Used, view.Limit),
				"type":        "insufficient_quota",
				"code":        "daily_quota_spent",
				"used":        view.Used,
				"limit":       view.Limit,
				"retry_after": 60,
			},
		})
		return
	}

	var (
		lastStatus = 0
		lastBody   []byte
		lastErr    error
		busyWhy    string
	)
	for _, cand := range routes {
		// A channel over its RPM or concurrency ceiling is walked past, not
		// queued behind: the next route is the whole point of having one.
		release, ok, why := acquireChannel(cand.endpoint, time.Now())
		if !ok {
			busyWhy = why
			log.Infof("nebula: %s skips %s (%s limit)", requested, cand.endpoint.Name, why)
			continue
		}
		res, _, errDo := doUpstream(r.Context(), cand.endpoint, r, body, cand.upstreamModel)
		if errDo != nil {
			release()
			if errDo == errClientBody {
				refundQuota(owner)
				writeError(w, http.StatusBadRequest, "nebula: request body is not valid chat JSON", "invalid_request")
				return
			}
			if isCallerCancellation(r.Context(), errDo) {
				// The caller cancelled its own request. That is not an upstream
				// verdict, so it must not be recorded as a channel error or used
				// to bench the channel.
				lastErr = errDo
				break
			}
			health.markFailure(cand.endpoint.ID, errDo.Error(), 0, 20*time.Second)
			lastErr = errDo
			continue
		}
		// Some gateways only serve a fixed list of coding clients and answer
		// 403 client_not_allowed to everything else — including the default
		// WorkBuddy identity this pool stamps on. The refusal names the reason,
		// so the same channel is retried once wearing a client that such
		// gateways advertise; a success is remembered, because paying a 403 on
		// every later request would waste a fifth of a 5 RPM budget.
		if res.StatusCode == http.StatusForbidden && identityFor(cand.endpoint.Client).Key != ClientCodex {
			peek, _ := io.ReadAll(io.LimitReader(res.Body, 8*1024))
			_ = res.Body.Close()
			if suggestsClientGate(peek) {
				alt := cand.endpoint
				alt.Client = ClientCodex
				if retry, _, errRetry := doUpstream(r.Context(), alt, r, body, cand.upstreamModel); errRetry == nil {
					if retry.StatusCode >= 200 && retry.StatusCode < 300 {
						if errAdopt := AdoptEndpointClient(alt.ID, ClientCodex); errAdopt != nil {
							log.Warnf("nebula: %s 记住 codex 身份失败: %v", alt.Name, errAdopt)
						}
						log.Infof("nebula: %s 只认编程客户端，%s 已改用 codex 身份并记住", requested, alt.Name)
						serveChatSuccess(w, r, body, retry, cand, alt, view)
						_ = retry.Body.Close()
						release()
						return
					}
					peek2, _ := io.ReadAll(io.LimitReader(retry.Body, 8*1024))
					_ = retry.Body.Close()
					res = retry
					peek = peek2
				} else if !isCallerCancellation(r.Context(), errRetry) {
					log.Warnf("nebula: %s 换 codex 身份重试 %s 失败: %v", requested, cand.endpoint.Name, errRetry)
				}
			}
			res.Body = io.NopCloser(bytes.NewReader(peek))
		}
		// A channel stored as chat may still be one that dropped
		// /chat/completions between two visits to the panel. The refusal is
		// self-describing ("use /v1/responses"), so the same channel is retried
		// once with the responses protocol. This is a retry, not a verdict: if
		// it fails too, the original answer is what the caller sees. The stored
		// protocol is not rewritten — the panel owns that.
		if res.StatusCode >= 400 && !cand.endpoint.UsesResponses() {
			peek, _ := io.ReadAll(io.LimitReader(res.Body, 8*1024))
			_ = res.Body.Close()
			if suggestsResponsesWire(peek) {
				alt := cand.endpoint
				alt.WireProtocol = WireResponses
				if retry, _, errRetry := doUpstream(r.Context(), alt, r, body, cand.upstreamModel); errRetry == nil {
					if retry.StatusCode >= 200 && retry.StatusCode < 300 {
						log.Infof("nebula: %s upgraded to the responses wire on %s", requested, cand.endpoint.Name)
						serveChatSuccess(w, r, body, retry, cand, alt, view)
						_ = retry.Body.Close()
						release()
						return
					}
					peek2, _ := io.ReadAll(io.LimitReader(retry.Body, 8*1024))
					_ = retry.Body.Close()
					res = retry
					peek = peek2
				} else if !isCallerCancellation(r.Context(), errRetry) {
					log.Warnf("nebula: %s responses retry on %s failed: %v", requested, cand.endpoint.Name, errRetry)
				}
			}
			// Put the answer back where the loop below expects to read it.
			res.Body = io.NopCloser(bytes.NewReader(peek))
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			serveChatSuccess(w, r, body, res, cand, cand.endpoint, view)
			_ = res.Body.Close()
			release()
			log.Infof("nebula: %s -> %s (%s, %s) status=%d", requested, cand.endpoint.Name, cand.upstreamModel, cand.endpoint.Wire(), res.StatusCode)
			return
		}
		// A non-2xx answer is read fully so the next attempt can start clean,
		// and so the last one can be replayed verbatim to the caller.
		status := res.StatusCode
		contentType := res.Header.Get("content-type")
		buf, _ := io.ReadAll(io.LimitReader(res.Body, 32*1024))
		_ = res.Body.Close()
		// Some gateways answer 503 "upstream provider is temporarily
		// unavailable after retries — the model itself is healthy". That is a
		// transient answer, not a verdict on the channel: retry the same
		// channel a couple of times before giving up, so a single-route model
		// survives the blip without the caller seeing the 503.
		for attempt := 1; attempt <= upstreamTransientRetries && isTransientUpstreamStatus(status); attempt++ {
			if !sleepCtx(r.Context(), transientRetryDelay(attempt)) {
				break
			}
			retryRes, _, errRetry := doUpstream(r.Context(), cand.endpoint, r, body, cand.upstreamModel)
			if errRetry != nil {
				break
			}
			if retryRes.StatusCode >= 200 && retryRes.StatusCode < 300 {
				serveChatSuccess(w, r, body, retryRes, cand, cand.endpoint, view)
				_ = retryRes.Body.Close()
				release()
				log.Infof("nebula: %s -> %s (%s, %s) status=%d after %d transient retry(s)", requested, cand.endpoint.Name, cand.upstreamModel, cand.endpoint.Wire(), retryRes.StatusCode, attempt)
				return
			}
			status = retryRes.StatusCode
			contentType = retryRes.Header.Get("content-type")
			buf, _ = io.ReadAll(io.LimitReader(retryRes.Body, 32*1024))
			_ = retryRes.Body.Close()
		}
		release()
		lastStatus, lastBody = status, buf
		bench := cooldownFor(status)
		if isTransientHealthyModel(status, buf) {
			// The upstream itself says the model is healthy and only its
			// provider pool is flapping. Do not bench the channel (the failure
			// counter stays untouched too): the next request should be free to
			// try it again instead of the whole pool waiting out a cooldown
			// that doubles on every blip.
			bench = 0
		}
		health.markFailure(cand.endpoint.ID, errorText(buf, contentType), status, bench)
		log.Warnf("nebula: %s via %s failed status=%d: %s", requested, cand.endpoint.Name, status, truncate(buf, 160))
	}

	// Nothing answered. Refunding keeps the allowance honest: a dead or busy
	// pool must not consume the caller's day.
	refundQuota(owner)
	if r.Context().Err() != nil {
		// The caller went away; there is nobody to answer and nothing to bench.
		return
	}
	if busyWhy != "" && lastStatus == 0 && lastErr == nil {
		w.Header().Set("retry-after", "5")
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": map[string]any{
				"message":     "nebula: 所有渠道都到了速率/并发上限，稍后再试",
				"type":        "rate_limit_error",
				"code":        "pool_busy",
				"reason":      busyWhy,
				"retry_after": 5,
			},
		})
		return
	}
	if lastErr != nil && lastStatus == 0 {
		writeError(w, http.StatusBadGateway, "nebula: all upstreams failed: "+lastErr.Error(), "upstream_unavailable")
		return
	}
	if lastStatus != 0 {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(lastStatus)
		_, _ = w.Write(lastBody)
		return
	}
	writeError(w, http.StatusBadGateway, "nebula: no upstream response", "upstream_unavailable")
}

// errClientBody marks a payload this router could not parse: retrying it on
// another channel would fail identically, so the caller gets a 400 instead.
var errClientBody = fmt.Errorf("nebula: malformed client body")

// isCallerCancellation reports whether an attempt failed because the caller
// disconnected or abandoned the request rather than because of the upstream.
func isCallerCancellation(ctx context.Context, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if ctx != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return errors.Is(errCtx, context.Canceled) || errors.Is(errCtx, context.DeadlineExceeded)
		}
	}
	return false
}

// doUpstream sends one attempt to one channel, translating the payload when the
// channel speaks the Responses API. The body has already been through
// filterChatRequest in ServeChat, so only the model pin and the wire shape are
// left to apply here.
//
// A channel with several keys walks them in rotation: a key-level verdict (429
// quota/rate, 401 revoked) hands the same request to the next key of the same
// channel before the outer route retry ever sees a failure. The key actually
// used is returned so callers can log and mark it.
func doUpstream(ctx context.Context, ep Endpoint, r *http.Request, body []byte, upstreamModel string) (*http.Response, string, error) {
	path := "/chat/completions"
	payload, errPayload := rewriteModel(body, upstreamModel)
	if ep.UsesResponses() {
		path = "/responses"
		// Always ask for SSE: several of these gateways reject non-streaming
		// requests ("stream_required"), and the gateway can aggregate the
		// stream into one JSON body by itself.
		payload, errPayload = chatToResponses(body, upstreamModel, true)
	}
	if errPayload != nil {
		return nil, "", errClientBody
	}
	target := ep.BaseURL + path
	keys := keyPoolFor(ep).candidates()
	if len(keys) == 0 {
		keys = []string{""}
	}
	for i, key := range keys {
		// A channel with an egress pool pins this key to one proxy. A
		// transport failure benches that proxy and retries the same key once
		// on another one; the key itself is not blamed for a broken exit.
		for attempt := 0; attempt < 2; attempt++ {
			cl, proxyURL, errClient := endpointClient(ep, key)
			if errClient != nil {
				return nil, key, errClient
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
			if err != nil {
				return nil, key, err
			}
			for _, name := range forwardHeaders {
				if v := r.Header.Get(name); v != "" {
					req.Header.Set(name, v)
				}
			}
			if req.Header.Get("content-type") == "" {
				req.Header.Set("content-type", "application/json")
			}
			if key != "" {
				req.Header.Set("authorization", "Bearer "+key)
			}
			applyClientIdentity(req, ep)
			for k, v := range ep.Headers {
				if strings.TrimSpace(k) != "" {
					req.Header.Set(k, v)
				}
			}
			// Identity first: a compressed answer has to be unfolded before any parser
			// sees it, and several gateways choose brotli on their own initiative.
			if req.Header.Get("accept-encoding") == "" {
				req.Header.Set("accept-encoding", "identity")
			}
			res, errDo := cl.Do(req)
			if errDo != nil {
				reportEgressFailure(ep, key, proxyURL, errDo.Error())
				if proxyURL != "" && attempt == 0 {
					continue
				}
				return nil, key, errDo
			}
			reportEgressSuccess(ep, proxyURL)
			if errDecode := decodeUpstreamBody(res); errDecode != nil {
				_ = res.Body.Close()
				return nil, key, errDecode
			}
			if res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusUnauthorized {
				markKeyFailure(ep, key, res.StatusCode, res.Header)
				if i < len(keys)-1 {
					// Drop this key's answer and keep the request inside the same
					// channel; only the last key's reply reaches the route loop.
					_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 8*1024))
					_ = res.Body.Close()
					break
				}
				return res, key, nil
			}
			if res.StatusCode >= 200 && res.StatusCode < 300 {
				markKeySuccess(ep, key)
			}
			return res, key, nil
		}
	}
	return nil, "", fmt.Errorf("nebula: no usable key for %s", ep.Name)
}

// endpointClient resolves the HTTP client and, for pooled channels, the proxy
// URL that one attempt for key must go through.
func endpointClient(ep Endpoint, key string) (*http.Client, string, error) {
	if IsLoopbackBaseURL(ep.BaseURL) {
		return loopbackClient, "", nil
	}
	pool := egressPoolFor(ep)
	if pool == nil {
		return inference(), "", nil
	}
	entry, err := pool.pick(key)
	if err != nil {
		return nil, "", err
	}
	return entry.client, entry.url, nil
}

func reportEgressFailure(ep Endpoint, key, proxyURL, why string) {
	if proxyURL == "" {
		return
	}
	if pool := egressPoolFor(ep); pool != nil {
		pool.reportFailure(key, proxyURL, why)
	}
}

func reportEgressSuccess(ep Endpoint, proxyURL string) {
	if proxyURL == "" {
		return
	}
	if pool := egressPoolFor(ep); pool != nil {
		pool.reportSuccess("", proxyURL)
	}
}

// decodedBody reads through a decoder and closes both it and the raw stream.
type decodedBody struct {
	reader io.Reader
	dec    io.Closer
	raw    io.Closer
}

func (d *decodedBody) Read(p []byte) (int, error) { return d.reader.Read(p) }

func (d *decodedBody) Close() error {
	var err error
	if d.dec != nil {
		err = d.dec.Close()
	}
	if cerr := d.raw.Close(); err == nil {
		err = cerr
	}
	return err
}

// decodeUpstreamBody unfolds a compressed answer in place.
//
// Go's http client only decompresses gzip that it negotiated itself (it does not
// ask for brotli at all), so a gateway answering "Content-Encoding: br" handed
// its compressed bytes to the SSE parser and, on a non-streaming call, straight
// to the caller: valid HTTP, 200, and a body of binary that reads as "�D��9…".
// Asking for identity is the first defence; this is the second, for upstreams
// that compress regardless of what was asked.
func decodeUpstreamBody(res *http.Response) error {
	if res == nil || res.Body == nil {
		return nil
	}
	enc := strings.ToLower(strings.TrimSpace(res.Header.Get("Content-Encoding")))
	switch enc {
	case "", "identity":
		return nil
	case "br":
		res.Body = &decodedBody{reader: brotli.NewReader(res.Body), raw: res.Body}
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(res.Body)
		if err != nil {
			return fmt.Errorf("nebula: upstream gzip body: %w", err)
		}
		res.Body = &decodedBody{reader: zr, dec: zr, raw: res.Body}
	case "deflate":
		res.Body = &decodedBody{reader: flate.NewReader(res.Body), raw: res.Body}
	case "zstd":
		zr, err := zstd.NewReader(res.Body)
		if err != nil {
			return fmt.Errorf("nebula: upstream zstd body: %w", err)
		}
		closer := zr.IOReadCloser()
		res.Body = &decodedBody{reader: closer, dec: closer, raw: res.Body}
	default:
		return fmt.Errorf("nebula: unsupported upstream content-encoding %q", enc)
	}
	res.Header.Del("Content-Encoding")
	res.Header.Del("Content-Length")
	res.ContentLength = -1
	return nil
}

// relayResponses converts a Responses API answer back into the chat shape the
// caller asked for. Streaming answers are translated event by event; a
// non-streaming one is converted in place.
//
// If the conversion fails the raw body is passed through instead: a caller that
// gets a foreign but real answer can still read it, while an empty 502 would
// hide the upstream's own error message.
func relayResponses(w http.ResponseWriter, res *http.Response, r *http.Request, requestBody []byte, model string) int {
	stream := wantsStream(requestBody)
	for _, name := range []string{"cache-control", "x-request-id"} {
		if v := res.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	if stream {
		w.Header().Set("content-type", "text/event-stream")
		w.Header().Set("x-accel-buffering", "no")
		w.WriteHeader(res.StatusCode)
		streamResponsesToChat(w, res.Body, model, "")
		return res.StatusCode
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		writeError(w, http.StatusBadGateway, "nebula: read upstream body: "+err.Error(), "upstream_unavailable")
		return http.StatusBadGateway
	}
	// The channel was asked for SSE, so the usual answer here is a stream that
	// has to be folded into one object; a plain JSON body still works.
	var converted []byte
	var errConvert error
	if looksLikeSSE(raw) {
		converted, errConvert = aggregateResponsesSSE(bytes.NewReader(raw), model)
	} else {
		converted, errConvert = responsesToChat(raw, model)
	}
	if errConvert != nil {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write(raw)
		return res.StatusCode
	}
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(converted)
	return res.StatusCode
}

// serveChatSuccess writes a successful upstream answer in the shape the caller
// asked for: translated when the channel speaks Responses, verbatim otherwise.
func serveChatSuccess(w http.ResponseWriter, r *http.Request, requestBody []byte, res *http.Response, cand routeTarget, served Endpoint, view QuotaView) {
	health.markSuccess(cand.endpoint.ID)
	w.Header().Set("x-nebula-upstream", cand.endpoint.Name)
	w.Header().Set("x-nebula-model", cand.upstreamModel)
	w.Header().Set("x-nebula-wire", served.Wire())
	if cand.canonical != "" {
		// For nebula-allmodel this is the only way the caller learns which
		// model answered; for the per-model entry it repeats what was asked.
		w.Header().Set("x-nebula-canonical", cand.canonical)
	}
	w.Header().Set("x-nebula-quota", fmt.Sprintf("%d/%d", view.Used, view.Limit))
	if served.UsesResponses() {
		relayResponses(w, res, r, requestBody, cand.upstreamModel)
		return
	}
	copyResponse(w, res)
}

// suggestsResponsesWire reports whether an upstream refusal is the "this site
// only serves /v1/responses" one. It is a hint used for one retry, never a
// routing decision: the code paths that must be exact (health, quota, model
// selection) still key off status codes only.
// suggestsClientGate reports whether an upstream refused us for who we claim to
// be. These gateways answer 403 with code client_not_allowed and a list of the
// coding clients they do serve.
func suggestsClientGate(raw []byte) bool {
	s := strings.ToLower(string(raw))
	return strings.Contains(s, "client_not_allowed") ||
		(strings.Contains(s, "仅支持") && strings.Contains(s, "客户端"))
}

func suggestsResponsesWire(body []byte) bool {
	s := strings.ToLower(string(body))
	if !strings.Contains(s, "responses") {
		return false
	}
	for _, marker := range []string{
		"chat_completions_disabled",
		"/v1/responses",
		"wire_api",
		"only supports the responses",
		"exclusively serves the openai responses",
		"has been retired",
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// looksLikeSSE reports whether an upstream body is an event stream rather than
// a JSON document. The probe looks at the first non-space byte only: a JSON
// object starts with '{', and an SSE frame starts with a field name.
func looksLikeSSE(raw []byte) bool {
	for _, b := range raw {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '{', '[':
			return false
		default:
			return true
		}
	}
	return false
}

// copyResponse streams the upstream answer straight through: SSE chunks keep
// their timing, and a non-streaming JSON body is just one chunk.
func copyResponse(w http.ResponseWriter, res *http.Response) {
	for _, name := range []string{"content-type", "cache-control", "x-request-id"} {
		if v := res.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	if w.Header().Get("content-type") == "" {
		w.Header().Set("content-type", "application/json")
	}
	w.WriteHeader(res.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			if _, errW := w.Write(buf[:n]); errW != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

// Transient upstream 503 handling.
//
// Some gateways answer 503 with a body that says the
// provider pool is temporarily unavailable after retries while the model
// itself is healthy. Retrying the same channel a couple of times with a short
// backoff rides out that blip, and when the retries still fail the channel is
// recorded but not benched — the next request may try it again at once.
const (
	upstreamTransientRetries   = 2
	upstreamTransientRetryBase = 600 * time.Millisecond
)

func isTransientUpstreamStatus(status int) bool {
	return status == http.StatusServiceUnavailable
}

func isTransientHealthyModel(status int, body []byte) bool {
	if status != http.StatusServiceUnavailable {
		return false
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "model itself is healthy") ||
		strings.Contains(lower, "temporarily unavailable after retries")
}

func transientRetryDelay(attempt int) time.Duration {
	delay := upstreamTransientRetryBase
	for i := 1; i < attempt; i++ {
		delay *= 2
	}
	return delay
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func cooldownFor(status int) time.Duration {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		// A dead key or a revoked free tier: a real verdict on the channel, but
		// kept short — a 403 can also mean "this model is not on your plan",
		// which the next request for another model clears at once.
		return 3 * time.Minute
	case status == http.StatusTooManyRequests:
		return 30 * time.Second
	case status >= 500:
		return 30 * time.Second
	default:
		// 400/404/413/422 and everything else in the 4xx family describe the
		// request, not the channel: an oversized context or an unknown model
		// would fail on every upstream. Benching the channel for it is the
		// one-size-fits-all that takes a healthy upstream out of rotation for
		// five minutes because one caller sent a bad payload. Recorded, not
		// benched — markFailure keeps the last error visible.
		return 0
	}
}

// rewriteModel replaces the top-level model field and leaves every other field
// byte-identical, so provider-specific extensions survive the hop.
func rewriteModel(body []byte, upstream string) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(upstream)
	if err != nil {
		return nil, err
	}
	payload["model"] = raw
	return json.Marshal(payload)
}

func modelOf(body []byte) string {
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return ""
	}
	return strings.TrimSpace(probe.Model)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte(`{"error":"encode failed"}`)
	}
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// writeError emits the OpenAI error envelope every client already understands.
func writeError(w http.ResponseWriter, status int, message, code string) {
	body := map[string]any{"message": message, "type": "invalid_request_error"}
	if code != "" {
		body["code"] = code
	}
	writeJSON(w, status, map[string]any{"error": body})
}

func truncate(b []byte, n int) string {
	return truncateRunes(strings.TrimSpace(strings.ToValidUTF8(string(b), "")), n)
}

// truncateRunes cuts on a rune boundary. Cutting a []byte at an arbitrary
// offset can split a multi-byte character and leaves a trailing U+FFFD, which
// is how a readable Chinese error ended up looking like it was corrupted.
func truncateRunes(s string, n int) string {
	if n <= 0 || s == "" {
		return s
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// errorText renders one upstream error body as a single line for the panel.
//
// The body used to be pasted into JSON as-is. A binary body — a gzip stream,
// a protobuf frame, a mislabelled octet-stream — is invalid UTF-8 in almost
// every byte, and JSON encoding turns each bad byte into U+FFFD, so the panel
// showed a wall of "�" that no operator can act on. Non-text bodies are
// summarised instead: size, content type and the first bytes in hex, which is
// what you need to tell a gzip stream from a protobuf frame.
func errorText(raw []byte, contentType string) string {
	return displayBody(raw, contentType, 200)
}

// displayBody is errorText with a caller-chosen length; the probe card shows
// more of a body than a channel row does.
func displayBody(raw []byte, contentType string, limit int) string {
	if len(raw) == 0 {
		return ""
	}
	body := raw
	if len(raw) > 18 && raw[0] == 0x1f && raw[1] == 0x8b {
		if zr, err := gzip.NewReader(bytes.NewReader(raw)); err == nil {
			if plain, errRead := io.ReadAll(io.LimitReader(zr, 16*1024)); errRead == nil && len(plain) > 0 {
				body = plain
			}
			_ = zr.Close()
		}
	}
	if looksBinary(body) {
		head := body
		if len(head) > 12 {
			head = head[:12]
		}
		ct := strings.TrimSpace(contentType)
		if ct == "" {
			ct = "unknown"
		}
		return fmt.Sprintf("[非文本响应 %dB, content-type=%s, head=% x]", len(raw), ct, head)
	}
	return truncateRunes(strings.TrimSpace(strings.ToValidUTF8(string(body), "")), limit)
}

// looksBinary is a readability test, not a format test. A body is treated as
// binary when more than a fifth of it is not valid UTF-8, or when fewer than
// half of the runes are printable — a stray control character is normal in an
// error string, a third of the bytes being undecodable is not.
func looksBinary(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	total, printable, invalid := 0, 0, 0
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		i += size
		total++
		if r == utf8.RuneError && size == 1 {
			invalid++
			continue
		}
		if r == 0 {
			continue
		}
		if unicode.IsPrint(r) || r == '\n' || r == '\r' || r == '\t' {
			printable++
		}
	}
	if total == 0 {
		return false
	}
	if invalid*100 >= total*20 {
		return true
	}
	return printable*100 < total*50
}

// ProbeResult is one click of the panel's probe button.
type ProbeResult struct {
	OK        bool   `json:"ok"`
	Status    int    `json:"status"`
	LatencyMS int64  `json:"latency_ms"`
	Models    int    `json:"models"`
	Body      string `json:"body"`
	Error     string `json:"error,omitempty"`
	At        string `json:"at"`
	Cooldown  int    `json:"cooldown"`
}

// Probe asks one entry for its model list. A 200 that lists models is the only
// proof that both the URL and the key work.
func Probe(ctx context.Context, id string) ProbeResult {
	var ep *Endpoint
	for _, e := range LoadEndpoints() {
		if e.ID == id {
			copy := e
			ep = &copy
			break
		}
	}
	if ep == nil {
		return ProbeResult{Error: "endpoint not found", At: time.Now().Format("15:04:05")}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.BaseURL+"/models", nil)
	if err != nil {
		return ProbeResult{Error: err.Error(), At: time.Now().Format("15:04:05")}
	}
	key := liveKeyFor(*ep)
	if key != "" {
		req.Header.Set("authorization", "Bearer "+key)
	}
	applyClientIdentity(req, *ep)
	for k, v := range ep.Headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("accept-encoding") == "" {
		req.Header.Set("accept-encoding", "identity")
	}
	cl, proxyURL, errClient := endpointClient(*ep, key)
	if errClient != nil {
		return ProbeResult{Error: errClient.Error(), At: time.Now().Format("15:04:05")}
	}
	start := time.Now()
	res, err := cl.Do(req)
	elapsed := time.Since(start)
	if err != nil {
		reportEgressFailure(*ep, key, proxyURL, err.Error())
		if !isCallerCancellation(ctx, err) {
			health.markFailure(ep.ID, err.Error(), 0, 20*time.Second)
		}
		return ProbeResult{Error: err.Error(), LatencyMS: elapsed.Milliseconds(), At: time.Now().Format("15:04:05")}
	}
	reportEgressSuccess(*ep, proxyURL)
	defer func() { _ = res.Body.Close() }()
	if errDecode := decodeUpstreamBody(res); errDecode != nil {
		return ProbeResult{Error: errDecode.Error(), LatencyMS: elapsed.Milliseconds(), At: time.Now().Format("15:04:05")}
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 8*1024))
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		health.markSuccess(ep.ID)
	} else {
		health.markFailure(ep.ID, errorText(raw, res.Header.Get("content-type")), res.StatusCode, cooldownFor(res.StatusCode))
	}
	count := 0
	var listed struct {
		Data []json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &listed) == nil {
		count = len(listed.Data)
	}
	return ProbeResult{
		OK:        res.StatusCode >= 200 && res.StatusCode < 300,
		Status:    res.StatusCode,
		LatencyMS: elapsed.Milliseconds(),
		Models:    count,
		Body:      displayBody(raw, res.Header.Get("content-type"), 600),
		At:        time.Now().Format("15:04:05"),
		Cooldown:  int(health.cooling(ep.ID).Seconds()),
	}
}

// DiscoverModels asks one channel for its model catalogue and returns the ids
// it advertises in upstream form. Nothing is stored: the panel decides.
func DiscoverModels(ctx context.Context, id string) ([]string, ProbeResult) {
	var ep *Endpoint
	for _, e := range LoadEndpoints() {
		if e.ID == strings.TrimSpace(id) {
			copy := e
			ep = &copy
			break
		}
	}
	if ep == nil {
		return nil, ProbeResult{Error: "endpoint not found", At: time.Now().Format("15:04:05")}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.BaseURL+"/models", nil)
	if err != nil {
		return nil, ProbeResult{Error: err.Error(), At: time.Now().Format("15:04:05")}
	}
	key := liveKeyFor(*ep)
	if key != "" {
		req.Header.Set("authorization", "Bearer "+key)
	}
	applyClientIdentity(req, *ep)
	for k, v := range ep.Headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}
	if req.Header.Get("accept-encoding") == "" {
		req.Header.Set("accept-encoding", "identity")
	}
	cl, proxyURL, errClient := endpointClient(*ep, key)
	if errClient != nil {
		return nil, ProbeResult{Error: errClient.Error(), At: time.Now().Format("15:04:05")}
	}
	start := time.Now()
	res, err := cl.Do(req)
	elapsed := time.Since(start)
	if err != nil {
		reportEgressFailure(*ep, key, proxyURL, err.Error())
		if !isCallerCancellation(ctx, err) {
			health.markFailure(ep.ID, err.Error(), 0, 20*time.Second)
		}
		return nil, ProbeResult{Error: err.Error(), LatencyMS: elapsed.Milliseconds(), At: time.Now().Format("15:04:05")}
	}
	reportEgressSuccess(*ep, proxyURL)
	defer func() { _ = res.Body.Close() }()
	if errDecode := decodeUpstreamBody(res); errDecode != nil {
		return nil, ProbeResult{Error: errDecode.Error(), LatencyMS: elapsed.Milliseconds(), At: time.Now().Format("15:04:05")}
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	ok := res.StatusCode >= 200 && res.StatusCode < 300
	if ok {
		health.markSuccess(ep.ID)
	} else {
		health.markFailure(ep.ID, errorText(raw, res.Header.Get("content-type")), res.StatusCode, cooldownFor(res.StatusCode))
	}
	var listed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	ids := make([]string, 0, 32)
	if json.Unmarshal(raw, &listed) == nil {
		for _, row := range listed.Data {
			if v := strings.TrimSpace(row.ID); v != "" {
				ids = appendUnique(ids, v)
			}
		}
	}
	return ids, ProbeResult{
		OK:        ok,
		Status:    res.StatusCode,
		LatencyMS: elapsed.Milliseconds(),
		Models:    len(ids),
		Body:      displayBody(raw, res.Header.Get("content-type"), 600),
		At:        time.Now().Format("15:04:05"),
		Cooldown:  int(health.cooling(ep.ID).Seconds()),
	}
}

// RetryAfterHint returns the smallest bench remaining across the pool, for the
// panel's "why is nothing answering" line.
func RetryAfterHint() int {
	list := LoadEndpoints()
	smallest := 0
	for _, e := range list {
		if d := health.cooling(e.ID); d > 0 {
			sec := int(d.Seconds()) + 1
			if smallest == 0 || sec < smallest {
				smallest = sec
			}
		}
	}
	return smallest
}
