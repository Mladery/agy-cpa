package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	homekv "github.com/router-for-me/CLIProxyAPI/v7/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"golang.org/x/sync/singleflight"
)

type antigravity429Category string

type antigravityCreditsFailureState struct {
	PermanentlyDisabled      bool
	ExplicitBalanceExhausted bool
}

type antigravity429DecisionKind string

const (
	antigravity429Unknown                         antigravity429Category     = "unknown"
	antigravity429RateLimited                     antigravity429Category     = "rate_limited"
	antigravity429QuotaExhausted                  antigravity429Category     = "quota_exhausted"
	antigravity429SoftRateLimit                   antigravity429Category     = "soft_rate_limit"
	antigravity429DecisionSoftRetry               antigravity429DecisionKind = "soft_retry"
	antigravity429DecisionInstantRetrySameAuth    antigravity429DecisionKind = "instant_retry_same_auth"
	antigravity429DecisionShortCooldownSwitchAuth antigravity429DecisionKind = "short_cooldown_switch_auth"
	antigravity429DecisionFullQuotaExhausted      antigravity429DecisionKind = "full_quota_exhausted"
)

type antigravity429Decision struct {
	kind       antigravity429DecisionKind
	retryAfter *time.Duration
	reason     string
}

var (
	randSource                        = rand.New(rand.NewSource(time.Now().UnixNano()))
	randSourceMutex                   sync.Mutex
	antigravityCreditsFailureByAuth   sync.Map
	antigravityShortCooldownByAuth    sync.Map
	antigravityCreditsBalanceByAuth   sync.Map // auth.ID → antigravityCreditsBalance
	antigravityCreditsHintRefreshByID sync.Map // auth.ID → *antigravityCreditsHintRefreshState
	antigravityQuotaBanByAuthFamily   sync.Map // key authID|family|qb → banUntil time.Time
	antigravityRefreshGroup           singleflight.Group
	antigravityQuotaExhaustedKeywords = []string{
		"quota_exhausted",
		"quota exhausted",
		"resource has been exhausted",
	}
)

type antigravityKVClient interface {
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVSet(ctx context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error)
	KVSetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error)
	KVDel(ctx context.Context, keys ...string) (int64, error)
}

var currentAntigravityKVClient = func() (antigravityKVClient, bool, error) {
	return homekv.CurrentKVClient()
}

type antigravityCreditsBalance struct {
	CreditAmount    float64
	MinCreditAmount float64
	PaidTierID      string
	Known           bool
}

type antigravityCreditsHintRefreshState struct {
	mu          sync.Mutex
	lastAttempt time.Time
}

type antigravityTokenRefreshData struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
}

func antigravityAuthHasCredits(auth *cliproxyauth.Auth) bool {
	ok, err := antigravityAuthHasCreditsRequired(context.Background(), auth)
	if err != nil {
		log.Errorf("antigravity executor: home kv credits check error: %v", err)
		return false
	}
	return ok
}

func antigravityAuthHasCreditsRequired(ctx context.Context, auth *cliproxyauth.Auth) (bool, error) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return false, nil
	}
	authID := strings.TrimSpace(auth.ID)
	if hint, ok, errHint := cliproxyauth.GetAntigravityCreditsHintRequired(ctx, authID); errHint != nil {
		return false, errHint
	} else if ok && hint.Known {
		return hint.Available, nil
	}

	client, homeMode, errClient := currentAntigravityKVClient()
	if homeMode {
		if errClient != nil {
			return false, errClient
		}
		raw, found, errBalance := client.KVGet(ctx, antigravityCreditsBalanceKey(authID))
		if errBalance != nil {
			return false, errBalance
		}
		if !found {
			return true, nil
		}
		var homeBalance antigravityCreditsBalance
		if errUnmarshal := json.Unmarshal(raw, &homeBalance); errUnmarshal != nil {
			return false, errUnmarshal
		}
		return antigravityCreditsBalanceAvailable(authID, homeBalance), nil
	}

	val, ok := antigravityCreditsBalanceByAuth.Load(authID)
	if !ok {
		return true, nil // optimistic: assume credits available when balance unknown
	}
	bal, valid := val.(antigravityCreditsBalance)
	if !valid {
		antigravityCreditsBalanceByAuth.Delete(authID)
		return false, nil
	}
	return antigravityCreditsBalanceAvailable(authID, bal), nil
}

func antigravityCreditsBalanceAvailable(authID string, bal antigravityCreditsBalance) bool {
	if !bal.Known {
		return false
	}
	available := bal.CreditAmount >= bal.MinCreditAmount
	cliproxyauth.SetAntigravityCreditsHint(strings.TrimSpace(authID), cliproxyauth.AntigravityCreditsHint{
		Known:           true,
		Available:       available,
		CreditAmount:    bal.CreditAmount,
		MinCreditAmount: bal.MinCreditAmount,
		PaidTierID:      bal.PaidTierID,
		UpdatedAt:       time.Now(),
	})
	return available
}

// parseMetaFloat extracts a float64 from auth.Metadata (handles string and numeric types).
func parseMetaFloat(metadata map[string]any, key string) (float64, bool) {
	v, ok := metadata[key]
	if !ok {
		return 0, false
	}
	switch typed := v.(type) {
	case float64:
		return typed, true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint64:
		return float64(typed), true
	case json.Number:
		if f, err := typed.Float64(); err == nil {
			return f, true
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(typed), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}
func injectEnabledCreditTypes(payload []byte) []byte {
	if len(payload) == 0 {
		return nil
	}
	if !gjson.ValidBytes(payload) {
		return nil
	}
	updated, err := sjson.SetRawBytes(payload, "enabledCreditTypes", []byte(`["GOOGLE_ONE_AI"]`))
	if err != nil {
		return nil
	}
	return updated
}

func classifyAntigravity429(body []byte) antigravity429Category {
	switch decideAntigravity429(body).kind {
	case antigravity429DecisionInstantRetrySameAuth, antigravity429DecisionShortCooldownSwitchAuth:
		return antigravity429RateLimited
	case antigravity429DecisionFullQuotaExhausted:
		return antigravity429QuotaExhausted
	case antigravity429DecisionSoftRetry:
		return antigravity429SoftRateLimit
	default:
		return antigravity429Unknown
	}
}

func decideAntigravity429(body []byte) antigravity429Decision {
	decision := antigravity429Decision{kind: antigravity429DecisionSoftRetry}
	if len(body) == 0 {
		return decision
	}

	if retryAfter, parseErr := helps.ParseRetryDelay(body); parseErr == nil && retryAfter != nil {
		decision.retryAfter = retryAfter
	}

	// Keyword-based quota exhaustion (e.g. "Resource has been exhausted",
	// "quota_exhausted", "quota exhausted"). This catches upstream 429s that
	// signal a spent quota without a precise RESOURCE_EXHAUSTED status or an
	// ErrorInfo reason, and routes them to the 5h per-family credential ban.
	// It runs before the status check so a mismatched status field cannot
	// downgrade the decision to a soft retry.
	lowerBody := strings.ToLower(string(body))
	for _, keyword := range antigravityQuotaExhaustedKeywords {
		if strings.Contains(lowerBody, keyword) {
			decision.kind = antigravity429DecisionFullQuotaExhausted
			decision.reason = "quota_exhausted"
			return decision
		}
	}

	status := strings.TrimSpace(gjson.GetBytes(body, "error.status").String())
	if !strings.EqualFold(status, "RESOURCE_EXHAUSTED") {
		return decision
	}

	details := gjson.GetBytes(body, "error.details")
	if details.Exists() && details.IsArray() {
		for _, detail := range details.Array() {
			if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
				continue
			}
			reason := strings.TrimSpace(detail.Get("reason").String())
			decision.reason = reason
			switch {
			case strings.EqualFold(reason, "QUOTA_EXHAUSTED"):
				decision.kind = antigravity429DecisionFullQuotaExhausted
				return decision
			case strings.EqualFold(reason, "RATE_LIMIT_EXCEEDED"):
				if decision.retryAfter == nil {
					decision.kind = antigravity429DecisionSoftRetry
					return decision
				}
				switch {
				case *decision.retryAfter < antigravityInstantRetryThreshold:
					decision.kind = antigravity429DecisionInstantRetrySameAuth
				case *decision.retryAfter < antigravityShortQuotaCooldownThreshold:
					decision.kind = antigravity429DecisionShortCooldownSwitchAuth
				default:
					decision.kind = antigravity429DecisionFullQuotaExhausted
				}
				return decision
			}
		}
	}

	decision.kind = antigravity429DecisionSoftRetry
	return decision
}

func antigravityCreditsRetryEnabled(cfg *config.Config) bool {
	return cfg != nil && cfg.QuotaExceeded.AntigravityCredits
}

func clearAntigravityCreditsFailureState(auth *cliproxyauth.Auth) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return
	}
	antigravityCreditsFailureByAuth.Delete(strings.TrimSpace(auth.ID))
}
func markAntigravityCreditsPermanentlyDisabled(auth *cliproxyauth.Auth) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return
	}
	authID := strings.TrimSpace(auth.ID)
	state := antigravityCreditsFailureState{
		PermanentlyDisabled:      true,
		ExplicitBalanceExhausted: true,
	}
	antigravityCreditsFailureByAuth.Store(authID, state)
	bal := antigravityCreditsBalance{
		CreditAmount:    0,
		MinCreditAmount: 1,
		Known:           true,
	}
	storeAntigravityCreditsBalanceBestEffort(authID, bal)
	cliproxyauth.SetAntigravityCreditsHint(authID, cliproxyauth.AntigravityCreditsHint{
		Known:           true,
		Available:       false,
		CreditAmount:    0,
		MinCreditAmount: 1,
		UpdatedAt:       time.Now(),
	})
}

func clearAntigravityCreditsPermanentlyDisabled(auth *cliproxyauth.Auth) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return
	}
	antigravityCreditsFailureByAuth.Delete(strings.TrimSpace(auth.ID))
}

func antigravityHasExplicitCreditsBalanceExhaustedReason(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	details := gjson.GetBytes(body, "error.details")
	if !details.Exists() || !details.IsArray() {
		return false
	}
	for _, detail := range details.Array() {
		if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		reason := strings.TrimSpace(detail.Get("reason").String())
		if strings.EqualFold(reason, "INSUFFICIENT_G1_CREDITS_BALANCE") {
			return true
		}
	}
	return false
}

func newAntigravityStatusErr(statusCode int, body []byte) statusErr {
	err := statusErr{code: statusCode, msg: string(body)}
	if statusCode == http.StatusTooManyRequests {
		if retryAfter, parseErr := helps.ParseRetryDelay(body); parseErr == nil && retryAfter != nil {
			err.retryAfter = retryAfter
		}
	}
	return err
}

// newAntigravityGeoBlockedStatusErr flags a rejection the executor has already
// attributed to the exit node (region gate or edge block). The wire status is
// often a 400, which the conductor would otherwise treat as a final answer; the
// flag lets the credential-retry rounds proceed instead.
func newAntigravityGeoBlockedStatusErr(statusCode int, body []byte) statusErr {
	err := newAntigravityStatusErr(statusCode, body)
	err.geoBlocked = true
	return err
}
func (e *AntigravityExecutor) maybeRefreshAntigravityCreditsHint(ctx context.Context, auth *cliproxyauth.Auth, accessToken string) {
	if e == nil || auth == nil || !antigravityCreditsRetryEnabled(e.cfg) {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" {
		return
	}
	if hint, ok := cliproxyauth.GetAntigravityCreditsHint(authID); ok && hint.Known {
		return
	}
	if strings.TrimSpace(accessToken) == "" {
		accessToken = metaStringValue(auth.Metadata, "access_token")
	}
	if strings.TrimSpace(accessToken) == "" {
		return
	}

	if client, homeMode, errClient := currentAntigravityKVClient(); homeMode {
		if errClient != nil {
			log.Errorf("antigravity executor: home kv best-effort refresh lock failed prefix=cpa:antigravity:*: %v", errClient)
			return
		}
		written, errSetNX := client.KVSetNX(context.Background(), antigravityCreditsRefreshLockKey(authID), []byte("1"), antigravityCreditsHintRefreshInterval)
		if errSetNX != nil {
			log.Errorf("antigravity executor: home kv best-effort refresh lock failed prefix=cpa:antigravity:*: %v", errSetNX)
			return
		}
		if !written {
			return
		}
		refreshCtx := context.Background()
		if ctx != nil {
			if rt, ok := ctx.Value("cliproxy.roundtripper").(http.RoundTripper); ok && rt != nil {
				refreshCtx = context.WithValue(refreshCtx, "cliproxy.roundtripper", rt)
			}
		}
		refreshCtx, cancel := context.WithTimeout(refreshCtx, antigravityCreditsHintRefreshTimeout)
		authCopy := auth.Clone()
		go func(auth *cliproxyauth.Auth, token string) {
			defer cancel()
			e.updateAntigravityCreditsBalance(refreshCtx, auth, token)
		}(authCopy, accessToken)
		return
	}

	state := &antigravityCreditsHintRefreshState{}
	if existing, loaded := antigravityCreditsHintRefreshByID.LoadOrStore(authID, state); loaded {
		if cast, ok := existing.(*antigravityCreditsHintRefreshState); ok && cast != nil {
			state = cast
		} else {
			antigravityCreditsHintRefreshByID.Delete(authID)
			antigravityCreditsHintRefreshByID.Store(authID, state)
		}
	}

	now := time.Now()
	if !state.mu.TryLock() {
		return
	}
	if !state.lastAttempt.IsZero() && now.Sub(state.lastAttempt) < antigravityCreditsHintRefreshInterval {
		state.mu.Unlock()
		return
	}
	state.lastAttempt = now

	refreshCtx := context.Background()
	if ctx != nil {
		if rt, ok := ctx.Value("cliproxy.roundtripper").(http.RoundTripper); ok && rt != nil {
			refreshCtx = context.WithValue(refreshCtx, "cliproxy.roundtripper", rt)
		}
	}
	refreshCtx, cancel := context.WithTimeout(refreshCtx, antigravityCreditsHintRefreshTimeout)
	authCopy := auth.Clone()

	go func(state *antigravityCreditsHintRefreshState, auth *cliproxyauth.Auth, token string) {
		defer cancel()
		defer state.mu.Unlock()
		e.updateAntigravityCreditsBalance(refreshCtx, auth, token)
	}(state, authCopy, accessToken)
}

func (e *AntigravityExecutor) updateAntigravityCreditsBalance(ctx context.Context, auth *cliproxyauth.Auth, accessToken string) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return
	}
	token := strings.TrimSpace(accessToken)
	if token == "" {
		token = metaStringValue(auth.Metadata, "access_token")
	}
	if token == "" {
		return
	}

	userAgent := resolveUserAgent(auth)
	loadReqBody, errMarshal := json.Marshal(map[string]any{
		"metadata": map[string]string{
			"ideType": "ANTIGRAVITY",
		},
	})
	if errMarshal != nil {
		log.Debugf("antigravity executor: marshal loadCodeAssist request error: %v", errMarshal)
		return
	}
	baseURL := antigravityLoadCodeAssistBaseURL(auth)
	endpointURL := strings.TrimSuffix(baseURL, "/") + "/v1internal:loadCodeAssist"
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(loadReqBody))
	if errReq != nil {
		log.Debugf("antigravity executor: create loadCodeAssist request error: %v", errReq)
		return
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", userAgent)

	httpClient := newAntigravityHTTPClient(ctx, e.cfg, auth, 0)
	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		log.Debugf("antigravity executor: loadCodeAssist request error: %v", errDo)
		return
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("antigravity executor: close loadCodeAssist response body error: %v", errClose)
		}
	}()

	bodyBytes, errRead := io.ReadAll(httpResp.Body)
	if errRead != nil || httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		log.Debugf("antigravity executor: loadCodeAssist returned status %d, err=%v", httpResp.StatusCode, errRead)
		return
	}

	authID := strings.TrimSpace(auth.ID)
	paidTierID := strings.TrimSpace(gjson.GetBytes(bodyBytes, "paidTier.id").String())

	credits := gjson.GetBytes(bodyBytes, "paidTier.availableCredits")
	if !credits.IsArray() {
		cliproxyauth.SetAntigravityCreditsHint(authID, cliproxyauth.AntigravityCreditsHint{
			Known:      true,
			Available:  false,
			PaidTierID: paidTierID,
			UpdatedAt:  time.Now(),
		})
		return
	}
	for _, credit := range credits.Array() {
		if !strings.EqualFold(credit.Get("creditType").String(), "GOOGLE_ONE_AI") {
			continue
		}
		creditAmount, errCA := strconv.ParseFloat(strings.TrimSpace(credit.Get("creditAmount").String()), 64)
		if errCA != nil {
			continue
		}
		minAmount, errMA := strconv.ParseFloat(strings.TrimSpace(credit.Get("minimumCreditAmountForUsage").String()), 64)
		if errMA != nil {
			continue
		}
		bal := antigravityCreditsBalance{
			CreditAmount:    creditAmount,
			MinCreditAmount: minAmount,
			PaidTierID:      paidTierID,
			Known:           true,
		}
		storeAntigravityCreditsBalanceBestEffort(authID, bal)
		cliproxyauth.SetAntigravityCreditsHint(authID, cliproxyauth.AntigravityCreditsHint{
			Known:           true,
			Available:       creditAmount >= minAmount,
			CreditAmount:    creditAmount,
			MinCreditAmount: minAmount,
			PaidTierID:      paidTierID,
			UpdatedAt:       time.Now(),
		})
		if creditAmount >= minAmount {
			clearAntigravityCreditsPermanentlyDisabled(auth)
		}
		return
	}
}
func antigravityShouldRetryNoCapacity(statusCode int, body []byte) bool {
	if statusCode != http.StatusServiceUnavailable {
		return false
	}
	if len(body) == 0 {
		return false
	}
	msg := strings.ToLower(string(body))
	return strings.Contains(msg, "no capacity available")
}

func antigravityShouldRetryTransientResourceExhausted429(statusCode int, body []byte) bool {
	if statusCode != http.StatusTooManyRequests {
		return false
	}
	if len(body) == 0 {
		return false
	}
	if classifyAntigravity429(body) != antigravity429Unknown {
		return false
	}
	status := strings.TrimSpace(gjson.GetBytes(body, "error.status").String())
	if !strings.EqualFold(status, "RESOURCE_EXHAUSTED") {
		return false
	}
	msg := strings.ToLower(string(body))
	return strings.Contains(msg, "resource has been exhausted")
}

func antigravityShouldRetrySoftRateLimit(statusCode int, body []byte) bool {
	if statusCode != http.StatusTooManyRequests {
		return false
	}
	return decideAntigravity429(body).kind == antigravity429DecisionSoftRetry
}

func antigravityShouldBypassShortCooldown(ctx context.Context, cfg *config.Config) bool {
	return cliproxyauth.AntigravityCreditsRequested(ctx) && antigravityCreditsRetryEnabled(cfg)
}

func antigravitySoftRateLimitDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	base := time.Duration(attempt+1) * 500 * time.Millisecond
	if base > 3*time.Second {
		base = 3 * time.Second
	}
	return base
}

func antigravityShortCooldownKey(auth *cliproxyauth.Auth, modelName string) string {
	if auth == nil {
		return ""
	}
	authID := strings.TrimSpace(auth.ID)
	modelName = strings.TrimSpace(modelName)
	if authID == "" || modelName == "" {
		return ""
	}
	return authID + "|" + modelName + "|sc"
}

func antigravityCreditsBalanceKey(authID string) string {
	return "cpa:antigravity:credits-balance:" + strings.TrimSpace(authID)
}

func antigravityCreditsRefreshLockKey(authID string) string {
	return "cpa:antigravity:credits-refresh-lock:" + strings.TrimSpace(authID)
}

func antigravityShortCooldownKVKey(auth *cliproxyauth.Auth, modelName string) string {
	if auth == nil {
		return ""
	}
	authID := strings.TrimSpace(auth.ID)
	modelName = strings.TrimSpace(modelName)
	if authID == "" || modelName == "" {
		return ""
	}
	return "cpa:antigravity:short-cooldown:" + authID + ":" + homekv.HashKeyPart(modelName)
}

func antigravityIsInShortCooldown(auth *cliproxyauth.Auth, modelName string, now time.Time) (bool, time.Duration) {
	inCooldown, remaining, errCooldown := antigravityIsInShortCooldownRequired(context.Background(), auth, modelName, now)
	if errCooldown != nil {
		log.Errorf("antigravity executor: home kv cooldown read error: %v", errCooldown)
		return false, 0
	}
	return inCooldown, remaining
}

func antigravityIsInShortCooldownRequired(ctx context.Context, auth *cliproxyauth.Auth, modelName string, now time.Time) (bool, time.Duration, error) {
	kvKey := antigravityShortCooldownKVKey(auth, modelName)
	client, homeMode, errClient := currentAntigravityKVClient()
	if homeMode {
		if errClient != nil {
			return false, 0, errClient
		}
		if kvKey == "" {
			return false, 0, nil
		}
		raw, found, errGet := client.KVGet(ctx, kvKey)
		if errGet != nil || !found {
			return false, 0, errGet
		}
		untilNano, errParse := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if errParse != nil {
			return false, 0, errParse
		}
		remaining := time.Unix(0, untilNano).Sub(now)
		if remaining <= 0 {
			if _, errDel := client.KVDel(ctx, kvKey); errDel != nil {
				return false, 0, errDel
			}
			return false, 0, nil
		}
		return true, remaining, nil
	}

	key := antigravityShortCooldownKey(auth, modelName)
	if key == "" {
		return false, 0, nil
	}
	value, ok := antigravityShortCooldownByAuth.Load(key)
	if !ok {
		return false, 0, nil
	}
	until, ok := value.(time.Time)
	if !ok || until.IsZero() {
		antigravityShortCooldownByAuth.Delete(key)
		return false, 0, nil
	}
	remaining := until.Sub(now)
	if remaining <= 0 {
		antigravityShortCooldownByAuth.Delete(key)
		return false, 0, nil
	}
	return true, remaining, nil
}

func markAntigravityShortCooldown(auth *cliproxyauth.Auth, modelName string, now time.Time, duration time.Duration) {
	if errMark := markAntigravityShortCooldownRequired(context.Background(), auth, modelName, now, duration); errMark != nil {
		log.Errorf("antigravity executor: home kv cooldown write error: %v", errMark)
	}
}

func markAntigravityShortCooldownRequired(ctx context.Context, auth *cliproxyauth.Auth, modelName string, now time.Time, duration time.Duration) error {
	kvKey := antigravityShortCooldownKVKey(auth, modelName)
	client, homeMode, errClient := currentAntigravityKVClient()
	if homeMode {
		if errClient != nil {
			return errClient
		}
		if kvKey == "" || duration <= 0 {
			return nil
		}
		until := now.Add(duration)
		written, errSet := client.KVSet(ctx, kvKey, []byte(strconv.FormatInt(until.UnixNano(), 10)), homekv.KVSetOptions{EX: duration + 5*time.Second})
		if errSet != nil {
			return errSet
		}
		if !written {
			return fmt.Errorf("home kv store unavailable")
		}
		return nil
	}

	key := antigravityShortCooldownKey(auth, modelName)
	if key == "" {
		return nil
	}
	antigravityShortCooldownByAuth.Store(key, now.Add(duration))
	return nil
}

// antigravityQuotaBanDuration is the fallback window used when the upstream
// per-family quota reset time cannot be resolved. In practice a ban lifts at the
// real 5-hour quota reset time reported by the quota API.
const antigravityQuotaBanDuration = 5 * time.Hour

// antigravityAuthProjectID returns the Antigravity project_id stored on the
// auth metadata, used as the key into the Antigravity quota cache.
func antigravityAuthProjectID(auth *cliproxyauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	if v, ok := auth.Metadata["project_id"].(string); ok {
		return v
	}
	return ""
}

// antigravityBanUntilFor resolves the exact un-ban moment for a credential
// family. It prefers the upstream quota reset time for the family (gemini vs
// claude/other resolve independently) and falls back to a fixed window when the
// reset time is unavailable or already in the past.
func antigravityBanUntilFor(ctx context.Context, auth *cliproxyauth.Auth, family string, now time.Time) time.Time {
	fallback := now.Add(antigravityQuotaBanDuration)
	if helps.QuotaResetTimeLookup != nil {
		if projectID := antigravityAuthProjectID(auth); projectID != "" {
			if rt, ok := helps.QuotaResetTimeLookup(projectID, family); ok && rt.After(now) {
				return rt
			}
		}
	}
	return fallback
}

// antigravityEffectiveBanUntil resolves the moment a family ban should actually
// lift: the earlier of the stored un-ban time and the upstream quota reset
// time. This makes a ban self-heal to the real quota state, so even a ban that
// was created with the fallback window (or before the reset-time logic existed)
// is shortened/lifted as soon as the upstream quota window actually refills.
func antigravityEffectiveBanUntil(auth *cliproxyauth.Auth, family string, storedUntil, now time.Time) time.Time {
	if helps.QuotaResetTimeLookup == nil {
		return storedUntil
	}
	projectID := antigravityAuthProjectID(auth)
	if projectID == "" {
		return storedUntil
	}
	rt, ok := helps.QuotaResetTimeLookup(projectID, family)
	if !ok || rt.IsZero() {
		return storedUntil
	}
	if rt.Before(storedUntil) {
		return rt
	}
	return storedUntil
}

// antigravityQuotaExhaustedSoftCooldown is applied to a credential when a 429
// says "Resource has been exhausted" but the upstream quota state shows the 5h
// and weekly windows are NOT actually depleted. In that case we do not hard-ban;
// a short per-model cooldown just avoids hammering the same auth while the
// conductor switches to another credential.
const antigravityQuotaExhaustedSoftCooldown = 60 * time.Second

// antigravityQuotaExhaustionUntil decides whether a "Resource has been
// exhausted" 429 should actually ban a credential, and for how long. It reads
// the upstream per-family quota state (5h and weekly windows):
//   - weekly (7d) depleted  -> ban until the weekly refill (dominant, longest)
//   - 5h depleted           -> ban until the 5h refill
//   - neither depleted       -> do NOT ban (ok=false); the conductor should
//     switch auth / apply a short cooldown instead
//
// When the quota state is unavailable it falls back to a fixed window ban so a
// genuinely exhausted credential is never left spinning.
func antigravityQuotaExhaustionUntil(ctx context.Context, auth *cliproxyauth.Auth, family string, now time.Time) (time.Time, bool) {
	fallback := now.Add(antigravityQuotaBanDuration)
	fiveH, weekly, have := antigravityQuotaWindowsForAuth(auth, family)
	if !have {
		return fallback, true
	}
	if weekly.Exhausted {
		if !weekly.ResetTime.IsZero() && weekly.ResetTime.After(now) {
			return weekly.ResetTime, true
		}
		return now.Add(7 * 24 * time.Hour), true
	}
	if fiveH.Exhausted {
		if !fiveH.ResetTime.IsZero() && fiveH.ResetTime.After(now) {
			return fiveH.ResetTime, true
		}
		return fallback, true
	}
	// Upstream reported exhaustion but neither window is actually depleted in
	// the quota cache: do not hard-ban.
	return time.Time{}, false
}

// antigravityQuotaWindowsForAuth resolves the quota windows a 429 must be
// confirmed against: the credential's OWN row first, because the project entry
// the fallback reads is an aggregate over every credential sharing that upstream
// project, so a healthy sibling there hides the drained credential this request
// actually used and the 429 would go unconfirmed (no ban, the same credential is
// re-picked after the short cooldown, and the next request fails the same way).
// The aggregate remains the fallback for credentials whose own row carries no
// window for the family.
func antigravityQuotaWindowsForAuth(auth *cliproxyauth.Auth, family string) (fiveH, weekly helps.AntigravityQuotaWindow, have bool) {
	if helps.QuotaStateForCredentialFamily != nil && auth != nil {
		if authID := strings.TrimSpace(auth.ID); authID != "" {
			if ownFiveH, ownWeekly, ok := helps.QuotaStateForCredentialFamily(authID, family); ok {
				return ownFiveH, ownWeekly, true
			}
		}
	}
	if helps.QuotaStateForFamily == nil {
		return fiveH, weekly, false
	}
	projectID := antigravityAuthProjectID(auth)
	if projectID == "" {
		return fiveH, weekly, false
	}
	fiveH, weekly, have = helps.QuotaStateForFamily(projectID, family)
	return fiveH, weekly, have
}

// antigravityModelFamily groups a model into the independent quota pools that
// Antigravity tracks. Gemini and Claude consume separate quotas, so a 429 on
// one must never disable the other. Unknown models fall into "other".
func antigravityModelFamily(modelName string) string {
	m := strings.ToLower(strings.TrimSpace(modelName))
	switch {
	case strings.Contains(m, "claude"):
		return "claude"
	case strings.Contains(m, "gemini"):
		return "gemini"
	default:
		return "other"
	}
}

func antigravityQuotaBanKVKey(auth *cliproxyauth.Auth, family string) string {
	if auth == nil {
		return ""
	}
	authID := strings.TrimSpace(auth.ID)
	family = strings.TrimSpace(family)
	if authID == "" || family == "" {
		return ""
	}
	return "cpa:antigravity:quota-ban:" + authID + ":" + homekv.HashKeyPart(family)
}

func antigravityQuotaBanKey(auth *cliproxyauth.Auth, family string) string {
	if auth == nil {
		return ""
	}
	authID := strings.TrimSpace(auth.ID)
	family = strings.TrimSpace(family)
	if authID == "" || family == "" {
		return ""
	}
	return authID + "|" + family + "|qb"
}

// antigravityIsCredentialBreakerTripped reports whether the per-credential
// quota breaker (凭证限制) currently holds this credential out of a model
// family, based on the cached upstream 5h/weekly quota fractions (no upstream
// call). It returns the remaining time until the next window reset when
// tripped. This is the proactive pre-send check that replaced the global
// breaker; the reactive 429-based family ban below remains as a second layer.
func antigravityIsCredentialBreakerTripped(ctx context.Context, auth *cliproxyauth.Auth, family string, now time.Time) (bool, time.Duration) {
	if helps.AntigravityBreakerState == nil {
		return false, 0
	}
	projectID := antigravityAuthProjectID(auth)
	if projectID == "" {
		return false, 0
	}
	tripped, until, have := helps.AntigravityBreakerState(projectID, family)
	if !have || !tripped {
		return false, 0
	}
	remaining := until.Sub(now)
	if remaining <= 0 {
		return false, 0
	}
	return true, remaining
}

// antigravityIsCredentialFamilyBanned reports whether the given credential is
// currently banned from serving a model family (e.g. its Gemini quota is
// exhausted until the 5-hour window resets).
func antigravityIsCredentialFamilyBanned(ctx context.Context, auth *cliproxyauth.Auth, family string, now time.Time) (bool, time.Duration, error) {
	kvKey := antigravityQuotaBanKVKey(auth, family)
	client, homeMode, errClient := currentAntigravityKVClient()
	if homeMode {
		if errClient != nil {
			return false, 0, errClient
		}
		if kvKey == "" {
			return false, 0, nil
		}
		raw, found, errGet := client.KVGet(ctx, kvKey)
		if errGet != nil || !found {
			return false, 0, errGet
		}
		untilNano, errParse := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if errParse != nil {
			return false, 0, errParse
		}
		remaining := antigravityEffectiveBanUntil(auth, family, time.Unix(0, untilNano), now).Sub(now)
		if remaining <= 0 {
			if _, errDel := client.KVDel(ctx, kvKey); errDel != nil {
				return false, 0, errDel
			}
			if key := antigravityQuotaBanKey(auth, family); key != "" {
				antigravityQuotaBanByAuthFamily.Delete(key)
			}
			return false, 0, nil
		}
		return true, remaining, nil
	}
	key := antigravityQuotaBanKey(auth, family)
	if key == "" {
		return false, 0, nil
	}
	value, ok := antigravityQuotaBanByAuthFamily.Load(key)
	if !ok {
		return false, 0, nil
	}
	until, ok := value.(time.Time)
	if !ok || until.IsZero() {
		antigravityQuotaBanByAuthFamily.Delete(key)
		return false, 0, nil
	}
	remaining := antigravityEffectiveBanUntil(auth, family, until, now).Sub(now)
	if remaining <= 0 {
		antigravityQuotaBanByAuthFamily.Delete(key)
		return false, 0, nil
	}
	return true, remaining, nil
}

// markAntigravityCredential403Disabled permanently disables a credential that
// upstream rejected with 403 (PERMISSION_DENIED: ToS violation, missing model
// permission, revoked access, etc.). It writes metadata.disabled=true into the
// auth JSON file so the pool watcher drops the credential from rotation for
// good. Idempotent per auth: the decision is based on the on-disk file state
// (the source of truth), so a disable that was later reverted by a stale token
// refresh persist is re-applied on the next 403 instead of being lost forever.
func markAntigravityCredential403Disabled(auth *cliproxyauth.Auth, body []byte) {
	if auth == nil {
		return
	}
	path := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributePath])
	if path == "" {
		log.Warnf("antigravity executor: cannot auto-disable auth %s after 403: no auth file path", auth.ID)
		return
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		log.Warnf("antigravity executor: auto-disable auth %s after 403: read auth file: %v", auth.ID, errRead)
		return
	}
	metadata := make(map[string]any)
	if len(bytes.TrimSpace(raw)) > 0 {
		if errUnmarshal := json.Unmarshal(raw, &metadata); errUnmarshal != nil {
			log.Warnf("antigravity executor: auto-disable auth %s after 403: invalid auth file: %v", auth.ID, errUnmarshal)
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
	metadata["disabled"] = true
	if note := antigravity403Note(body); note != "" {
		metadata["note"] = note
	}
	out, errMarshal := json.Marshal(metadata)
	if errMarshal != nil {
		log.Warnf("antigravity executor: auto-disable auth %s after 403: marshal auth file: %v", auth.ID, errMarshal)
		return
	}
	// Write through a temp file in the same directory and rename, so the pool
	// watcher never observes a half-written auth file (it lists the directory on
	// every change and would otherwise treat a truncated file as invalid).
	tmpPath := path + ".tmp"
	if errWrite := os.WriteFile(tmpPath, out, 0o600); errWrite != nil {
		log.Warnf("antigravity executor: auto-disable auth %s after 403: write auth file: %v", auth.ID, errWrite)
		return
	}
	if errRename := os.Rename(tmpPath, path); errRename != nil {
		_ = os.Remove(tmpPath)
		log.Warnf("antigravity executor: auto-disable auth %s after 403: replace auth file: %v", auth.ID, errRename)
		return
	}
	// Mirror the persisted state onto the in-memory auth so ListAuthFiles and the
	// pool watcher reflect the disable reason immediately instead of only after a
	// file reload.
	auth.Disabled = true
	auth.Status = cliproxyauth.StatusDisabled
	if note := antigravity403Note(body); note != "" {
		auth.StatusMessage = note
		if auth.Metadata == nil {
			auth.Metadata = map[string]any{}
		}
		auth.Metadata["note"] = note
		if auth.Attributes == nil {
			auth.Attributes = map[string]string{}
		}
		auth.Attributes["note"] = note
	} else {
		auth.StatusMessage = "403 disabled: upstream permission denied"
	}
	log.Infof("antigravity executor: auth %s permanently disabled after upstream 403 (PERMISSION_DENIED): %s", auth.ID, helps.SummarizeErrorBody("application/json", body))
}

// antigravity403Note builds a short human-readable note from a 403 upstream
// body, e.g. "403 PERMISSION_DENIED (TOS_VIOLATION): This service has been
// disabled in this account for violation of Terms of Service.". It is written
// into the auth file so the portal can surface the disable reason.
func antigravity403Note(body []byte) string {
	status := strings.TrimSpace(gjson.GetBytes(body, "error.status").String())
	reason := strings.TrimSpace(gjson.GetBytes(body, "error.details.0.reason").String())
	message := strings.TrimSpace(gjson.GetBytes(body, "error.message").String())
	if status == "" && reason == "" && message == "" {
		return ""
	}
	parts := make([]string, 0, 3)
	if status != "" {
		parts = append(parts, status)
	}
	if reason != "" {
		parts = append(parts, reason)
	}
	note := "403"
	if len(parts) > 0 {
		note += " " + strings.Join(parts, " ")
	}
	if message != "" {
		runes := []rune(message)
		if len(runes) > 90 {
			runes = runes[:90]
		}
		note += ": " + string(runes)
	}
	return note
}

// markAntigravityCredentialFamilyBanned holds a credential out of a model
// family until until (the resolved quota reset time). Gemini and Claude bans
// are stored independently so they never affect each other.
func markAntigravityCredentialFamilyBanned(ctx context.Context, auth *cliproxyauth.Auth, family string, until time.Time) error {
	kvKey := antigravityQuotaBanKVKey(auth, family)
	client, homeMode, errClient := currentAntigravityKVClient()
	if homeMode {
		if errClient != nil {
			return errClient
		}
		if kvKey == "" {
			return nil
		}
		if _, errSet := client.KVSet(ctx, kvKey, []byte(strconv.FormatInt(until.UnixNano(), 10)), homekv.KVSetOptions{EX: time.Until(until) + 5*time.Second}); errSet != nil {
			return errSet
		}
		if key := antigravityQuotaBanKey(auth, family); key != "" {
			antigravityQuotaBanByAuthFamily.Store(key, until)
		}
		return nil
	}
	key := antigravityQuotaBanKey(auth, family)
	if key == "" {
		return nil
	}
	antigravityQuotaBanByAuthFamily.Store(key, until)
	return nil
}

// AntigravityQuotaBanStateForAuth returns the live in-memory quota-ban state
// for a single credential and family ("" when not banned or unknown). It is
// wired into the credential selector so a family-exhausted credential is never
// picked again before the window resets. Reading the in-memory map is safe on
// the selection hot path (no I/O); the home-KV mirror is updated in
// lockstep by markAntigravityCredentialFamilyBanned.
func AntigravityQuotaBanStateForAuth(authID, family string) (bool, time.Time) {
	authID = strings.TrimSpace(authID)
	family = strings.TrimSpace(family)
	if authID == "" || family == "" {
		return false, time.Time{}
	}
	key := antigravityQuotaBanKeyFromIDs(authID, family)
	value, ok := antigravityQuotaBanByAuthFamily.Load(key)
	if !ok {
		return false, time.Time{}
	}
	until, ok := value.(time.Time)
	if !ok || until.IsZero() {
		antigravityQuotaBanByAuthFamily.Delete(key)
		return false, time.Time{}
	}
	remaining := until.Sub(time.Now())
	if remaining <= 0 {
		antigravityQuotaBanByAuthFamily.Delete(key)
		return false, time.Time{}
	}
	return true, until
}

func antigravityQuotaBanKeyFromIDs(authID, family string) string {
	return authID + "|" + family + "|qb"
}

// AntigravityQuotaBanStatus returns a management-API snapshot of active bans.
func AntigravityQuotaBanStatus() map[string]any {
	now := time.Now()
	active := make([]map[string]any, 0)
	antigravityQuotaBanByAuthFamily.Range(func(k, v any) bool {
		key, ok := k.(string)
		if !ok {
			return true
		}
		until, ok := v.(time.Time)
		if !ok {
			antigravityQuotaBanByAuthFamily.Delete(key)
			return true
		}
		remaining := until.Sub(now)
		if remaining <= 0 {
			antigravityQuotaBanByAuthFamily.Delete(key)
			return true
		}
		parts := strings.Split(key, "|")
		authID, family := "", ""
		if len(parts) >= 2 {
			authID, family = parts[0], parts[1]
		}
		active = append(active, map[string]any{
			"auth_id":           authID,
			"family":            family,
			"remaining_seconds": int64(remaining.Seconds()),
			"until":             until.Format(time.RFC3339),
		})
		return true
	})
	return map[string]any{
		"default_ban_duration_hours": antigravityQuotaBanDuration.Hours(),
		"active_bans":                active,
	}
}

func storeAntigravityCreditsBalanceBestEffort(authID string, bal antigravityCreditsBalance) {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	if client, homeMode, errClient := currentAntigravityKVClient(); homeMode {
		if errClient != nil {
			log.Errorf("antigravity executor: home kv best-effort credits balance set failed prefix=cpa:antigravity:*: %v", errClient)
			return
		}
		raw, errMarshal := json.Marshal(bal)
		if errMarshal != nil {
			log.Errorf("antigravity executor: home kv best-effort credits balance set failed prefix=cpa:antigravity:*: %v", errMarshal)
			return
		}
		if _, errSet := client.KVSet(context.Background(), antigravityCreditsBalanceKey(authID), raw, homekv.KVSetOptions{EX: 30 * time.Minute}); errSet != nil {
			log.Errorf("antigravity executor: home kv best-effort credits balance set failed prefix=cpa:antigravity:*: %v", errSet)
		}
		return
	}
	antigravityCreditsBalanceByAuth.Store(authID, bal)
}

func homeKVUnavailableStatusErr(cause error) statusErr {
	if cause == nil {
		return statusErr{code: http.StatusServiceUnavailable, msg: "home kv store unavailable"}
	}
	return statusErr{code: http.StatusServiceUnavailable, msg: fmt.Sprintf("home kv store unavailable: %v", cause)}
}

func antigravityNoCapacityRetryDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	delay := time.Duration(attempt+1) * 250 * time.Millisecond
	if delay > 2*time.Second {
		delay = 2 * time.Second
	}
	return delay
}

func antigravityTransient429RetryDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	delay := time.Duration(attempt+1) * 100 * time.Millisecond
	if delay > 500*time.Millisecond {
		delay = 500 * time.Millisecond
	}
	return delay
}

func antigravityInstantRetryDelay(wait time.Duration) time.Duration {
	if wait <= 0 {
		return 0
	}
	return wait + 800*time.Millisecond
}

func antigravityWait(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
