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

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
)

// gateFixture installs the two registries the gate reads and returns a running
// engine with the middleware in front of a handler that echoes what it saw.
//
// The handler echoes the request body back, so the same test also proves the
// gate leaves the payload intact: a middleware that consumed the body would
// pass the entitlement check and then hand a truncated request downstream.
func gateFixture(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	keysPath := filepath.Join(dir, "user-keys.json")
	keys := map[string]any{
		"1001": map[string]any{"key": "sk-paid", "username": "paid"},
		"1002": map[string]any{"key": "sk-plain", "username": "plain"},
		"1003": map[string]any{"key": "sk-off", "username": "off"},
	}
	writeGateJSON(t, keysPath, keys)
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })

	credsPath := filepath.Join(dir, "user-creds.json")
	creds := map[string]any{
		// Measured for gemini-4: the family is open to its owner.
		"u1-beta.json": map[string]any{"owner_id": "1001", "account_type": "free-beta", "gemini4": true, "liveness": "active"},
		// A plain plan label: healthy, but nothing measured it for gemini-4.
		"u2-plain.json": map[string]any{"owner_id": "1002", "account_type": "pro", "liveness": "active"},
		// Measured but switched off in the pool: the flag must not outlive the
		// switch.
		"u3-off.json": map[string]any{"owner_id": "1003", "account_type": "pro-paid", "gemini4": true, "liveness": "active", "disabled": true},
	}
	writeGateJSON(t, credsPath, creds)
	t.Setenv(logging.UserCredsFileEnv(), credsPath)
	logging.ConfigureUserCredsFile(credsPath)
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })

	server := &Server{}
	engine := gin.New()
	engine.Use(server.gemini4EntitlementMiddleware())
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		raw, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"received": string(raw)})
	})
	return engine
}

func writeGateJSON(t *testing.T, path string, payload any) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func doGateRequest(engine *gin.Engine, key, model string) *httptest.ResponseRecorder {
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec
}

// TestGemini4EntitlementMiddleware is the caller-side half of the gate: the
// scheduler can only refuse to *route* the family, and the shared pool would
// still let a caller with no tagged credential of its own ride someone else's.
func TestGemini4EntitlementMiddleware(t *testing.T) {
	engine := gateFixture(t)

	tests := []struct {
		name    string
		key     string
		model   string
		want    int
		wantErr string
	}{
		{
			name:  "tagged caller is admitted",
			key:   "sk-paid",
			model: "gemini-4-argon-high",
			want:  http.StatusOK,
		},
		{
			name:    "plain pro caller is refused",
			key:     "sk-plain",
			model:   "gemini-4-argon-high",
			want:    http.StatusForbidden,
			wantErr: "gemini4_credential_required",
		},
		{
			name:    "a tagged credential that the pool disabled does not admit its owner",
			key:     "sk-off",
			model:   "gemini-4-argon-high",
			want:    http.StatusForbidden,
			wantErr: "gemini4_credential_required",
		},
		{
			name:  "another family is untouched for the same caller",
			key:   "sk-plain",
			model: "gemini-3.7-flash-high",
			want:  http.StatusOK,
		},
		{
			// The family match is on segment boundaries: gemini-40 is not
			// gemini-4, and gating it would refuse a model that has nothing to
			// do with the tag.
			name:  "a neighbouring name is not the family",
			key:   "sk-plain",
			model: "gemini-40-argon",
			want:  http.StatusOK,
		},
		{
			// A plain proxy key carries no Discord identity, so there is no
			// credential registry to consult. The scheduler still refuses to
			// route gemini-4 to an untagged credential, so this is not a hole in
			// the pool — it is a caller the gate cannot place.
			name:  "a caller with no gateway identity passes through",
			key:   "",
			model: "gemini-4-argon-high",
			want:  http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := doGateRequest(engine, tt.key, tt.model)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tt.want, rec.Body.String())
			}
			if tt.wantErr == "" {
				// The gate must not eat the payload it inspected.
				if !strings.Contains(rec.Body.String(), `\"model\":\"`+tt.model+`\"`) {
					t.Fatalf("downstream did not receive the original body: %s", rec.Body.String())
				}
				return
			}
			var payload struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
					Param   string `json:"param"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode refusal: %v (body: %s)", err, rec.Body.String())
			}
			if payload.Error.Code != tt.wantErr {
				t.Fatalf("error code = %q, want %q", payload.Error.Code, tt.wantErr)
			}
			if payload.Error.Param != "model" {
				t.Fatalf("error param = %q, want \"model\"", payload.Error.Param)
			}
			// The refusal has to be actionable: it names the family and the one
			// place the caller can fix it.
			for _, want := range []string{"gemini-4", "portal"} {
				if !strings.Contains(payload.Error.Message, want) {
					t.Fatalf("refusal does not mention %q: %q", want, payload.Error.Message)
				}
			}
		})
	}
}

// TestGemini4EntitlementMiddlewareReadsNativePathModel covers the route shape
// that carries the model in the URL instead of the body: the native Gemini API.
// A gate that only read the body would silently let every native call through.
func TestGemini4EntitlementMiddlewareReadsNativePathModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	keysPath := filepath.Join(dir, "user-keys.json")
	writeGateJSON(t, keysPath, map[string]any{
		"1002": map[string]any{"key": "sk-plain", "username": "plain"},
	})
	t.Setenv(logging.UserKeysFileEnv(), keysPath)
	logging.ConfigureUserKeysFile(keysPath)
	t.Cleanup(func() { logging.ConfigureUserKeysFile("") })

	credsPath := filepath.Join(dir, "user-creds.json")
	writeGateJSON(t, credsPath, map[string]any{
		"u2-plain.json": map[string]any{"owner_id": "1002", "account_type": "free-tier", "liveness": "active"},
	})
	t.Setenv(logging.UserCredsFileEnv(), credsPath)
	logging.ConfigureUserCredsFile(credsPath)
	t.Cleanup(func() { logging.ConfigureUserCredsFile("") })

	server := &Server{}
	engine := gin.New()
	engine.Use(server.gemini4EntitlementMiddleware())
	engine.POST("/v1beta/models/*action", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodPost,
		"/v1beta/models/gemini-4-argon:generateContent",
		strings.NewReader(`{"contents":[{"parts":[{"text":"hi"}]}]}`))
	req.Header.Set("Authorization", "Bearer sk-plain")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("native-path gemini-4 call = %d, want 403 (body: %s)", rec.Code, rec.Body.String())
	}

	// The same caller on a neighbouring family still passes, which proves the
	// refusal came from the family check and not from the route shape.
	req = httptest.NewRequest(http.MethodPost,
		"/v1beta/models/gemini-3.7-flash:generateContent",
		strings.NewReader(`{"contents":[{"parts":[{"text":"hi"}]}]}`))
	req.Header.Set("Authorization", "Bearer sk-plain")
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("native-path gemini-3.7 call = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
}
