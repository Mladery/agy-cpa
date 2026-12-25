package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
)

func TestAccountQuotaStoreCountAndSnapshot(t *testing.T) {
	st := &accountDailyQuotaStore{}
	defer func() {
		// reset the package-level singleton so other tests start clean
		accountQuotaStore = &accountDailyQuotaStore{}
	}()

	if got := st.used("user-a", "gemini"); got != 0 {
		t.Fatalf("initial used = %d, want 0", got)
	}
	st.countSuccess("user-a", "gemini")
	st.countSuccess("user-a", "gemini")
	st.countSuccess("user-a", "claude") // separate family must not share the budget
	st.countSuccess("user-b", "gemini")
	if got := st.used("user-a", "gemini"); got != 2 {
		t.Fatalf("user-a gemini used = %d, want 2", got)
	}
	if got := st.used("user-a", "claude"); got != 1 {
		t.Fatalf("user-a claude used = %d, want 1", got)
	}
	snap := st.snapshot()
	if snap["user-a|gemini"] != 2 || snap["user-a|claude"] != 1 || snap["user-b|gemini"] != 1 || len(snap) != 3 {
		t.Fatalf("snapshot = %v, want {user-a|gemini:2, user-a|claude:1, user-b|gemini:1}", snap)
	}
}

// The daily quota day boundary must follow Beijing time (UTC+8), not the
// server's local timezone: UTC 16:00 is exactly Beijing midnight, so the key
// rolls over there.
func TestQuotaDayKeyBeijingBoundary(t *testing.T) {
	utc := time.UTC
	cases := []struct {
		when time.Time
		want string
	}{
		{time.Date(2026, 9, 9, 15, 59, 59, 0, utc), "2026-09-09"},
		{time.Date(2026, 9, 9, 16, 0, 0, 0, utc), "2026-09-10"},
		{time.Date(2026, 9, 9, 4, 0, 0, 0, utc), "2026-09-09"}, // Beijing 12:00 same day
		{time.Date(2026, 9, 9, 23, 59, 59, 0, utc), "2026-09-10"},
	}
	for _, tc := range cases {
		if got := quotaDayKey(tc.when); got != tc.want {
			t.Fatalf("quotaDayKey(%v) = %q, want %q", tc.when, got, tc.want)
		}
	}
}

func TestQuotaCountKeyParsing(t *testing.T) {
	day, userID, family, ok := parseQuotaCountKey("2026-08-30|1001|gemini")
	if !ok || day != "2026-08-30" || userID != "1001" || family != "gemini" {
		t.Fatalf("parse = %q %q %q %v", day, userID, family, ok)
	}
	// legacy 2-part key (pre-family format) must be rejected
	if _, _, _, ok := parseQuotaCountKey("2026-08-30|1001"); ok {
		t.Fatal("legacy 2-part key must be rejected")
	}
}

func TestAccountQuotaStorePersistsAndReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota.json")
	st := &accountDailyQuotaStore{path: path, pathSet: true}
	st.countSuccess("user-a", "gemini")
	st.mu.Lock()
	st.flushLocked()
	st.mu.Unlock()

	// A fresh store pointing at the same file should reload today's counts.
	st2 := &accountDailyQuotaStore{path: path, pathSet: true}
	if got := st2.used("user-a", "gemini"); got != 1 {
		t.Fatalf("reloaded used = %d, want 1", got)
	}
	if got := st2.used("user-a", "claude"); got != 0 {
		t.Fatalf("claude family must not inherit gemini counts; used = %d", got)
	}
	// Reset the package-level singleton (the store was created directly above).
	accountQuotaStore = &accountDailyQuotaStore{}
}

// TestAccountQuotaStoreResolvesOwnPath locks in the production persistence
// chain: a bare store must resolve its own file path (via WRITABLE_PATH),
// flush to it, and a fresh store (like a restarted process) must reload the
// counts. This was broken for a long time because resolvePath was never called
// outside tests, so every restart wiped all accounts' daily usage.
func TestAccountQuotaStoreResolvesOwnPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WRITABLE_PATH", dir)
	cfg := &config.Config{}

	st := &accountDailyQuotaStore{}
	path := st.resolvePath(cfg)
	if path == "" {
		t.Fatal("resolvePath returned an empty path")
	}
	st.countSuccess("user-a", "gemini")
	st.mu.Lock()
	st.flushLocked()
	st.mu.Unlock()

	st2 := &accountDailyQuotaStore{}
	path2 := st2.resolvePath(cfg)
	if path2 != path {
		t.Fatalf("second resolve = %q, want %q", path2, path)
	}
	if got := st2.used("user-a", "gemini"); got != 1 {
		t.Fatalf("reloaded used = %d, want 1", got)
	}
}

// TestAccountDailyQuotaCountsNativeGeminiPath is the regression test for the
// "Gemini quota sometimes does not move" report: the native Gemini API carries
// the model in the URL path (/v1beta/models/<model>:generateContent) and sends no
// model field in the body. Reading only the body grouped those calls under no
// family at all, so the call neither consumed quota nor ever hit the limit.
func TestAccountDailyQuotaCountsNativeGeminiPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	keysPath := filepath.Join(dir, "user-keys.json")
	writeTestJSON(t, keysPath, map[string]any{
		"1001": map[string]any{"key": "sk-user-1", "username": "alice"},
	})
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })
	t.Setenv(logging.UserCredsFileEnv(), "")
	logging.ConfigureUserCredsFile("")

	cfg := &config.Config{
		SDKConfig: config.SDKConfig{
			APIKeys: []string{"test-key"},
			AccountDailyQuota: config.AccountDailyQuotaConfig{
				Enabled: true,
				Initial: 1, // exactly one successful gemini call per day
			},
		},
	}
	server := &Server{cfg: cfg}
	defer func() { accountQuotaStore = &accountDailyQuotaStore{} }()

	engine := gin.New()
	engine.Use(server.accountDailyQuotaMiddleware())
	// The native Gemini route shape: the model is a path parameter, the body has
	// no model field.
	engine.POST("/v1beta/models/*action", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"candidates": []any{}})
	})

	do := func() int {
		req := httptest.NewRequest(http.MethodPost,
			"/v1beta/models/gemini-2.5-pro:generateContent",
			strings.NewReader(`{"contents":[{"parts":[{"text":"hi"}]}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-user-1")
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code
	}

	if code := do(); code != http.StatusOK {
		t.Fatalf("first native gemini call status = %d, want 200", code)
	}
	if got := accountQuotaStore.used("1001", "gemini"); got != 1 {
		t.Fatalf("used after one native gemini call = %d, want 1 (the call must consume quota)", got)
	}
	if code := do(); code != http.StatusTooManyRequests {
		t.Fatalf("second native gemini call status = %d, want 429 (budget 1)", code)
	}
}

// A body-carried model must still win over the path, so the OpenAI-shaped routes
// keep resolving the family they always did.
func TestReadRequestBodyModelPrefersBodyThenPath(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
		want string
	}{
		{"body wins", "/v1beta/models/gemini-2.5-pro:generateContent", `{"model":"claude-sonnet-4"}`, "claude-sonnet-4"},
		{"body only", "/v1/chat/completions", `{"model":"gemini-2.5-pro"}`, "gemini-2.5-pro"},
		{"path only", "/v1beta/models/gemini-2.5-pro:generateContent", `{"contents":[]}`, "gemini-2.5-pro"},
		{"path without method", "/v1beta/models/gemini-2.5-flash", `{"contents":[]}`, "gemini-2.5-flash"},
		{"nothing", "/v1/chat/completions", `{"messages":[]}`, ""},
		{"empty body", "/v1/chat/completions", ``, ""},
		{"unrelated models segment", "/api/models/gemini-2.5-pro", `{}`, ""},
		// The GET form carries no payload and no model reference, so it must not be
		// read as one (it would otherwise count a metadata read as a call).
		{"get model metadata", "/v1beta/models/gemini-2.5-pro", ``, ""},
		{"get model metadata with body", "/v1beta/models/gemini-2.5-pro", `{}`, "gemini-2.5-pro"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			ctx.Request = req
			if got := readRequestBodyModel(ctx); got != tc.want {
				t.Fatalf("readRequestBodyModel(%s, %s) = %q, want %q", tc.path, tc.body, got, tc.want)
			}
			// The body must survive the read, otherwise the handler cannot bind it.
			if tc.body == "" {
				return
			}
			restored, errRead := io.ReadAll(ctx.Request.Body)
			if errRead != nil {
				t.Fatalf("read restored body: %v", errRead)
			}
			if string(restored) != tc.body {
				t.Fatalf("body after model read = %q, want %q", string(restored), tc.body)
			}
		})
	}
}

func TestAccountDailyQuotaMiddlewareSeparatesFamilies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	keysPath := filepath.Join(dir, "user-keys.json")
	writeTestJSON(t, keysPath, map[string]any{
		"1001": map[string]any{"key": "sk-user-1", "username": "alice"},
	})
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })
	t.Setenv(logging.UserCredsFileEnv(), "")
	logging.ConfigureUserCredsFile("")

	cfg := &config.Config{
		SDKConfig: config.SDKConfig{
			APIKeys: []string{"test-key"},
			AccountDailyQuota: config.AccountDailyQuotaConfig{
				Enabled:       true,
				Initial:       1, // one gemini/other call per day
				ClaudeInitial: 1, // one claude call per day (independent)
			},
		},
	}
	server := &Server{cfg: cfg}
	defer func() { accountQuotaStore = &accountDailyQuotaStore{} }()

	engine := gin.New()
	engine.Use(server.accountDailyQuotaMiddleware())
	engine.POST("/ok", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	do := func(model string) int {
		req := httptest.NewRequest(http.MethodPost, "/ok", strings.NewReader(`{"model":"`+model+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-user-1")
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code
	}

	// Gemini budget (1) exhausted by the first gemini call...
	if code := do("gemini-2.5-pro"); code != http.StatusOK {
		t.Fatalf("first gemini status = %d, want 200", code)
	}
	if code := do("gemini-2.5-pro"); code != http.StatusTooManyRequests {
		t.Fatalf("second gemini status = %d, want 429", code)
	}
	// ...but the claude budget is untouched.
	if code := do("claude-sonnet-4"); code != http.StatusOK {
		t.Fatalf("first claude status = %d, want 200", code)
	}
	if code := do("claude-sonnet-4"); code != http.StatusTooManyRequests {
		t.Fatalf("second claude status = %d, want 429", code)
	}
}

func TestAccountDailyQuotaMiddlewareCountsSuccessOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	// user-keys.json: api key -> discord account
	keysPath := filepath.Join(dir, "user-keys.json")
	writeTestJSON(t, keysPath, map[string]any{
		"1001": map[string]any{"key": "sk-user-1", "username": "alice"},
		"1002": map[string]any{"key": "sk-user-2", "username": "bob"},
	})
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })

	// user-creds.json: alice owns one free credential -> budget = initial + freeBonus
	credsPath := filepath.Join(dir, "user-creds.json")
	writeTestJSON(t, credsPath, map[string]any{
		"free-1.json": map[string]any{"owner_id": "1001", "owner_name": "alice", "account_type": "free-tier", "status": "active"},
		"pro-1.json":  map[string]any{"owner_id": "1002", "owner_name": "bob", "account_type": "pro", "status": "active"},
	})
	t.Setenv(logging.UserCredsFileEnv(), credsPath)
	logging.ConfigureUserCredsFile(credsPath)
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })

	cfg := &config.Config{
		SDKConfig: config.SDKConfig{
			APIKeys: []string{"test-key"},
			AccountDailyQuota: config.AccountDailyQuotaConfig{
				Enabled:   true,
				Initial:   2,
				FreeBonus: 1,
				ProBonus:  3,
			},
		},
	}
	server := &Server{cfg: cfg}
	defer func() { accountQuotaStore = &accountDailyQuotaStore{} }()

	engine := gin.New()
	engine.Use(server.accountDailyQuotaMiddleware())
	engine.POST("/ok", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	engine.POST("/fail", func(c *gin.Context) { c.JSON(http.StatusInternalServerError, gin.H{"err": "boom"}) })

	do := func(user, path string) int {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"gemini-2.5-pro"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+user)
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code
	}

	// alice budget = 2 initial + 1 free bonus = 3
	// bob budget = 2 initial + 3 pro bonus = 5
	if code := do("sk-user-1", "/fail"); code != http.StatusInternalServerError {
		t.Fatalf("failure request status = %d, want 500", code)
	}
	if got := accountQuotaStore.used("1001", "gemini"); got != 0 {
		t.Fatalf("failure must not count; used = %d, want 0", got)
	}

	for i := 0; i < 3; i++ {
		if code := do("sk-user-1", "/ok"); code != http.StatusOK {
			t.Fatalf("alice request %d status = %d, want 200", i, code)
		}
	}
	// 4th request exceeds alice's budget of 3
	if code := do("sk-user-1", "/ok"); code != http.StatusTooManyRequests {
		t.Fatalf("alice over-budget status = %d, want 429", code)
	}
	// bob is unaffected
	if code := do("sk-user-2", "/ok"); code != http.StatusOK {
		t.Fatalf("bob status = %d, want 200", code)
	}
}

// TestAccountDailyQuotaMiddlewareExemptsGemAppModels pins the billing rule for
// the Gemini App channel: robin- models run in the caller's own browser on the
// caller's own Google account, so an exhausted site budget must not refuse them
// and a successful call must not be filed into a family.
func TestAccountDailyQuotaMiddlewareExemptsGemAppModels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	keysPath := filepath.Join(dir, "user-keys.json")
	writeTestJSON(t, keysPath, map[string]any{
		"1001": map[string]any{"key": "sk-user-1", "username": "alice"},
	})
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })

	cfg := &config.Config{
		SDKConfig: config.SDKConfig{
			APIKeys: []string{"test-key"},
			AccountDailyQuota: config.AccountDailyQuotaConfig{
				Enabled: true,
				Initial: 1,
			},
		},
	}
	server := &Server{cfg: cfg}
	defer func() { accountQuotaStore = &accountDailyQuotaStore{} }()

	engine := gin.New()
	engine.Use(server.accountDailyQuotaMiddleware())
	engine.POST("/ok", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	do := func(model string) int {
		req := httptest.NewRequest(http.MethodPost, "/ok", strings.NewReader(`{"model":"`+model+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-user-1")
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code
	}

	// Spend the whole gemini budget (initial 1).
	if code := do("gemini-2.5-pro"); code != http.StatusOK {
		t.Fatalf("first gemini call status = %d, want 200", code)
	}
	if code := do("gemini-2.5-pro"); code != http.StatusTooManyRequests {
		t.Fatalf("gemini over-budget status = %d, want 429", code)
	}

	// The App channel stays open, and leaves no trace in the gemini counter.
	for i := 0; i < 2; i++ {
		if code := do("robin-gemini-3.8-flash"); code != http.StatusOK {
			t.Fatalf("robin call %d status = %d, want 200", i, code)
		}
	}
	if got := accountQuotaStore.used("1001", "gemini"); got != 1 {
		t.Fatalf("robin calls must not count; used = %d, want 1", got)
	}
}

func TestIsAISModelAlias(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		// Real aliases: <channel>-<10 hex>-<model>, one per AIS namespace.
		{"pg-5d5c04c7aa-gemini-4-hydrogen", true},
		{"bd-0123456789-gemini-3.8-flash", true},
		{"ap-abcdef1234-gemini-4-argon", true},
		{"PG-5D5C04C7AA-GEMINI-4-ARGON", true},
		{"  pg-5d5c04c7aa-gemini-2.5-pro  ", true},
		// The shorthand documented in the AIS header is NOT an alias: it has no
		// credential segment, so it can only be somebody's plain model id.
		{"pg-gemini-3.8-flash", false},
		{"gemini-2.5-pro", false},
		{"claude-opus-4-6", false},
		{"deepseek/deepseek-v4.1-flash", false},
		{"gpt-4o", false},
		{"", false},
		// Shape edge cases: short id missing, too short, too long, non-hex.
		{"pg-5d5c04c7aa", false},
		{"pg-5d5c04c7a-gemini-4-argon", false},
		{"pg-5d5c04c7aag-gemini-4-argon", false},
		{"pg-5d5c04c7zz-gemini-4-argon", false},
		{"ap-", false},
	}
	for _, tc := range cases {
		if got := isAISModelAlias(tc.model); got != tc.want {
			t.Fatalf("isAISModelAlias(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}
}

func TestRequestModelFamily(t *testing.T) {
	cases := []struct {
		model string
		want  string
	}{
		{"gemini-2.5-pro", "gemini"},
		{"Gemini-2.5-Flash", "gemini"},
		{"claude-sonnet-4", "claude"},
		{"claude-opus-4-1", "claude"},
		{"deepseek/deepseek-v4.1-flash", "deepseek"},
		{"deepseek/deepseek-v4-flash", "deepseek"},
		{"freebuff-deepseek/deepseek-v4.1-flash", "deepseek"},
		// The free tier spends upstream free quota, so it belongs to no family —
		// even when its name carries a family word. Without this, the Deepseek
		// variant was billed to a family whose base budget is 0 by design, i.e.
		// refused forever.
		{"deepseek-v4.1-flash-free", ""},
		{"DeepSeek-V4.1-Flash-Free", ""},
		{"big-pickle", ""},
		{"longcat-2.5-free", ""},
		{"mimo-v2.6-flash-free", ""},
		{"gpt-4o", ""},
		{"", ""},
		// AIS aliases spend the uploader's own Google quota, so they belong to no
		// family even though the model segment contains "gemini"/"claude".
		{"pg-5d5c04c7aa-gemini-4-hydrogen", ""},
		{"bd-5d5c04c7aa-claude-opus-4-6", ""},
		{"ap-5d5c04c7aa-gemini-4-argon", ""},
		// Gemini App models run in the caller's own browser on the caller's own
		// Google account: the site never pays for them, so they belong to no
		// family. The reverse control below keeps the bare id chargeable.
		{"robin-gemini-3.8-flash", ""},
		{"Robin-Gemini-Pro", ""},
		{"robin-3.8-flash", ""},
		// Reverse control: the bare model id is still charged normally.
		{"gemini-4-hydrogen", "gemini"},
		{"claude-opus-4-6", "claude"},
	}
	for _, tc := range cases {
		if got := requestModelFamily(tc.model); got != tc.want {
			t.Fatalf("requestModelFamily(%q) = %q, want %q", tc.model, got, tc.want)
		}
	}
}

func TestRequestModelWeight(t *testing.T) {
	cases := []struct {
		model string
		want  int
	}{
		{"claude-opus-4-6-thinking", 5},
		{"claude-opus-4-6", 5},
		{"claude-opus-4-5", 5},
		{"Claude-Opus-4-1", 5},
		{"claude-sonnet-4", 1},
		{"claude-haiku-4", 1},
		{"gemini-2.5-pro", 1},
		{"gpt-4o", 1},
		{"", 1},
	}
	for _, tc := range cases {
		if got := requestModelWeight(tc.model); got != tc.want {
			t.Fatalf("requestModelWeight(%q) = %d, want %d", tc.model, got, tc.want)
		}
	}
}

func TestAccountDailyQuotaMiddlewareOpusCostsFive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	keysPath := filepath.Join(dir, "user-keys.json")
	writeTestJSON(t, keysPath, map[string]any{
		"1001": map[string]any{"key": "sk-user-1", "username": "alice"},
	})
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })
	t.Setenv(logging.UserCredsFileEnv(), "")
	logging.ConfigureUserCredsFile("")

	// Claude budget of 5: five sonnet calls fit, but a single opus call
	// (weight 5) consumes the whole daily budget.
	cfg := &config.Config{
		SDKConfig: config.SDKConfig{
			APIKeys: []string{"test-key"},
			AccountDailyQuota: config.AccountDailyQuotaConfig{
				Enabled:       true,
				Initial:       100,
				ClaudeInitial: 5,
			},
		},
	}
	server := &Server{cfg: cfg}
	defer func() { accountQuotaStore = &accountDailyQuotaStore{} }()

	engine := gin.New()
	engine.Use(server.accountDailyQuotaMiddleware())
	engine.POST("/ok", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	do := func(model string) int {
		req := httptest.NewRequest(http.MethodPost, "/ok", strings.NewReader(`{"model":"`+model+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-user-1")
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code
	}

	// One opus call succeeds and consumes all 5 claude units.
	if code := do("claude-opus-4-6"); code != http.StatusOK {
		t.Fatalf("opus status = %d, want 200", code)
	}
	if got := accountQuotaStore.used("1001", "claude"); got != 5 {
		t.Fatalf("opus used = %d, want 5 (x5 weight)", got)
	}
	// The claude budget is exhausted by that single opus call.
	if code := do("claude-sonnet-4"); code != http.StatusTooManyRequests {
		t.Fatalf("post-opus sonnet status = %d, want 429", code)
	}

	// Gemini budget untouched (100) and weight stays 1 for gemini models.
	if code := do("gemini-2.5-flash"); code != http.StatusOK {
		t.Fatalf("gemini status = %d, want 200", code)
	}
	if got := accountQuotaStore.used("1001", "gemini"); got != 1 {
		t.Fatalf("gemini used = %d, want 1", got)
	}
}

// TestAccountDailyQuotaMiddlewareAISAliasExempt pins the exemption in both
// directions: the Gemini budget really does run out for a bare model id, and an
// AIS alias served by the user's own credential still passes and leaves the
// counter alone. A one-sided test would also pass if the middleware were simply
// refusing nothing.
func TestAccountDailyQuotaMiddlewareAISAliasExempt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	keysPath := filepath.Join(dir, "user-keys.json")
	writeTestJSON(t, keysPath, map[string]any{
		"1001": map[string]any{"key": "sk-user-1", "username": "alice"},
	})
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })
	t.Setenv(logging.UserCredsFileEnv(), "")
	logging.ConfigureUserCredsFile("")

	// One Gemini call per day, so the second bare call is provably refused.
	cfg := &config.Config{
		SDKConfig: config.SDKConfig{
			APIKeys: []string{"test-key"},
			AccountDailyQuota: config.AccountDailyQuotaConfig{
				Enabled: true,
				Initial: 1,
			},
		},
	}
	server := &Server{cfg: cfg}
	defer func() { accountQuotaStore = &accountDailyQuotaStore{} }()

	engine := gin.New()
	engine.Use(server.accountDailyQuotaMiddleware())
	engine.POST("/ok", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	do := func(model string) int {
		req := httptest.NewRequest(http.MethodPost, "/ok", strings.NewReader(`{"model":"`+model+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-user-1")
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code
	}

	if code := do("gemini-2.5-flash"); code != http.StatusOK {
		t.Fatalf("first bare gemini status = %d, want 200", code)
	}
	if got := accountQuotaStore.used("1001", "gemini"); got != 1 {
		t.Fatalf("bare gemini used = %d, want 1", got)
	}
	// Positive control: the budget is genuinely exhausted now.
	if code := do("gemini-2.5-flash"); code != http.StatusTooManyRequests {
		t.Fatalf("second bare gemini status = %d, want 429", code)
	}
	// AIS aliases must pass on an exhausted our-side budget and must not count.
	for _, alias := range []string{
		"pg-5d5c04c7aa-gemini-4-hydrogen",
		"bd-5d5c04c7aa-gemini-4-hydrogen",
		"ap-5d5c04c7aa-gemini-4-hydrogen",
	} {
		if code := do(alias); code != http.StatusOK {
			t.Fatalf("alias %s status = %d, want 200", alias, code)
		}
	}
	if got := accountQuotaStore.used("1001", "gemini"); got != 1 {
		t.Fatalf("gemini used after aliases = %d, want 1 (aliases must not count)", got)
	}
}

func TestAccountDailyQuotaMiddlewareDisabledByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := &Server{cfg: &config.Config{}}
	defer func() { accountQuotaStore = &accountDailyQuotaStore{} }()

	engine := gin.New()
	engine.Use(server.accountDailyQuotaMiddleware())
	engine.GET("/ok", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	rr := httptest.NewRecorder()
	engine.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("disabled middleware status = %d, want 200", rr.Code)
	}
	if got := accountQuotaStore.used("nobody", "gemini"); got != 0 {
		t.Fatalf("disabled middleware must not count; used = %d", got)
	}
}

func TestAccountQuotaBudget(t *testing.T) {
	dir := t.TempDir()
	credsPath := filepath.Join(dir, "user-creds.json")
	writeTestJSON(t, credsPath, map[string]any{
		"free-1.json":  map[string]any{"owner_id": "1001", "account_type": "free-tier", "status": "active"},
		"free-2.json":  map[string]any{"owner_id": "1001", "account_type": "free-tier", "status": "active"},
		"pro-1.json":   map[string]any{"owner_id": "1001", "account_type": "pro", "status": "active"},
		"elite-1.json": map[string]any{"owner_id": "1001", "account_type": "elite", "status": "active"},
	})
	t.Setenv(logging.UserCredsFileEnv(), credsPath)
	logging.ConfigureUserCredsFile(credsPath)
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })

	q := config.AccountDailyQuotaConfig{
		Initial: 10, FreeBonus: 5, ProBonus: 20,
		ClaudeInitial: 3, ClaudeFreeBonus: 1, ClaudeProBonus: 2,
		DeepseekInitial: 20, DeepseekFreeBonus: 0, DeepseekProBonus: 0,
	}
	server := &Server{cfg: &config.Config{}}
	// gemini / other use the general values: 10 + 2*5 + 2*20 = 60
	if got := server.accountQuotaBudget("1001", "gemini", q); got != 60 {
		t.Fatalf("gemini budget = %d, want %d", got, 60)
	}
	// claude uses its own values: 3 + 2*1 + 2*2 = 9, sharing the same bound creds
	if got := server.accountQuotaBudget("1001", "claude", q); got != 9 {
		t.Fatalf("claude budget = %d, want %d", got, 9)
	}
	// deepseek is a flat family: its 20 never moves with contributed credentials,
	// so an account holding four bound creds gets exactly the same 20 as one
	// holding none.
	if got := server.accountQuotaBudget("1001", "deepseek", q); got != 20 {
		t.Fatalf("deepseek budget with bound creds = %d, want 20", got)
	}
	// unknown users only get the base initial for their family
	if got := server.accountQuotaBudget("9999", "gemini", q); got != 10 {
		t.Fatalf("unknown gemini budget = %d, want 10", got)
	}
	if got := server.accountQuotaBudget("9999", "claude", q); got != 3 {
		t.Fatalf("unknown claude budget = %d, want 3", got)
	}
	if got := server.accountQuotaBudget("9999", "deepseek", q); got != 20 {
		t.Fatalf("unknown deepseek budget = %d, want 20", got)
	}
}

// The shipped Deepseek base is 0: the family carries no allowance of its own and
// is earned per live Freebuff credential. Both tier bonuses default to 0 as well,
// so contributed Antigravity credentials never move it.
func TestDefaultDeepseekBudgetIsZeroAndEarnedPerCredential(t *testing.T) {
	if config.DefaultDeepseekDailyBudget != 0 {
		t.Fatalf("DefaultDeepseekDailyBudget = %d, want 0 (the family is earned per Freebuff credential)", config.DefaultDeepseekDailyBudget)
	}
	var q config.AccountDailyQuotaConfig
	q.DeepseekInitial = config.DefaultDeepseekDailyBudget
	q.DeepseekFreebuffBonus = config.DefaultDeepseekFreebuffBonus
	server := &Server{cfg: &config.Config{}}
	if got := server.accountQuotaBudget("1001", config.QuotaFamilyDeepseek, q); got != 0 {
		t.Fatalf("deepseek default budget = %d, want 0", got)
	}
	// The family is part of the canonical enumeration, so accounting, the usage
	// rows and the reset sweep all see it.
	found := false
	for _, family := range config.QuotaFamilies {
		if family == config.QuotaFamilyDeepseek {
			found = true
		}
	}
	if !found {
		t.Fatalf("config.QuotaFamilies = %v, want it to contain %q", config.QuotaFamilies, config.QuotaFamilyDeepseek)
	}
}

// The Deepseek family pays a provider-specific bonus: each *live* bound Freebuff
// credential adds DeepseekFreebuffBonus. The point of the separate counter is
// that the shared tier counts cannot tell a Freebuff credential from an
// Antigravity one, so an AGY contribution must not move the family while a
// Freebuff contribution must. Since the base ships as 0, the bonus is the
// family's entire allowance.
func TestDeepseekBudgetRewardsOnlyLiveFreebuffCreds(t *testing.T) {
	dir := t.TempDir()
	credsPath := filepath.Join(dir, "user-creds.json")
	writeTestJSON(t, credsPath, map[string]any{
		// 2001: two AGY free-tier contributions, one live Freebuff, one disabled
		// Freebuff. Only the live Freebuff may move the Deepseek family.
		"agy-1.json":        map[string]any{"owner_id": "2001", "account_type": "free-tier", "status": "active"},
		"agy-2.json":        map[string]any{"owner_id": "2001", "account_type": "free-tier", "status": "active"},
		"freebuff-1.json":   map[string]any{"owner_id": "2001", "account_type": "freebuff", "liveness": "active"},
		"freebuff-off.json": map[string]any{"owner_id": "2001", "account_type": "freebuff", "liveness": "active", "disabled": true},
		// 2002: AGY credentials only, so the family must stay at its zero base.
		"agy-3.json": map[string]any{"owner_id": "2002", "account_type": "free-tier", "status": "active"},
		// 2004: two live Freebuff credentials, so the bonus applies twice.
		"freebuff-a.json": map[string]any{"owner_id": "2004", "account_type": "freebuff", "liveness": "active"},
		"freebuff-b.json": map[string]any{"owner_id": "2004", "account_type": "freebuff", "liveness": "active"},
	})
	t.Setenv(logging.UserCredsFileEnv(), credsPath)
	logging.ConfigureUserCredsFile(credsPath)
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })

	q := config.AccountDailyQuotaConfig{
		DeepseekInitial:       config.DefaultDeepseekDailyBudget,
		DeepseekFreebuffBonus: config.DefaultDeepseekFreebuffBonus,
	}
	server := &Server{cfg: &config.Config{}}
	// 0 base + 1 live freebuff * 50. The AGY pair and the disabled Freebuff add 0.
	if got := server.accountQuotaBudget("2001", config.QuotaFamilyDeepseek, q); got != 50 {
		t.Fatalf("deepseek budget with one live freebuff = %d, want 50", got)
	}
	// AGY-only account: the shared free-tier count is 1, but the family pays no
	// tier bonus, so it keeps the zero base.
	if got := server.accountQuotaBudget("2002", config.QuotaFamilyDeepseek, q); got != 0 {
		t.Fatalf("deepseek budget with AGY only = %d, want 0", got)
	}
	// Nothing bound at all: the zero base.
	if got := server.accountQuotaBudget("2003", config.QuotaFamilyDeepseek, q); got != 0 {
		t.Fatalf("deepseek budget with no creds = %d, want 0", got)
	}
	// The bonus is per credential, not per account.
	if got := server.accountQuotaBudget("2004", config.QuotaFamilyDeepseek, q); got != 100 {
		t.Fatalf("deepseek budget with two live freebuff = %d, want 100", got)
	}
	// The rule is Deepseek-only: the general family ignores Freebuff entirely.
	general := config.AccountDailyQuotaConfig{Initial: 10, FreeBonus: 5}
	if got := server.accountQuotaBudget("2004", config.QuotaFamilyGemini, general); got != 20 {
		t.Fatalf("gemini budget with two freebuff = %d, want 20 (2 free-tier * 5)", got)
	}
}

// A zero budget is a hard zero: reading a cleared initial as "unlimited" would
// hand unbounded calls to exactly the accounts that contributed nothing. The
// paired gemini/claude assertions prove the same reading now holds for every
// family, and bob's earned allowance proves the refusal is not simply "always
// blocked".
func TestDeepseekZeroBudgetDeniesInsteadOfGrantingUnlimited(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	keysPath := filepath.Join(dir, "user-keys.json")
	writeTestJSON(t, keysPath, map[string]any{
		"1001": map[string]any{"key": "sk-user-1", "username": "alice"},
		"1002": map[string]any{"key": "sk-user-2", "username": "bob"},
	})
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })

	// bob contributed one live Freebuff credential; alice contributed nothing.
	credsPath := filepath.Join(dir, "user-creds.json")
	writeTestJSON(t, credsPath, map[string]any{
		"freebuff-b.json": map[string]any{"owner_id": "1002", "owner_name": "bob", "account_type": "freebuff", "liveness": "active"},
	})
	t.Setenv(logging.UserCredsFileEnv(), credsPath)
	logging.ConfigureUserCredsFile(credsPath)
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })

	cfg := &config.Config{
		SDKConfig: config.SDKConfig{
			APIKeys: []string{"test-key"},
			AccountDailyQuota: config.AccountDailyQuotaConfig{
				Enabled:               true,
				Initial:               0,
				ClaudeInitial:         0,
				DeepseekInitial:       config.DefaultDeepseekDailyBudget,
				DeepseekFreebuffBonus: config.DefaultDeepseekFreebuffBonus,
			},
		},
	}
	server := &Server{cfg: cfg}
	defer func() { accountQuotaStore = &accountDailyQuotaStore{} }()

	engine := gin.New()
	engine.Use(server.accountDailyQuotaMiddleware())
	engine.POST("/ok", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	do := func(key, model string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/ok", strings.NewReader(`{"model":"`+model+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code, rr.Body.String()
	}

	// alice has no Deepseek allowance at all, and the refusal says so...
	if code, body := do("sk-user-1", "deepseek-chat"); code != http.StatusTooManyRequests {
		t.Fatalf("deepseek with a zero budget = %d, want 429; body=%s", code, body)
	} else if !strings.Contains(body, "no daily call quota") {
		t.Fatalf("refusal must say the family has no quota, body=%s", body)
	}
	// ...and the same zero initial is a hard zero on every other family too: a
	// cleared initial no longer suspends the check, so the request is refused
	// rather than handed an unbounded quota.
	if code, body := do("sk-user-1", "gemini-2.5-pro"); code != http.StatusTooManyRequests {
		t.Fatalf("gemini with a zero initial = %d, want 429 (zero is a hard zero); body=%s", code, body)
	}
	if code, body := do("sk-user-1", "claude-sonnet-4"); code != http.StatusTooManyRequests {
		t.Fatalf("claude with a zero initial = %d, want 429 (zero is a hard zero); body=%s", code, body)
	}
	// bob's contribution buys him the family: 1 live Freebuff * 50.
	if code, body := do("sk-user-2", "deepseek-chat"); code != http.StatusOK {
		t.Fatalf("deepseek with one live freebuff credential = %d, want 200; body=%s", code, body)
	}
	// ...and the allowance is finite: at the earned limit the wording switches
	// back to the ordinary limit message.
	accountQuotaStore = &accountDailyQuotaStore{}
	accountQuotaStore.countSuccessN("1002", config.QuotaFamilyDeepseek, int64(config.DefaultDeepseekFreebuffBonus))
	if code, body := do("sk-user-2", "deepseek-chat"); code != http.StatusTooManyRequests {
		t.Fatalf("deepseek at its earned limit = %d, want 429; body=%s", code, body)
	} else if !strings.Contains(body, "daily call limit reached") {
		t.Fatalf("limit refusal wording lost, body=%s", body)
	}
}

// TestAccountUsageCacheServesFreshThenRebuilds verifies the usage endpoint's
// short-TTL cache: repeated calls within the TTL serve the cached body (so the
// handler does not re-walk the account registry), and a stale entry is rebuilt.
func TestAccountUsageCacheServesFreshThenRebuilds(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := &Server{cfg: &config.Config{SDKConfig: config.SDKConfig{AccountDailyQuota: config.AccountDailyQuotaConfig{Enabled: true, Initial: 10}}}}
	defer func() {
		accountQuotaStore = &accountDailyQuotaStore{}
		accountUsageCache = &accountQuotaUsageCache{}
	}()

	// Simulate one registered gateway account.
	keysPath := filepath.Join(t.TempDir(), "user-keys.json")
	if err := os.WriteFile(keysPath, []byte(`{"1001":{"key":"sk-abc","username":"alice"}}`), 0o600); err != nil {
		t.Fatalf("write user-keys: %v", err)
	}
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })

	engine := gin.New()
	engine.GET("/usage", server.handleAccountDailyQuotaUsage)

	get := func() (int, string) {
		req := httptest.NewRequest(http.MethodGet, "/usage", nil)
		rr := httptest.NewRecorder()
		engine.ServeHTTP(rr, req)
		return rr.Code, rr.Body.String()
	}

	code, body := get()
	if code != http.StatusOK {
		t.Fatalf("first usage status = %d, want 200", code)
	}
	if !strings.Contains(body, "\"1001\"") {
		t.Fatalf("first usage body missing account row: %s", body)
	}

	// Second call within the TTL must be served from cache (identical body).
	code2, body2 := get()
	if code2 != http.StatusOK || body2 != body {
		t.Fatalf("cached usage mismatch: code=%d body=%q vs %q", code2, body2, body)
	}

	// Aging the cache past the TTL forces a rebuild that still returns 200.
	accountUsageCache.mu.Lock()
	accountUsageCache.at = time.Now().Add(-2 * accountQuotaUsageTTL)
	accountUsageCache.mu.Unlock()
	code3, _ := get()
	if code3 != http.StatusOK {
		t.Fatalf("stale-rebuild usage status = %d, want 200", code3)
	}
}

func writeTestJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
