package management

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func TestGetOpenAICompatIncludesDisableCooling(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")

	requestRetry := 0
	disableCooling := true
	h := NewHandlerWithoutConfigFilePath(&config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name:    "Mimo CN",
				BaseURL: "https://token-plan-cn.xiaomimimo.com/v1",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{
					{APIKey: "test-key"},
				},
				Models: []config.OpenAICompatibilityModel{
					{Name: "mimo-v2.5", Alias: ""},
				},
				SupportPromptCacheKey: true,
				DisableCooling:        &disableCooling,
				RequestRetry:          &requestRetry,
			},
		},
	}, nil)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/openai-compatibility", nil)
	h.GetOpenAICompat(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d with body %s", http.StatusOK, rec.Code, rec.Body.String())
	}

	var body struct {
		OpenAICompatibility []struct {
			SupportPromptCacheKey *bool `json:"support-prompt-cache-key"`
			DisableCooling        *bool `json:"disable-cooling"`
			RequestRetry          *int  `json:"request-retry"`
		} `json:"openai-compatibility"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(body.OpenAICompatibility) != 1 {
		t.Fatalf("expected 1 openai-compatibility entry, got %d", len(body.OpenAICompatibility))
	}
	if body.OpenAICompatibility[0].SupportPromptCacheKey == nil || !*body.OpenAICompatibility[0].SupportPromptCacheKey {
		t.Fatalf("expected support-prompt-cache-key to be present and true, got %#v", body.OpenAICompatibility[0].SupportPromptCacheKey)
	}
	if body.OpenAICompatibility[0].DisableCooling == nil || !*body.OpenAICompatibility[0].DisableCooling {
		t.Fatalf("expected disable-cooling to be present and true, got %#v", body.OpenAICompatibility[0].DisableCooling)
	}
	if body.OpenAICompatibility[0].RequestRetry == nil || *body.OpenAICompatibility[0].RequestRetry != 0 {
		t.Fatalf("expected request-retry to be present and 0, got %#v", body.OpenAICompatibility[0].RequestRetry)
	}
}

// TestOpenAICompatPassthroughRoundTrips guards the read-modify-write cycle that
// management clients perform: a flag the list response drops is silently erased
// when that client writes the list back, and the channel loses header
// passthrough without anyone noticing.
func TestOpenAICompatPassthroughRoundTrips(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")

	path := filepath.Join(t.TempDir(), "config.yaml")
	const seeded = `port: 8317
openai-compatibility:
  - name: wf-deadbeef
    base-url: https://gw.example.test/v1
    api-key-entries:
      - api-key: sk-upstream
        proxy-url: direct
    models:
      - name: gemini-3-flash-preview
        alias: wf-deadbeef-gemini-3-flash-preview
    passthrough-client-headers: true
`
	if err := os.WriteFile(path, []byte(seeded), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.OpenAICompatibility[0].PassthroughClientHeaders {
		t.Fatalf("fixture did not parse passthrough-client-headers")
	}
	h := NewHandler(cfg, path, nil)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/openai-compatibility", nil)
	h.GetOpenAICompat(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d with body %s", http.StatusOK, rec.Code, rec.Body.String())
	}

	var body struct {
		OpenAICompatibility []struct {
			PassthroughClientHeaders *bool `json:"passthrough-client-headers"`
		} `json:"openai-compatibility"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(body.OpenAICompatibility) != 1 {
		t.Fatalf("expected 1 openai-compatibility entry, got %d", len(body.OpenAICompatibility))
	}
	if body.OpenAICompatibility[0].PassthroughClientHeaders == nil || !*body.OpenAICompatibility[0].PassthroughClientHeaders {
		t.Fatalf("expected passthrough-client-headers to be present and true, got %#v", body.OpenAICompatibility[0].PassthroughClientHeaders)
	}

	// Feed the list back verbatim, the way a read-modify-write client would.
	var putBody []config.OpenAICompatibility
	if err := json.Unmarshal(rec.Body.Bytes(), &struct {
		Items *[]config.OpenAICompatibility `json:"openai-compatibility"`
	}{Items: &putBody}); err != nil {
		t.Fatalf("failed to decode list for write-back: %v", err)
	}
	payload, err := json.Marshal(putBody)
	if err != nil {
		t.Fatalf("failed to encode write-back body: %v", err)
	}
	rec = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPut, "/v0/management/openai-compatibility", bytes.NewReader(payload))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.PutOpenAICompat(ctx)
	if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
		t.Fatalf("expected write-back to succeed, got %d with body %s", rec.Code, rec.Body.String())
	}

	saved := h.cfg
	if len(saved.OpenAICompatibility) != 1 {
		t.Fatalf("expected 1 entry after write-back, got %d", len(saved.OpenAICompatibility))
	}
	if !saved.OpenAICompatibility[0].PassthroughClientHeaders {
		t.Fatalf("passthrough-client-headers was dropped by the round trip")
	}
	onDisk, errLoad := config.LoadConfig(path)
	if errLoad != nil {
		t.Fatalf("failed to reload written config: %v", errLoad)
	}
	if !onDisk.OpenAICompatibility[0].PassthroughClientHeaders {
		t.Fatalf("passthrough-client-headers did not survive the write to disk")
	}
}
