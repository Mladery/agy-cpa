package nebula

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A gateway that only serves a fixed list of coding clients answers 403
// client_not_allowed to the pool's default WorkBuddy identity. The channel is
// retried once as codex, and the identity that worked is remembered — paying a
// 403 on every later request would waste a fifth of a 5 RPM budget.
func TestServeChatAdoptsClientIdentityWhenRefused(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := r.Header.Get("user-agent")
		mu.Lock()
		seen = append(seen, ua)
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		if !strings.Contains(ua, "codex_cli_rs") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":"client_not_allowed","message":"本站仅支持最新版官方编程客户端使用"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	addChannel(t, "xc", srv.URL, "m")

	rec := serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := LoadEndpoints()[0].Client; got != ClientCodex {
		t.Fatalf("stored client = %q, want %q", got, ClientCodex)
	}
	mu.Lock()
	first, second := "", ""
	if len(seen) > 0 {
		first = seen[0]
	}
	if len(seen) > 1 {
		second = seen[1]
	}
	mu.Unlock()
	if !strings.Contains(first, "WorkBuddy") || !strings.Contains(second, "codex_cli_rs") {
		t.Fatalf("attempts = %q then %q", first, second)
	}

	// The next request must not pay the refusal again.
	rec = serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("second status = %d", rec.Code)
	}
	mu.Lock()
	count := len(seen)
	last := seen[len(seen)-1]
	mu.Unlock()
	if count != 3 || !strings.Contains(last, "codex_cli_rs") {
		t.Fatalf("second request sent %d total attempts, last UA %q", count, last)
	}
}

// Any other 403 is a real refusal (dead key, budget, ban) and must not be
// laundered into a different identity.
func TestServeChatKeepsIdentityOnOtherForbidden(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	count := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		count++
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"message":"daily free-service budget exhausted"}}`)
	}))
	defer srv.Close()
	addChannel(t, "budget", srv.URL, "m")

	rec := serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := LoadEndpoints()[0].Client; got != ClientWorkBuddy {
		t.Fatalf("stored client = %q, want it untouched", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if count != 1 {
		t.Fatalf("upstream was called %d times, want 1", count)
	}
}
