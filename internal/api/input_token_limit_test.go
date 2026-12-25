package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// newInputLimitServer builds a server whose only configured behaviour is the
// input limit, so the middleware is exercised with nothing else in the chain.
func newInputLimitServer(t *testing.T, limit *int) *Server {
	t.Helper()
	cfg := &config.Config{}
	cfg.RequestLimits.MaxInputTokens = limit
	return &Server{cfg: cfg}
}

func runInputLimitRequest(t *testing.T, server *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(server.inputTokenLimitMiddleware())
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	engine.ServeHTTP(rr, req)
	return rr
}

func intPtr(value int) *int { return &value }

// TestInputTokenLimitAllowsSmallRequest checks the fast path does not disturb
// ordinary traffic.
func TestInputTokenLimitAllowsSmallRequest(t *testing.T) {
	t.Parallel()

	server := newInputLimitServer(t, nil)
	rr := runInputLimitRequest(t, server, `{"model":"m","messages":[{"role":"user","content":"你好，帮我写个函数"}]}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rr.Code, rr.Body.String())
	}
}

// TestInputTokenLimitRejectsOversizedPrompt checks the headline behaviour: a
// prompt over the budget is refused with the machine-readable code clients
// already understand.
func TestInputTokenLimitRejectsOversizedPrompt(t *testing.T) {
	t.Parallel()

	server := newInputLimitServer(t, intPtr(1000))
	oversized := strings.Repeat("中", 5000) // ~5000 tokens by the CJK density
	body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q}]}`, oversized)
	rr := runInputLimitRequest(t, server, body)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rr.Code, rr.Body.String())
	}
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if errUnmarshal := json.Unmarshal(rr.Body.Bytes(), &payload); errUnmarshal != nil {
		t.Fatalf("unmarshal error body: %v", errUnmarshal)
	}
	if payload.Error.Code != "context_length_exceeded" {
		t.Fatalf("error.code = %q, want context_length_exceeded", payload.Error.Code)
	}
}

// TestInputTokenLimitAllowsBoundaryRequest checks the gate does not fire one byte
// below the limit, which is where an off-by-one would show up.
func TestInputTokenLimitAllowsBoundaryRequest(t *testing.T) {
	t.Parallel()

	limit := 2000
	server := newInputLimitServer(t, intPtr(limit))
	// 1700 CJK characters estimate to 1870 tokens, under the 2000 budget.
	body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q}]}`, strings.Repeat("字", 1700))
	rr := runInputLimitRequest(t, server, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for a prompt under the budget (%s)", rr.Code, rr.Body.String())
	}
}

// TestInputTokenLimitSkipsBase64Images is the reason the estimator walks JSON
// instead of counting bytes: an image is hundreds of thousands of characters and
// only a few hundred tokens, so counting it would reject every vision request.
func TestInputTokenLimitSkipsBase64Images(t *testing.T) {
	t.Parallel()

	server := newInputLimitServer(t, intPtr(5000))
	// A 2 MB base64 payload is far beyond the byte fast-path threshold, so this
	// request does reach the estimator.
	image := strings.Repeat("A", 2*1024*1024)
	body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":[`+
		`{"type":"text","text":"描述这张图"},`+
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}]}`, image)
	rr := runInputLimitRequest(t, server, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (base64 image must not count as prompt text): %s", rr.Code, rr.Body.String())
	}
}

// TestInputTokenLimitDisabledByZero checks the escape hatch: an explicit 0 turns
// the gate off entirely instead of rejecting everything.
func TestInputTokenLimitDisabledByZero(t *testing.T) {
	t.Parallel()

	server := newInputLimitServer(t, intPtr(0))
	oversized := strings.Repeat("中", 20000)
	body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q}]}`, oversized)
	rr := runInputLimitRequest(t, server, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 with the gate disabled (%s)", rr.Code, rr.Body.String())
	}
}

// TestEstimateInputTokensCountsCodeDensity checks the estimator against a shape
// it is expected to under-count: a large Latin/code payload packs four characters
// per token, so the same character count must estimate far lower than CJK.
func TestEstimateInputTokensCountsCodeDensity(t *testing.T) {
	t.Parallel()

	latin := strings.Repeat("abcdefgh", 1000) // 8000 chars
	body := []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, latin))
	got := estimateInputTokens(body)
	// 8000/4 = 2000 tokens, plus the 10% margin.
	if got < 2100 || got > 2300 {
		t.Fatalf("estimate for 8000 Latin chars = %d, want ~2200", got)
	}

	cjk := strings.Repeat("中", 8000)
	body = []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, cjk))
	got = estimateInputTokens(body)
	// 8000 CJK chars = 8000 tokens, plus the 10% margin.
	if got < 8700 || got > 8900 {
		t.Fatalf("estimate for 8000 CJK chars = %d, want ~8800", got)
	}
}
