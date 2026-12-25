package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func TestAntigravityOAuthResult_MissingState(t *testing.T) {
	h := &Handler{cfg: &config.Config{}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/antigravity-oauth-result", nil)
	h.AntigravityOAuthResult(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

func TestAntigravityOAuthResult_NoMarkerYet(t *testing.T) {
	h := &Handler{cfg: &config.Config{AuthDir: t.TempDir()}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/antigravity-oauth-result?state=s1", nil)
	h.AntigravityOAuthResult(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Done bool   `json:"done"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Done || resp.Name != "" {
		t.Fatalf("resp = %+v, want done=false name=\"\"", resp)
	}
}

func TestAntigravityOAuthResult_ReturnsMarker(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, ".oauth-antigravity-s1.done")
	if err := os.WriteFile(marker, []byte(`{"name":"antigravity-a@example.com.json"}`), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	h := &Handler{cfg: &config.Config{AuthDir: dir}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/antigravity-oauth-result?state=s1", nil)
	h.AntigravityOAuthResult(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Done bool   `json:"done"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Done || resp.Name != "antigravity-a@example.com.json" {
		t.Fatalf("resp = %+v, want done=true name=antigravity-a@example.com.json", resp)
	}
}

// A flow that failed inside the proxy (token exchange, project resolution, save)
// must be reported as a terminal error so the portal can tell the user why no
// credential appeared instead of a vague timeout.
func TestAntigravityOAuthResult_ReportsSessionError(t *testing.T) {
	state := "s-err-" + t.Name()
	RegisterOAuthSession(state, "antigravity")
	SetOAuthSessionError(state, "Antigravity credential is missing project_id: project discovery returned empty project")

	h := &Handler{cfg: &config.Config{AuthDir: t.TempDir()}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/antigravity-oauth-result?state="+state, nil)
	h.AntigravityOAuthResult(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Done  bool   `json:"done"`
		Name  string `json:"name"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Done || resp.Name != "" {
		t.Fatalf("resp = %+v, want done=false name=\"\"", resp)
	}
	if !strings.Contains(resp.Error, "missing project_id") {
		t.Fatalf("flow error not surfaced, got error=%q", resp.Error)
	}
}

// The success marker must be written by the flow (writeAntigravityOAuthDoneMarker)
// and then readable by the gateway through AntigravityOAuthResult — without the
// write side the claim loop always times out with no error code.
func TestAntigravityOAuthDoneMarker_WrittenAndReadable(t *testing.T) {
	dir := t.TempDir()
	state := "s-marker-" + t.Name()
	fileName := "antigravity-a@example.com.json"

	if err := writeAntigravityOAuthDoneMarker(dir, state, fileName); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	h := &Handler{cfg: &config.Config{AuthDir: dir}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/antigravity-oauth-result?state="+state, nil)
	h.AntigravityOAuthResult(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Done bool   `json:"done"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Done || resp.Name != fileName {
		t.Fatalf("resp = %+v, want done=true name=%q", resp, fileName)
	}
}

func TestAntigravityOAuthDoneMarker_ValidatesState(t *testing.T) {
	if err := writeAntigravityOAuthDoneMarker(t.TempDir(), "bad state !!", "a.json"); err == nil {
		t.Fatal("invalid state must be rejected")
	}
}

// The collision guard must see a pre-existing credential file so the flow can
// abort with a clear error instead of silently overwriting it.
func TestAntigravityOAuthTargetExists(t *testing.T) {
	dir := t.TempDir()
	if antigravityOAuthTargetExists(dir, "missing.json") {
		t.Fatal("missing file reported as existing")
	}
	if err := os.WriteFile(filepath.Join(dir, "antigravity-a@example.com.json"), []byte("{}"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if !antigravityOAuthTargetExists(dir, "antigravity-a@example.com.json") {
		t.Fatal("existing file not detected")
	}
	if antigravityOAuthTargetExists("", "x.json") || antigravityOAuthTargetExists(dir, "") {
		t.Fatal("empty inputs must be safe (false)")
	}
}
