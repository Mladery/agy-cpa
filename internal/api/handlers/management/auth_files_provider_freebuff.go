package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	freebuffauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/freebuff"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/misc"
	log "github.com/sirupsen/logrus"
)

// The Freebuff free tier has no OAuth authorisation server. Its login is the
// official CLI's device grant instead: the login code endpoint mints a code and
// a browser URL, the user authorises that code while signed in, and the status
// endpoint then hands back the auth token, the device fingerprint hash and the
// user id. This file wires that grant into the same two-step management surface
// the Antigravity flow uses, so the portal and the gateway can drive it
// unchanged:
//
//	GET /v0/management/freebuff-auth-url     -> login URL plus its identifiers
//	GET /v0/management/freebuff-oauth-result -> done / error / still pending
const (
	freebuffCLIBaseURL       = "https://www.codebuff.com"
	freebuffLoginCodePath    = "/api/auth/cli/code"
	freebuffLoginStatusPath  = "/api/auth/cli/status"
	freebuffUserInfoPath     = "/api/v1/me"
	freebuffLoginPollEvery   = 3 * time.Second
	freebuffLoginPollTimeout = 20 * time.Minute
	freebuffUserAgent        = "Bun/1.3.14"
	// freebuffOAuthProvider is the provider key the OAuth session store knows
	// this flow by. It matches the credential's auth file "type".
	freebuffOAuthProvider = "freebuff"
	// freebuffAppURL is the Freebuff web app (NEXT_PUBLIC_FREEBUFF_APP_URL in the
	// official client). The login route on it is where a code is authorised.
	freebuffAppURL = "https://freebuff.com"
	// freebuffLoginPath is the Freebuff login route. The official CLI prints
	// exactly `https://freebuff.com/login?auth_code=<code>`, so the code is
	// re-pointed here rather than at the codebuff.com login page it is issued with.
	freebuffLoginPath = "/login"
	// freebuffLoginCodeRetries and freebuffLoginCodeRetryDelay bound the retries
	// applied to the login code endpoint, which occasionally answers 5xx.
	freebuffLoginCodeRetries    = 3
	freebuffLoginCodeRetryDelay = 700 * time.Millisecond
	// freebuffLoginStatusMaxErrors bounds a run of consecutive status failures.
	// A pending code answers 401, which is expected; a sustained failure run is
	// reported instead of polling silently until the deadline.
	freebuffLoginStatusMaxErrors = 20
)

// freebuffUserInfoFields is the projection FetchUserID asks the profile endpoint
// for. It names the one field the call reads: the endpoint validates the list
// and rejects an unknown name outright, so asking for fields nobody consumes
// only adds a way for a working call to fail. "name,handle" used to be named
// here; the backend dropped them (it now serves id, email, discord_id,
// stripe_customer_id, banned, created_at), which turned every call into a
// 400 Invalid fields until this was narrowed. Keep it to what is read.
const freebuffUserInfoFields = "id"

// errFreebuffPending marks the login status endpoint's "the user has not
// authorised this code yet" answer, which is HTTP 401. The flow must keep
// waiting on it rather than treat it as a failure.
var errFreebuffPending = errors.New("freebuff authorisation still pending")

// freebuffLoginURL rebuilds a login URL as the Freebuff login link, keeping the
// auth code the backend issued. When the response carries no usable code the
// backend's own login URL is returned unchanged.
func freebuffLoginURL(loginURL string) string {
	trimmed := strings.TrimSpace(loginURL)
	if trimmed == "" {
		return ""
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil {
		return trimmed
	}
	code := strings.TrimSpace(parsed.Query().Get("auth_code"))
	if code == "" {
		return trimmed
	}
	login := url.URL{
		Scheme:   "https",
		Host:     strings.TrimPrefix(freebuffAppURL, "https://"),
		Path:     freebuffLoginPath,
		RawQuery: url.Values{"auth_code": []string{code}}.Encode(),
	}
	if !strings.HasPrefix(freebuffAppURL, "https://") {
		login.Scheme = ""
		login.Host = ""
		login.Path = freebuffAppURL + freebuffLoginPath
	}
	return login.String()
}

// freebuffLoginIssued is the login code response. fingerprintHash is derived by
// the backend, so it is stored rather than computed locally; the credential
// needs it for the status poll and for logout. The millisecond fields arrive as
// JSON strings, so they are decoded through json.Number and read with int64Value.
type freebuffLoginIssued struct {
	FingerprintID   string      `json:"fingerprintId"`
	FingerprintHash string      `json:"fingerprintHash"`
	LoginURL        string      `json:"loginUrl"`
	ExpiresAt       json.Number `json:"expiresAt"`
	ExpiresInMs     json.Number `json:"expiresInMs"`
}

// freebuffMillis reads a millisecond field that the backend may send as either a
// JSON number or a quoted number, and reports 0 when it is absent or malformed.
func freebuffMillis(value json.Number) int64 {
	trimmed := strings.TrimSpace(value.String())
	if trimmed == "" {
		return 0
	}
	parsed, errParse := value.Int64()
	if errParse != nil {
		return 0
	}
	return parsed
}

// freebuffLoginStatus is the status response. While the code is unclaimed the
// endpoint answers 401; once the user authorises it in the browser the answer
// carries the token and the acting user. The backend has shipped both a flat
// {"token","userId"} shape and a {"message","user":{...}} shape, so every known
// spelling is accepted and resolved through the accessors below.
type freebuffLoginStatus struct {
	Token       string `json:"token"`
	AuthToken   string `json:"authToken"`
	AccessToken string `json:"accessToken"`
	UserID      string `json:"userId"`
	User        struct {
		ID        string `json:"id"`
		UserID    string `json:"userId"`
		AuthToken string `json:"authToken"`
	} `json:"user"`
}

// token returns the credential the backend handed over, whichever key carried it.
func (s freebuffLoginStatus) token() string {
	for _, candidate := range []string{s.Token, s.AuthToken, s.AccessToken, s.User.AuthToken} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// userID returns the acting user id, preferring the top level and falling back to
// the nested user object. An empty result means the caller must fetch the profile.
func (s freebuffLoginStatus) userID() string {
	for _, candidate := range []string{s.UserID, s.User.ID, s.User.UserID} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// freebuffLoginClient performs the two unauthenticated login calls. baseURL is a
// field so tests can point the flow at a stub server.
type freebuffLoginClient struct {
	baseURL    string
	httpClient *http.Client
}

func newFreebuffLoginClient() *freebuffLoginClient {
	return &freebuffLoginClient{
		baseURL:    freebuffCLIBaseURL,
		httpClient: &http.Client{Timeout: 45 * time.Second},
	}
}

func (c *freebuffLoginClient) request(ctx context.Context, method, path, query string, body any) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		encoded, errMarshal := json.Marshal(body)
		if errMarshal != nil {
			return nil, fmt.Errorf("encode %s body: %w", path, errMarshal)
		}
		reader = bytes.NewReader(encoded)
	}
	url := strings.TrimRight(c.baseURL, "/") + path
	if query != "" {
		url += "?" + query
	}
	req, errRequest := http.NewRequestWithContext(ctx, method, url, reader)
	if errRequest != nil {
		return nil, errRequest
	}
	req.Header.Set("User-Agent", freebuffUserAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, errDo := c.httpClient.Do(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	payload, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil {
		return nil, errRead
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, fmt.Errorf("%w: %s", errFreebuffPending, truncateForLog(string(payload), 120))
		}
		return nil, fmt.Errorf("%s returned %d: %s", path, resp.StatusCode, truncateForLog(string(payload), 200))
	}
	return payload, nil
}

// RequestLoginCode starts a login grant for a device fingerprint id.
func (c *freebuffLoginClient) RequestLoginCode(ctx context.Context, fingerprintID string) (freebuffLoginIssued, error) {
	payload, errRequest := c.request(ctx, http.MethodPost, freebuffLoginCodePath, "", map[string]string{
		"fingerprintId": strings.TrimSpace(fingerprintID),
	})
	if errRequest != nil {
		return freebuffLoginIssued{}, errRequest
	}
	var issued freebuffLoginIssued
	if errUnmarshal := json.Unmarshal(payload, &issued); errUnmarshal != nil {
		return freebuffLoginIssued{}, fmt.Errorf("decode login code response: %w", errUnmarshal)
	}
	if strings.TrimSpace(issued.LoginURL) == "" {
		return freebuffLoginIssued{}, fmt.Errorf("login code response carried no login url")
	}
	return issued, nil
}

// PollLoginStatus reports the token once the user has authorised the code. An
// empty token means the code is still waiting for approval.
func (c *freebuffLoginClient) PollLoginStatus(ctx context.Context, issued freebuffLoginIssued) (freebuffLoginStatus, error) {
	query := fmt.Sprintf("fingerprintId=%s&fingerprintHash=%s&expiresAt=%d",
		url.QueryEscape(issued.FingerprintID), url.QueryEscape(issued.FingerprintHash), freebuffMillis(issued.ExpiresAt))
	payload, errRequest := c.request(ctx, http.MethodGet, freebuffLoginStatusPath, query, nil)
	if errRequest != nil {
		return freebuffLoginStatus{}, errRequest
	}
	var status freebuffLoginStatus
	if errUnmarshal := json.Unmarshal(payload, &status); errUnmarshal != nil {
		return freebuffLoginStatus{}, fmt.Errorf("decode login status response: %w", errUnmarshal)
	}
	// The endpoint's shape varies as the grant progresses (an authorised code may
	// report extra fields); record the field names and whether a token arrived so
	// a silent wait can be told apart from a shape the decoder did not expect.
	// Field names only: credential values are never logged.
	log.Debugf("freebuff login: status response fields=%v token_present=%t user_fields=%v user_token_field=%t",
		freebuffJSONFields(payload), status.token() != "",
		freebuffNestedFields(payload, "user"), status.User.AuthToken != "")
	return status, nil
}

// FetchUserID resolves the acting user id the credential must send on every
// upstream call. It is best effort: the status response usually carries it.
func (c *freebuffLoginClient) FetchUserID(ctx context.Context, token string) (string, error) {
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(c.baseURL, "/")+freebuffUserInfoPath+"?fields="+url.QueryEscape(freebuffUserInfoFields), nil)
	if errRequest != nil {
		return "", errRequest
	}
	req.Header.Set("User-Agent", freebuffUserAgent)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	resp, errDo := c.httpClient.Do(req)
	if errDo != nil {
		return "", errDo
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	payload, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil {
		return "", errRead
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("%s returned %d", freebuffUserInfoPath, resp.StatusCode)
	}
	var profile struct {
		ID     string `json:"id"`
		UserID string `json:"userId"`
		Email  string `json:"email"`
	}
	if errUnmarshal := json.Unmarshal(payload, &profile); errUnmarshal != nil {
		return "", errUnmarshal
	}
	if strings.TrimSpace(profile.ID) != "" {
		return strings.TrimSpace(profile.ID), nil
	}
	return strings.TrimSpace(profile.UserID), nil
}

// RequestFreebuffLogin starts the Freebuff external-link authorisation. It
// returns the browser URL the user must open ({"url":...,"state":...} plus the
// identifiers needed to poll), and a background waiter that saves the credential
// once the code is authorised.
func (h *Handler) RequestFreebuffLogin(c *gin.Context) {
	ctx := PopulateAuthContext(context.Background(), c)

	fingerprintID := strings.TrimSpace(c.Query("fingerprint_id"))
	if fingerprintID == "" {
		generated, errGenerate := misc.GenerateRandomState()
		if errGenerate != nil {
			log.Errorf("freebuff login: failed to generate state: %v", errGenerate)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
			return
		}
		fingerprintID = generated
	}

	client := newFreebuffLoginClient()
	issued, errIssue := client.RequestLoginCode(ctx, fingerprintID)
	if errIssue != nil {
		// The login code endpoint occasionally answers 5xx; the official client
		// retries, so a single upstream hiccup should not fail the whole flow.
		for attempt := 1; attempt <= freebuffLoginCodeRetries && errIssue != nil; attempt++ {
			time.Sleep(time.Duration(attempt) * freebuffLoginCodeRetryDelay)
			issued, errIssue = client.RequestLoginCode(ctx, fingerprintID)
		}
	}
	if errIssue != nil {
		log.Errorf("freebuff login: failed to request a login code: %v", errIssue)
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to request a freebuff login code"})
		return
	}

	state, errState := misc.GenerateRandomState()
	if errState != nil {
		log.Errorf("freebuff login: failed to generate state: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	RegisterOAuthSession(state, freebuffOAuthProvider)

	go h.waitForFreebuffLogin(ctx, state, client, issued)

	response := gin.H{
		"status": "ok",
		"url":    freebuffLoginURL(issued.LoginURL),
		"state":  state,
		"flow":   "external",
	}
	// The upstream login URL is kept alongside the native onboarding link so a
	// caller can fall back to it if the Freebuff app route is unavailable.
	if upstream := strings.TrimSpace(issued.LoginURL); upstream != "" && upstream != response["url"] {
		response["upstream_url"] = upstream
	}
	// The code lives for an hour; report it in whole seconds, falling back to the
	// local polling budget when the backend omits the field.
	expiresIn := int(freebuffLoginPollTimeout / time.Second)
	if expiresInMs := freebuffMillis(issued.ExpiresInMs); expiresInMs > 0 {
		expiresIn = int(expiresInMs / 1000)
	}
	response["expires_in"] = expiresIn
	log.Debugf("freebuff login: issued a login code (expires_at=%s expires_in=%ds state=%s)",
		issued.ExpiresAt, expiresIn, state)
	c.JSON(http.StatusOK, response)
}

// waitForFreebuffLogin polls the grant until the user authorises it, then saves
// the credential. Every failure is reported through the OAuth session so the
// portal can show the reason instead of a bare timeout.
//
// The status endpoint answers 401 while the code is simply still waiting for the
// user, which the official client treats as "not yet" rather than as an error.
// That is expected, so only a sustained run of failures ends the flow.
func (h *Handler) waitForFreebuffLogin(ctx context.Context, state string, client *freebuffLoginClient, issued freebuffLoginIssued) {
	deadline := time.Now().Add(freebuffLoginPollTimeout)
	consecutiveErrors := 0
	for {
		if !IsOAuthSessionPending(state, freebuffOAuthProvider) {
			// Cancelled or already finished: stop without saving anything.
			return
		}
		if time.Now().After(deadline) {
			log.Error("freebuff login: the authorisation was not completed in time")
			SetOAuthSessionError(state, "Freebuff login timed out")
			return
		}

		status, errStatus := client.PollLoginStatus(ctx, issued)
		if errStatus == nil && status.token() != "" {
			h.saveFreebuffCredential(ctx, state, client, issued, status)
			return
		}
		if errStatus == nil {
			// Authorisation still pending.
			consecutiveErrors = 0
		} else if errors.Is(errStatus, errFreebuffPending) {
			// 401 is the endpoint's "not authorised yet" answer, so a long wait is
			// normal and must not be reported as a failure.
			consecutiveErrors = 0
			log.Debugf("freebuff login: still waiting for the user to authorise the code")
		} else {
			consecutiveErrors++
			if consecutiveErrors >= freebuffLoginStatusMaxErrors {
				log.Errorf("freebuff login: the status endpoint failed %d times: %v", consecutiveErrors, errStatus)
				SetOAuthSessionError(state, "Freebuff authorisation status could not be confirmed")
				return
			}
			log.Debugf("freebuff login: status poll failed (%d), retrying: %v", consecutiveErrors, errStatus)
		}
		time.Sleep(freebuffLoginPollEvery)
	}
}

// saveFreebuffCredential writes the credential the executor reads and completes
// the OAuth session.
func (h *Handler) saveFreebuffCredential(ctx context.Context, state string, client *freebuffLoginClient, issued freebuffLoginIssued, status freebuffLoginStatus) {
	token := status.token()
	userID := status.userID()
	if userID == "" {
		resolved, errUser := client.FetchUserID(ctx, token)
		if errUser != nil {
			log.Errorf("freebuff login: failed to resolve the acting user id: %v", errUser)
			SetOAuthSessionError(state, "Failed to fetch the freebuff user profile")
			return
		}
		userID = resolved
	}
	if userID == "" {
		log.Error("freebuff login: the authorisation returned no user id")
		SetOAuthSessionError(state, "Failed to fetch the freebuff user profile")
		return
	}

	authDir := ""
	if h != nil && h.cfg != nil {
		authDir = strings.TrimSpace(h.cfg.AuthDir)
	}
	if authDir == "" {
		log.Error("freebuff login: the auth directory is not configured")
		SetOAuthSessionError(state, "Failed to save the credential: auth directory is not configured")
		return
	}

	fileName := freebuffCredentialFileName(userID)
	metadata := map[string]any{
		"type":             freebuffauth.ProviderKey,
		"auth_token":       token,
		"user_id":          userID,
		"fingerprint_id":   strings.TrimSpace(issued.FingerprintID),
		"fingerprint_hash": strings.TrimSpace(issued.FingerprintHash),
		"label":            "Freebuff " + freebuffLabelForUser(userID),
	}
	encoded, errMarshal := json.MarshalIndent(metadata, "", "  ")
	if errMarshal != nil {
		log.Errorf("freebuff login: failed to encode the credential: %v", errMarshal)
		SetOAuthSessionError(state, "Failed to save the credential")
		return
	}
	if errGuard := guardOAuthSessionPendingForSave(state, freebuffOAuthProvider); errGuard != nil {
		return
	}
	if errMkdir := os.MkdirAll(authDir, 0o700); errMkdir != nil {
		log.Errorf("freebuff login: failed to create the auth directory: %v", errMkdir)
		SetOAuthSessionError(state, "Failed to save the credential")
		return
	}
	target := filepath.Join(authDir, fileName)
	if errWrite := os.WriteFile(target, encoded, 0o600); errWrite != nil {
		log.Errorf("freebuff login: failed to write the credential: %v", errWrite)
		SetOAuthSessionError(state, "Failed to save the credential")
		return
	}
	if errMarker := writeFreebuffOAuthDoneMarker(authDir, state, fileName); errMarker != nil {
		log.Errorf("freebuff login: failed to write the result marker: %v", errMarker)
	}

	CompleteOAuthSession(state)
	log.Infof("freebuff login: credential saved to %s", target)
}

// FreebuffOAuthResult reports the outcome of a Freebuff login flow, matching the
// shape the Antigravity flow exposes:
//
//	{done:true, name:"..."}         credential saved
//	{done:false, error:"..."}       flow failed (reason included)
//	{done:false, error:""}          still pending
func (h *Handler) FreebuffOAuthResult(c *gin.Context) {
	state := strings.TrimSpace(c.Query("state"))
	if state == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "state is required"})
		return
	}
	if err := ValidateOAuthState(state); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid state"})
		return
	}
	resultPath := filepath.Join(h.cfg.AuthDir, fmt.Sprintf(".oauth-%s-%s.done", freebuffOAuthProvider, state))
	if data, errRead := os.ReadFile(resultPath); errRead == nil {
		var result struct {
			Name string `json:"name"`
		}
		if errUnmarshal := json.Unmarshal(data, &result); errUnmarshal == nil && strings.TrimSpace(result.Name) != "" {
			c.JSON(http.StatusOK, gin.H{"done": true, "name": strings.TrimSpace(result.Name), "error": ""})
			return
		}
	}
	if _, status, ok := GetOAuthSession(state); ok && strings.TrimSpace(status) != "" {
		c.JSON(http.StatusOK, gin.H{"done": false, "name": "", "error": status})
		return
	}
	c.JSON(http.StatusOK, gin.H{"done": false, "name": "", "error": ""})
}

// writeFreebuffOAuthDoneMarker records that a credential file exists for a state,
// so the result endpoint can report success without re-reading the credential.
func writeFreebuffOAuthDoneMarker(authDir, state, fileName string) error {
	if strings.TrimSpace(authDir) == "" {
		return fmt.Errorf("auth dir is empty")
	}
	if err := ValidateOAuthState(state); err != nil {
		return err
	}
	if strings.TrimSpace(fileName) == "" {
		return fmt.Errorf("credential file name is empty")
	}
	payload, errMarshal := json.Marshal(map[string]string{"name": strings.TrimSpace(fileName)})
	if errMarshal != nil {
		return errMarshal
	}
	path := filepath.Join(authDir, fmt.Sprintf(".oauth-%s-%s.done", freebuffOAuthProvider, state))
	return os.WriteFile(path, payload, 0o600)
}

// freebuffCredentialFileName names the auth file after the acting user so a
// repeated login for the same account replaces its own file instead of stacking
// duplicates.
func freebuffCredentialFileName(userID string) string {
	safe := make([]rune, 0, len(userID))
	for _, r := range strings.TrimSpace(userID) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			safe = append(safe, r)
		default:
			safe = append(safe, '_')
		}
	}
	trimmed := strings.Trim(string(safe), "_")
	if trimmed == "" {
		trimmed = "account"
	}
	if len(trimmed) > 40 {
		trimmed = trimmed[:40]
	}
	return fmt.Sprintf("%s-%s.json", freebuffauth.ProviderKey, trimmed)
}

// freebuffLabelForUser keeps the label short; the full id stays in the file.
func freebuffLabelForUser(userID string) string {
	trimmed := strings.TrimSpace(userID)
	if len(trimmed) > 8 {
		return trimmed[:8]
	}
	return trimmed
}

// freebuffJSONFields lists the top-level keys of a JSON object so a status
// response can be described in logs without recording any of its values.
func freebuffJSONFields(payload []byte) []string {
	var decoded map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(payload, &decoded); errUnmarshal != nil {
		return nil
	}
	fields := make([]string, 0, len(decoded))
	for key := range decoded {
		fields = append(fields, key)
	}
	sort.Strings(fields)
	return fields
}

// freebuffNestedFields lists the keys of a nested object under name, so the shape
// of a payload the decoder did not fully map can be diagnosed without logging any
// credential values.
func freebuffNestedFields(payload []byte, name string) []string {
	var decoded map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(payload, &decoded); errUnmarshal != nil {
		return nil
	}
	raw, ok := decoded[name]
	if !ok {
		return nil
	}
	return freebuffJSONFields(raw)
}

func truncateForLog(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "..."
}
