package nebula

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A caller that cancels its own request produces a context.Canceled transport
// error. That is not a channel verdict and must not be recorded.
func TestCallerCancellationNotRecorded(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	}))
	defer srv.Close()
	ep := addChannel(t, "plain", srv.URL, "m")

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	body := []byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		ServeChat(rec, req, body)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("ServeChat did not return after cancellation")
	}
	close(release)
	view := healthView(ep.ID)
	if view.Failures != 0 || view.LastError != "" || view.LastStatus != 0 {
		t.Fatalf("cancellation recorded as channel failure: %+v", view)
	}
	if left := health.cooling(ep.ID); left != 0 {
		t.Fatalf("cancellation benched channel for %v", left)
	}
}
