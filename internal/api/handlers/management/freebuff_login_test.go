package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// newFreebuffLoginStub answers the two unauthenticated login calls. It only
// returns a token once the test says the code was authorised, which is what the
// production flow waits for.
func newFreebuffLoginStub(t *testing.T, authorised *bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(freebuffLoginCodePath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("login code method = %s, want POST", r.Method)
		}
		var body struct {
			FingerprintID string `json:"fingerprintId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode login code request: %v", err)
		}
		if strings.TrimSpace(body.FingerprintID) == "" {
			t.Error("login code request carried no fingerprintId")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"fingerprintId":   body.FingerprintID,
			"fingerprintHash": "hash-" + body.FingerprintID,
			"loginUrl":        "https://www.codebuff.com/login?auth_code=ABC123",
			// The live backend quotes these millisecond fields.
			"expiresAt":   strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10),
			"expiresInMs": "3600000",
		})
	})
	mux.HandleFunc(freebuffLoginStatusPath, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("fingerprintHash"); !strings.HasPrefix(got, "hash-") {
			t.Errorf("status fingerprintHash = %q, want the hash the code response returned", got)
		}
		if !*authorised {
			// The live backend answers 401 while the code waits for the user.
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Authentication failed"})
			return
		}
		// The live backend hands the token back inside the user object, not in a
		// top-level "token" field.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": "Login successful!",
			"user": map[string]string{
				"id":        "user-42",
				"authToken": "token-abc",
			},
		})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestFreebuffLoginClientReadsTheGrant(t *testing.T) {
	authorised := false
	server := newFreebuffLoginStub(t, &authorised)
	client := &freebuffLoginClient{baseURL: server.URL, httpClient: server.Client()}

	issued, err := client.RequestLoginCode(context.Background(), "fp-1")
	if err != nil {
		t.Fatalf("RequestLoginCode: %v", err)
	}
	if issued.LoginURL == "" || issued.FingerprintHash != "hash-fp-1" {
		t.Fatalf("issued = %+v, want a login url and the derived hash", issued)
	}
	if got := freebuffMillis(issued.ExpiresInMs); got != 3600000 {
		t.Fatalf("expiresInMs decoded as %d, want 3600000 from the quoted string", got)
	}
	if freebuffMillis(issued.ExpiresAt) <= time.Now().UnixMilli() {
		t.Fatalf("expiresAt decoded as %s, want a future timestamp", issued.ExpiresAt)
	}

	status, err := client.PollLoginStatus(context.Background(), issued)
	if err != nil {
		if !errors.Is(err, errFreebuffPending) {
			t.Fatalf("PollLoginStatus on a pending code: %v, want errFreebuffPending", err)
		}
	} else if status.token() != "" {
		t.Fatalf("token = %q, want empty while the code is unauthorised", status.token())
	}

	authorised = true
	status, err = client.PollLoginStatus(context.Background(), issued)
	if err != nil {
		t.Fatalf("PollLoginStatus after approval: %v", err)
	}
	if status.token() != "token-abc" || status.userID() != "user-42" {
		t.Fatalf("status = %+v, want token-abc / user-42 from the nested user object", status)
	}
}

// The backend has shipped more than one status shape; every known spelling of the
// token and the user id must resolve.
func TestFreebuffStatusAccessorsCoverShippedShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
		user string
	}{
		{"nested user object", `{"message":"Login successful!","user":{"id":"u-1","authToken":"t-1"}}`, "t-1", "u-1"},
		{"flat token", `{"token":"t-2","userId":"u-2"}`, "t-2", "u-2"},
		{"camel auth token", `{"authToken":"t-3","userId":"u-3"}`, "t-3", "u-3"},
		{"access token", `{"accessToken":"t-4","user":{"userId":"u-4"}}`, "t-4", "u-4"},
		{"nothing yet", `{"message":"waiting"}`, "", ""},
	}
	for _, tc := range cases {
		var status freebuffLoginStatus
		if err := json.Unmarshal([]byte(tc.body), &status); err != nil {
			t.Fatalf("%s: decode: %v", tc.name, err)
		}
		if got := status.token(); got != tc.want {
			t.Errorf("%s: token() = %q, want %q", tc.name, got, tc.want)
		}
		if got := status.userID(); got != tc.user {
			t.Errorf("%s: userID() = %q, want %q", tc.name, got, tc.user)
		}
	}
}

// The link handed to the user must be the Freebuff login route the official CLI prints, with
// the auth code the backend issued preserved.
func TestFreebuffLoginURLRepointsTheCode(t *testing.T) {
	cases := map[string]string{
		"https://www.codebuff.com/login?auth_code=ABC123":      "https://freebuff.com/login?auth_code=ABC123",
		"https://www.codebuff.com/login?auth_code=a-b_c.d":     "https://freebuff.com/login?auth_code=a-b_c.d",
		"https://www.codebuff.com/login?auth_code=x&next=/app": "https://freebuff.com/login?auth_code=x",
		"https://www.codebuff.com/login":                       "https://www.codebuff.com/login",
		"":                                                     "",
		"not a url":                                            "not a url",
	}
	for input, want := range cases {
		if got := freebuffLoginURL(input); got != want {
			t.Errorf("freebuffLoginURL(%q) = %q, want %q", input, got, want)
		}
	}
}

// The waiter must save the credential the executor expects and report the flow as
// finished, so the portal can tell the user which file appeared.
func TestFreebuffLoginWaiterSavesCredential(t *testing.T) {
	authDir := t.TempDir()
	authorised := false
	server := newFreebuffLoginStub(t, &authorised)
	client := &freebuffLoginClient{baseURL: server.URL, httpClient: server.Client()}
	handler := &Handler{cfg: &config.Config{AuthDir: authDir}}

	state := "fb-test-state"
	RegisterOAuthSession(state, freebuffOAuthProvider)
	t.Cleanup(func() { CancelOAuthSession(state) })

	issued, err := client.RequestLoginCode(context.Background(), "fp-2")
	if err != nil {
		t.Fatalf("RequestLoginCode: %v", err)
	}

	done := make(chan struct{})
	go func() {
		handler.waitForFreebuffLogin(context.Background(), state, client, issued)
		close(done)
	}()

	// Approve the code shortly after the waiter starts polling.
	time.Sleep(freebuffLoginPollEvery / 2)
	authorised = true

	select {
	case <-done:
	case <-time.After(freebuffLoginPollEvery*4 + 5*time.Second):
		t.Fatal("the waiter never finished after the code was authorised")
	}

	name := freebuffCredentialFileName("user-42")
	raw, errRead := os.ReadFile(filepath.Join(authDir, name))
	if errRead != nil {
		t.Fatalf("read saved credential: %v", errRead)
	}
	var saved map[string]any
	if errUnmarshal := json.Unmarshal(raw, &saved); errUnmarshal != nil {
		t.Fatalf("decode saved credential: %v", errUnmarshal)
	}
	for key, want := range map[string]string{
		"type":             "freebuff",
		"auth_token":       "token-abc",
		"user_id":          "user-42",
		"fingerprint_id":   "fp-2",
		"fingerprint_hash": "hash-fp-2",
	} {
		if got, _ := saved[key].(string); got != want {
			t.Errorf("credential %s = %q, want %q", key, got, want)
		}
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/freebuff-oauth-result?state="+state, nil)
	handler.FreebuffOAuthResult(c)
	var resp struct {
		Done bool   `json:"done"`
		Name string `json:"name"`
	}
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &resp); errDecode != nil {
		t.Fatalf("decode result: %v", errDecode)
	}
	if !resp.Done || resp.Name != name {
		t.Fatalf("result = %+v, want done=true name=%s", resp, name)
	}
}

// A cancelled flow must not save anything, even if the code was authorised.
func TestFreebuffLoginWaiterStopsWhenCancelled(t *testing.T) {
	authDir := t.TempDir()
	authorised := true
	server := newFreebuffLoginStub(t, &authorised)
	client := &freebuffLoginClient{baseURL: server.URL, httpClient: server.Client()}
	handler := &Handler{cfg: &config.Config{AuthDir: authDir}}

	state := "fb-cancelled-state"
	RegisterOAuthSession(state, freebuffOAuthProvider)
	if !CancelOAuthSession(state) {
		t.Fatal("CancelOAuthSession reported no pending session")
	}

	handler.waitForFreebuffLogin(context.Background(), state, client, freebuffLoginIssued{
		FingerprintID: "fp-3", FingerprintHash: "hash-fp-3",
	})

	if entries, errRead := os.ReadDir(authDir); errRead == nil && len(entries) > 0 {
		t.Fatalf("auth dir gained %d entries after a cancelled flow, want none", len(entries))
	}
}

func TestFreebuffOAuthResult_ReportsFlowError(t *testing.T) {
	dir := t.TempDir()
	handler := &Handler{cfg: &config.Config{AuthDir: dir}}
	state := "fb-error-state"
	RegisterOAuthSession(state, freebuffOAuthProvider)
	SetOAuthSessionError(state, "Freebuff login timed out")

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/freebuff-oauth-result?state="+state, nil)
	handler.FreebuffOAuthResult(c)

	var resp struct {
		Done  bool   `json:"done"`
		Error string `json:"error"`
	}
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &resp); errDecode != nil {
		t.Fatalf("decode result: %v", errDecode)
	}
	if resp.Done || resp.Error != "Freebuff login timed out" {
		t.Fatalf("result = %+v, want done=false with the flow error", resp)
	}
}

func TestFreebuffCredentialFileNameIsSafe(t *testing.T) {
	cases := map[string]string{
		"user-42":                   "freebuff-user-42.json",
		"4f43c116-e2dd-4e66-a460-x": "freebuff-4f43c116-e2dd-4e66-a460-x.json",
		"../escape":                 "freebuff-escape.json",
		"":                          "freebuff-account.json",
		"a b/c":                     "freebuff-a_b_c.json",
		strings.Repeat("z", 60):     "freebuff-" + strings.Repeat("z", 40) + ".json",
	}
	for input, want := range cases {
		if got := freebuffCredentialFileName(input); got != want {
			t.Errorf("freebuffCredentialFileName(%q) = %q, want %q", input, got, want)
		}
	}
}
