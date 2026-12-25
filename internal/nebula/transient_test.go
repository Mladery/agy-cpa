package nebula

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const transient503Body = `{"error":{"message":"Upstream provider is temporarily unavailable after retries (last status: 503). The model itself is healthy — please retry shortly.","type":"upstream_error"}}`

// A 503 that says the model itself is healthy is a blip in the provider pool,
// not a verdict on the channel: the same channel is retried a couple of times
// and the caller gets the eventual 200.
func TestServeChatRetriesTransient503(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatal(err)
	}
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		w.Header().Set("content-type", "application/json")
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, transient503Body)
			return
		}
		_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"recovered"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	ep := addChannel(t, "vendor", srv.URL, "m")

	rec := serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"content":"recovered"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if got := atomic.LoadInt32(&hits); got != 3 {
		t.Fatalf("upstream hits = %d, want 3 (two 503 then success)", got)
	}
	if left := health.cooling(ep.ID); left != 0 {
		t.Fatalf("channel benched for %v after a recovered blip", left)
	}
}

// When every retry still answers the transient 503, the caller sees the
// upstream answer but the channel is only recorded, not benched: the next
// request must be free to try it again immediately.
func TestTransient503DoesNotBenchChannel(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatal(err)
	}
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, transient503Body)
	}))
	defer srv.Close()
	ep := addChannel(t, "vendor", srv.URL, "m")

	rec := serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&hits); got != 1+upstreamTransientRetries {
		t.Fatalf("upstream hits = %d, want %d", got, 1+upstreamTransientRetries)
	}
	if left := health.cooling(ep.ID); left != 0 {
		t.Fatalf("healthy-model 503 benched the channel for %v", left)
	}

	// The next request tries the same channel again instead of skipping it.
	rec = serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("second status = %d", rec.Code)
	}
	if got := atomic.LoadInt32(&hits); got != 2*(1+upstreamTransientRetries) {
		t.Fatalf("upstream hits after second request = %d", got)
	}
}

// A plain 503 (no healthy-model hint) still gets the retries, and is benched
// when they all fail, as before.
func TestPlain503StillBenchedAfterRetries(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"service unavailable"}}`)
	}))
	defer srv.Close()
	ep := addChannel(t, "plain", srv.URL, "m")

	rec := serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
	if left := health.cooling(ep.ID); left <= 0 {
		t.Fatalf("plain 503 should bench the channel, cooling=%v", left)
	}
}
