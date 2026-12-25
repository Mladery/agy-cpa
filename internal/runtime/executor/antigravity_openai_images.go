package executor

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// antigravityOpenAIImageSourceFormat matches the images endpoint handler type
// ("openai-image") used by ExecuteImageWithAuthManager.
const antigravityOpenAIImageSourceFormat = "openai-image"

type antigravityImageResult struct {
	MimeType string
	B64JSON  string
}

// isAntigravityOpenAIImageRequest reports whether opts describe an
// /v1/images/generations or /v1/images/edits request routed to this executor.
func isAntigravityOpenAIImageRequest(opts cliproxyexecutor.Options) bool {
	if !strings.EqualFold(strings.TrimSpace(opts.SourceFormat.String()), antigravityOpenAIImageSourceFormat) {
		return false
	}
	return codexIsImagesEndpointPath(helps.PayloadRequestPath(opts))
}

// executeAntigravityOpenAIImage handles /v1/images/generations for native
// Gemini image models (e.g. gemini-3.1-flash-image). The prompt is sent as a
// plain generateContent request to the Antigravity backend (image models
// return images natively), and the inlineData parts of the response are
// translated into the OpenAI images API format.
func (e *AntigravityExecutor) executeAntigravityOpenAIImage(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName

	if inCooldown, remaining, errCooldown := antigravityIsInShortCooldownRequired(ctx, auth, baseModel, time.Now()); errCooldown != nil {
		return resp, homeKVUnavailableStatusErr(errCooldown)
	} else if inCooldown && !antigravityShouldBypassShortCooldown(ctx, e.cfg) {
		log.Debugf("antigravity executor: auth %s in short cooldown for model %s (%s remaining), returning 429 to switch auth", auth.ID, baseModel, remaining)
		d := remaining
		return resp, statusErr{code: http.StatusTooManyRequests, msg: fmt.Sprintf("auth in short cooldown, %s remaining", remaining), retryAfter: &d}
	}
	modelFamily := antigravityModelFamily(baseModel)
	if tripped, remaining := antigravityIsCredentialBreakerTripped(ctx, auth, modelFamily, time.Now()); tripped {
		d := remaining
		log.Debugf("antigravity executor: auth %s breaker-tripped for %s family (%s remaining), returning 429 to switch auth", auth.ID, modelFamily, remaining)
		return resp, statusErr{code: http.StatusTooManyRequests, msg: fmt.Sprintf("auth %s breaker-tripped for %s family (quota at threshold), retry after %s", auth.ID, modelFamily, remaining), retryAfter: &d}
	}
	if banned, remaining, errBan := antigravityIsCredentialFamilyBanned(ctx, auth, modelFamily, time.Now()); errBan != nil {
		return resp, homeKVUnavailableStatusErr(errBan)
	} else if banned {
		d := remaining
		log.Debugf("antigravity executor: auth %s quota-banned for %s family (%s remaining), returning 429 to switch auth", auth.ID, modelFamily, remaining)
		return resp, statusErr{code: http.StatusTooManyRequests, msg: fmt.Sprintf("auth %s quota-banned for %s family, %s remaining", auth.ID, modelFamily, remaining), retryAfter: &d}
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	payload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		payload = opts.OriginalRequest
	}
	prompt := strings.TrimSpace(gjson.GetBytes(payload, "prompt").String())
	if prompt == "" {
		return resp, statusErr{code: http.StatusBadRequest, msg: "Invalid request: prompt is required"}
	}
	responseFormat := antigravityImagesResponseFormat(gjson.GetBytes(payload, "response_format").String())
	n := gjson.GetBytes(payload, "n").Int()
	if n < 1 {
		n = 1
	}
	if n > 4 {
		n = 4
	}

	token, updatedAuth, errToken := e.ensureAccessToken(ctx, auth)
	if errToken != nil {
		return resp, errToken
	}
	if updatedAuth != nil {
		auth = updatedAuth
		reporter.UpdateAccessTokenFingerprint(auth)
	}

	requestPayload := buildAntigravityImageGeminiRequest(prompt)

	httpClient := newAntigravityHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)

	var allImages []antigravityImageResult
	var revisedPrompt string
	var upstreamHeaders http.Header
	for i := int64(0); i < n; i++ {
		images, revised, headers, errGen := e.antigravityImageGenerateOnce(ctx, auth, token, baseModel, requestPayload, opts, req, reporter, httpClient)
		if errGen != nil {
			return resp, errGen
		}
		allImages = append(allImages, images...)
		if revisedPrompt == "" {
			revisedPrompt = revised
		}
		if upstreamHeaders == nil {
			upstreamHeaders = headers
		}
	}

	out := buildAntigravityImagesAPIResponse(allImages, revisedPrompt, responseFormat)
	reporter.EnsurePublished(ctx)
	return cliproxyexecutor.Response{Payload: out, Headers: upstreamHeaders}, nil
}

// antigravityImageGenerateOnce performs a single upstream image generation
// call with base-URL fallback and returns the collected inlineData images.
func (e *AntigravityExecutor) antigravityImageGenerateOnce(ctx context.Context, auth *cliproxyauth.Auth, token, baseModel string, requestPayload []byte, opts cliproxyexecutor.Options, req cliproxyexecutor.Request, reporter *helps.UsageReporter, httpClient *http.Client) ([]antigravityImageResult, string, http.Header, error) {
	baseURLs := antigravityBaseURLFallbackOrder(auth)

	var lastStatus int
	var lastBody []byte
	var lastErr error

	// Pin an exclusive egress node for this credential (IP isolation), like the
	// chat path, so a blocked node can be kicked instead of poisoning requests.
	pinnedNode := pinEgressNode(ctx, e.cfg, httpClient, auth.ID)
	if pinnedNode != "" {
		httpClient.CloseIdleConnections()
	}

	for idx, baseURL := range baseURLs {
		httpReq, errReq := e.buildRequest(ctx, auth, token, baseModel, requestPayload, true, opts.Alt, baseURL, helps.DerivedAntigravitySessionID(opts.Metadata, req.Metadata))
		if errReq != nil {
			return nil, "", nil, errReq
		}

		httpResp, errDo := httpClient.Do(httpReq)
		if errDo != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errDo)
			if errCtx := ctx.Err(); errCtx != nil {
				return nil, "", nil, errCtx
			}
			egressFailure(ctx, e.cfg, auth, pinnedNode, egressFailTransport, errDo.Error())
			lastStatus = 0
			lastBody = nil
			lastErr = errDo
			if idx+1 < len(baseURLs) {
				log.Debugf("antigravity executor: request error on base url %s, retrying with fallback base url: %s", baseURL, baseURLs[idx+1])
				continue
			}
			return nil, "", nil, errDo
		}
		helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
		if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
			bodyBytes, errRead := io.ReadAll(httpResp.Body)
			_ = httpResp.Body.Close()
			if errRead != nil {
				helps.RecordAPIResponseError(ctx, e.cfg, errRead)
				lastStatus = 0
				lastBody = nil
				lastErr = errRead
				if idx+1 < len(baseURLs) {
					continue
				}
				return nil, "", nil, errRead
			}
			helps.AppendAPIResponseChunk(ctx, e.cfg, bodyBytes)
			// Like the chat path: a 403 with a JSON body (other than location
			// blocks) usually means the credential itself is dead; location
			// blocks and HTML edge/WAF blocks are exit-IP problems — kick the
			// node instead of disabling the auth file.
			edgeBlocked := antigravity403IsEdgeBlocked(httpResp.StatusCode, bodyBytes)
			locationBlocked := antigravityIsLocationBlocked(httpResp.StatusCode, bodyBytes)
			if httpResp.StatusCode == http.StatusForbidden && !locationBlocked && !edgeBlocked {
				markAntigravityCredential403Disabled(auth, bodyBytes)
			}
			switch {
			case locationBlocked:
				egressFailure(ctx, e.cfg, auth, pinnedNode, egressFailGeo, egressDetail(string(bodyBytes)))
			case edgeBlocked:
				egressFailure(ctx, e.cfg, auth, pinnedNode, egressFailEdge, egressDetail(string(bodyBytes)))
			}
			lastStatus = httpResp.StatusCode
			lastBody = append([]byte(nil), bodyBytes...)
			lastErr = nil
			if httpResp.StatusCode == http.StatusTooManyRequests && idx+1 < len(baseURLs) {
				log.Debugf("antigravity executor: rate limited on base url %s, retrying with fallback base url: %s", baseURL, baseURLs[idx+1])
				continue
			}
			if locationBlocked {
				return nil, "", nil, newAntigravityGeoBlockedStatusErr(httpResp.StatusCode, bodyBytes)
			}
			return nil, "", nil, newAntigravityStatusErr(httpResp.StatusCode, bodyBytes)
		}

		images, revisedPrompt, errCollect := collectAntigravityImageParts(httpResp.Body)
		_ = httpResp.Body.Close()
		if errCollect != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errCollect)
			lastStatus = 0
			lastBody = nil
			lastErr = errCollect
			if idx+1 < len(baseURLs) {
				continue
			}
			return nil, "", nil, errCollect
		}
		if len(images) == 0 {
			lastStatus = http.StatusOK
			lastBody = nil
			lastErr = statusErr{code: http.StatusBadGateway, msg: fmt.Sprintf("antigravity executor: model %s returned no image data", baseModel)}
			if idx+1 < len(baseURLs) {
				continue
			}
			return nil, "", nil, lastErr
		}
		return images, revisedPrompt, httpResp.Header.Clone(), nil
	}

	switch {
	case lastStatus != 0:
		if antigravityIsLocationBlocked(lastStatus, lastBody) {
			return nil, "", nil, newAntigravityGeoBlockedStatusErr(lastStatus, lastBody)
		}
		return nil, "", nil, newAntigravityStatusErr(lastStatus, lastBody)
	case lastErr != nil:
		return nil, "", nil, lastErr
	default:
		return nil, "", nil, statusErr{code: http.StatusServiceUnavailable, msg: "antigravity executor: no base url available"}
	}
}

// executeAntigravityOpenAIImageStream implements the streaming images path by
// running the non-stream execution and emitting a single SSE frame with the
// completed OpenAI images response.
func (e *AntigravityExecutor) executeAntigravityOpenAIImageStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	resp, err := e.executeAntigravityOpenAIImage(ctx, auth, req, opts)
	if err != nil {
		return nil, err
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: codexBuildSSEFrame("", resp.Payload)}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Headers: resp.Headers, Chunks: chunks}, nil
}

// buildAntigravityImageGeminiRequest builds the generateContent request shape
// the Antigravity backend expects for native image models. The backend proto
// does not accept imageConfig (aspectRatio/numberOfImages), so size is not
// mapped and n>1 is implemented as sequential upstream calls.
func buildAntigravityImageGeminiRequest(prompt string) []byte {
	req := []byte(`{"project":"","request":{"contents":[{"role":"user","parts":[{"text":""}]}],"generationConfig":{"maxOutputTokens":2048},"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":"OFF"},{"category":"HARM_CATEGORY_HATE_SPEECH","threshold":"OFF"},{"category":"HARM_CATEGORY_SEXUALLY_EXPLICIT","threshold":"OFF"},{"category":"HARM_CATEGORY_DANGEROUS_CONTENT","threshold":"OFF"},{"category":"HARM_CATEGORY_CIVIC_INTEGRITY","threshold":"BLOCK_NONE"}]},"model":""}`)
	req, _ = sjson.SetBytes(req, "request.contents.0.parts.0.text", prompt)
	return req
}

// antigravityImagesResponseFormat normalizes response_format to b64_json
// unless the client explicitly asked for url.
func antigravityImagesResponseFormat(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "url") {
		return "url"
	}
	return "b64_json"
}

// collectAntigravityImageParts reads the SSE stream of a Gemini image model
// response and extracts inlineData (image) parts plus the first text part as
// a revised prompt.
func collectAntigravityImageParts(body io.Reader) ([]antigravityImageResult, string, error) {
	var images []antigravityImageResult
	revisedPrompt := ""
	scanner := bufio.NewScanner(body)
	scanner.Buffer(nil, streamScannerBuffer)
	for scanner.Scan() {
		payload := helps.JSONPayload(scanner.Bytes())
		if payload == nil {
			continue
		}
		parts := gjson.GetBytes(payload, "response.candidates.0.content.parts")
		if !parts.IsArray() {
			continue
		}
		for _, part := range parts.Array() {
			if inline := part.Get("inlineData"); inline.Exists() {
				data := strings.TrimSpace(inline.Get("data").String())
				if data == "" {
					continue
				}
				mimeType := strings.TrimSpace(inline.Get("mimeType").String())
				if mimeType == "" {
					mimeType = "image/png"
				}
				images = append(images, antigravityImageResult{MimeType: mimeType, B64JSON: data})
			}
			if revisedPrompt == "" {
				if t := strings.TrimSpace(part.Get("text").String()); t != "" {
					revisedPrompt = t
				}
			}
		}
	}
	if errScan := scanner.Err(); errScan != nil {
		return images, revisedPrompt, errScan
	}
	return images, revisedPrompt, nil
}

// buildAntigravityImagesAPIResponse builds the OpenAI images API response
// ({created, data:[{b64_json|url, revised_prompt}]}) from collected images.
func buildAntigravityImagesAPIResponse(images []antigravityImageResult, revisedPrompt, responseFormat string) []byte {
	out := []byte(`{"created":0,"data":[]}`)
	out, _ = sjson.SetBytes(out, "created", time.Now().Unix())
	for _, img := range images {
		item := []byte(`{}`)
		if responseFormat == "url" {
			item, _ = sjson.SetBytes(item, "url", "data:"+img.MimeType+";base64,"+img.B64JSON)
		} else {
			item, _ = sjson.SetBytes(item, "b64_json", img.B64JSON)
		}
		if revisedPrompt != "" {
			item, _ = sjson.SetBytes(item, "revised_prompt", revisedPrompt)
		}
		out, _ = sjson.SetRawBytes(out, "data.-1", item)
	}
	return out
}
