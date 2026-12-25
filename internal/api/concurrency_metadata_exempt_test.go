package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// Only the bare model-list endpoints may skip the upstream lane. Everything that
// carries a payload - including Gemini's /v1beta/models/<model>:<action> form,
// which shares the /models prefix - must keep consuming a slot. A blanket
// prefix match here would silently uncap real upstream traffic.
func TestMetadataRequestExemptFromConcurrency(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{"openai model list", http.MethodGet, "/v1/models", true},
		{"gemini model list", http.MethodGet, "/v1beta/models", true},
		{"trailing slash is normalised", http.MethodGet, "/v1/models/", true},
		{"model list write stays limited", http.MethodPost, "/v1/models", false},
		{"gemini generateContent stays limited", http.MethodGet, "/v1beta/models/gemini-3.8-flash-high:generateContent", false},
		{"chat completions stays limited", http.MethodPost, "/v1/chat/completions", false},
		{"video polling stays limited", http.MethodGet, "/v1/videos/abc123", false},
		{"realtime sideband stays limited", http.MethodGet, "/v1/live/call-id", false},
		{"unrelated path stays limited", http.MethodGet, "/v1beta/modelsX", false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest(tc.method, tc.path, nil)
			if got := metadataRequestExemptFromConcurrency(ctx); got != tc.want {
				t.Fatalf("metadataRequestExemptFromConcurrency(%s %s) = %v, want %v",
					tc.method, tc.path, got, tc.want)
			}
		})
	}
}

// TestModelListDoesNotQueueBehindUpstreamTraffic is the regression test for the
// production symptom "clients cannot fetch the model list".
//
// Listing models is served from the in-process registry and never contacts a
// provider, but the endpoint used to sit behind the global upstream semaphore.
// With the lane saturated by long-running (slow or failing) upstream calls, the
// model list queued for the whole window and then returned 429 - which clients
// surface as "cannot fetch models".
//
// The counter-check matters as much as the fix: a real upstream call must still
// queue and then be refused, so the exemption cannot degrade into a blanket
// pass-through of the limiter.
func TestModelListDoesNotQueueBehindUpstreamTraffic(t *testing.T) {
	gin.SetMode(gin.TestMode)

	restoreQueue := upstreamMaxQueue
	upstreamMaxQueue = 300 * time.Millisecond
	upstreamSemMu.Lock()
	upstreamSemCur = 0
	upstreamSemMu.Unlock()
	t.Cleanup(func() {
		upstreamMaxQueue = restoreQueue
		upstreamSemMu.Lock()
		upstreamSemCur = 0
		upstreamSemMu.Unlock()
	})

	server := &Server{cfg: &config.Config{SDKConfig: config.SDKConfig{UpstreamConcurrencyLimit: 1}}}

	router := gin.New()
	v1 := router.Group("/v1")
	v1.Use(server.upstreamConcurrencyMiddleware())
	v1.GET("/models", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"object": "list"})
	})
	v1.POST("/chat/completions", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// Occupy the only slot the way a long upstream call does.
	if !server.upstreamAcquire() {
		t.Fatal("failed to occupy the only global concurrency slot")
	}
	defer server.upstreamRelease()

	rec := httptest.NewRecorder()
	started := time.Now()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	modelListElapsed := time.Since(started)
	if rec.Code != http.StatusOK {
		t.Fatalf("model list was refused with %d while the upstream lane was saturated", rec.Code)
	}
	if modelListElapsed >= upstreamMaxQueue {
		t.Fatalf("model list waited %s behind upstream traffic: it is not exempt from the lane",
			modelListElapsed)
	}

	rec = httptest.NewRecorder()
	started = time.Now()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	upstreamElapsed := time.Since(started)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a real upstream call passed a saturated lane (status %d): the exemption is too broad",
			rec.Code)
	}
	if upstreamElapsed < upstreamMaxQueue/2 {
		t.Fatalf("the counter-check returned in %s without queueing: it never exercised the limiter",
			upstreamElapsed)
	}
}
