package nebula

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeEgressProxy is an HTTP proxy that answers both the upstream /models
// probe and the exit-IP lookup with canned values. Requests for any other path
// are counted and answered with body.
func fakeEgressProxy(t *testing.T, exitIP string, delay time.Duration, body string) (*httptest.Server, *int32) {
	t.Helper()
	var chatHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "exit.test" {
			_, _ = io.WriteString(w, exitIP)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/models") {
			if delay > 0 {
				time.Sleep(delay)
			}
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[]}`)
			return
		}
		atomic.AddInt32(&chatHits, 1)
		w.Header().Set("content-type", "application/json")
		if body == "" {
			body = `{"ok":true}`
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &chatHits
}

func TestEgressPoolPicksDistinctLowLatencyProxies(t *testing.T) {
	t.Setenv("NEBULA_HOME", t.TempDir())
	oldExit := egressExitIPURL
	egressExitIPURL = "http://exit.test/ip"
	t.Cleanup(func() { egressExitIPURL = oldExit })

	fast, _ := fakeEgressProxy(t, "10.0.0.1", 0, "")
	slow, _ := fakeEgressProxy(t, "10.0.0.2", 140*time.Millisecond, "")

	ep := Endpoint{
		ID:      "ep-egress-distinct",
		Name:    "Upstream",
		BaseURL: "http://upstream.test/v1",
		APIKey:  "key-1",
		APIKeys: []string{"key-1", "key-2"},
		Proxies: []string{fast.URL, slow.URL},
	}
	pool := egressPoolFor(ep)
	if pool == nil {
		t.Fatal("expected an egress pool")
	}
	pool.probeAll()

	e1, err := pool.pick("key-1")
	if err != nil {
		t.Fatalf("pick key-1: %v", err)
	}
	if e1.url != fast.URL {
		t.Fatalf("key-1 proxy = %s, want fastest %s", e1.url, fast.URL)
	}
	// key-2 must leave through a different exit IP even though the fast proxy
	// is also the lowest latency candidate.
	e2, err := pool.pick("key-2")
	if err != nil {
		t.Fatalf("pick key-2: %v", err)
	}
	if e2.url != slow.URL {
		t.Fatalf("key-2 proxy = %s, want %s", e2.url, slow.URL)
	}
	// Sticky: asking again returns the same assignment.
	again, err := pool.pick("key-1")
	if err != nil || again.url != fast.URL {
		t.Fatalf("key-1 second pick = %v, %v", again, err)
	}
}

func TestEgressPoolFailsOverOnTransportError(t *testing.T) {
	t.Setenv("NEBULA_HOME", t.TempDir())
	oldExit := egressExitIPURL
	egressExitIPURL = "http://exit.test/ip"
	t.Cleanup(func() { egressExitIPURL = oldExit })

	first, _ := fakeEgressProxy(t, "10.0.1.1", 0, `{"from":"A"}`)
	second, hitsSecond := fakeEgressProxy(t, "10.0.1.2", 80*time.Millisecond, `{"from":"B"}`)

	ep := Endpoint{
		ID:      "ep-egress-failover",
		Name:    "Upstream",
		BaseURL: "http://upstream.test/v1",
		APIKey:  "key-1",
		APIKeys: []string{"key-1"},
		Proxies: []string{first.URL, second.URL},
	}
	pool := egressPoolFor(ep)
	pool.probeAll()
	if e, err := pool.pick("key-1"); err != nil || e.url != first.URL {
		t.Fatalf("initial pick = %v, %v; want %s", e, err, first.URL)
	}

	body := []byte(`{"model":"vendor/x-free","messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	res, _, err := doUpstream(context.Background(), ep, req, body, "vendor/x-free")
	if err != nil {
		t.Fatalf("first upstream call: %v", err)
	}
	raw, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if !strings.Contains(string(raw), `"A"`) {
		t.Fatalf("first response body = %s", raw)
	}

	// Kill the assigned proxy; the same key must retry on the other proxy and
	// succeed without touching the key pool.
	first.Close()
	res, _, err = doUpstream(context.Background(), ep, req, body, "vendor/x-free")
	if err != nil {
		t.Fatalf("failover call: %v", err)
	}
	raw, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	if !strings.Contains(string(raw), `"B"`) {
		t.Fatalf("failover body = %s", raw)
	}
	if atomic.LoadInt32(hitsSecond) != 1 {
		t.Fatalf("second proxy hits = %d, want 1", atomic.LoadInt32(hitsSecond))
	}
	if e, err := pool.pick("key-1"); err != nil || e.url != second.URL {
		t.Fatalf("assignment after failover = %v, %v; want %s", e, err, second.URL)
	}
}

func TestUpsertEndpointKeepsProxiesWhenOmitted(t *testing.T) {
	t.Setenv("NEBULA_HOME", t.TempDir())
	proxies := []string{"http://127.0.0.1:26000", "127.0.0.1:26001"}
	saved, err := UpsertEndpoint(Endpoint{
		Name:    "Upstream",
		BaseURL: "https://api.vendor.dev/v1",
		APIKey:  "k1",
		APIKeys: []string{"k1"},
		Proxies: proxies,
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if len(saved.Proxies) != 2 || saved.Proxies[0] != "http://127.0.0.1:26000" || saved.Proxies[1] != "http://127.0.0.1:26001" {
		t.Fatalf("saved proxies = %v", saved.Proxies)
	}
	// An older panel edit does not send proxies at all.
	if _, err := UpsertEndpoint(Endpoint{
		ID:      saved.ID,
		Name:    "Upstream",
		BaseURL: "https://api.vendor.dev/v1",
		Enabled: true,
	}); err != nil {
		t.Fatalf("upsert without proxies: %v", err)
	}
	for _, e := range LoadEndpoints() {
		if e.ID != saved.ID {
			continue
		}
		if len(e.Proxies) != 2 {
			t.Fatalf("proxies after panel edit = %v", e.Proxies)
		}
		return
	}
	t.Fatal("endpoint vanished")
}

func TestNormalizeProxies(t *testing.T) {
	got := normalizeProxies([]string{" 127.0.0.1:26000 ", "http://127.0.0.1:26000", "socks5://127.0.0.1:1080", "ftp://x", "", "bad host"})
	want := []string{"http://127.0.0.1:26000", "socks5://127.0.0.1:1080"}
	if len(got) != len(want) {
		t.Fatalf("normalizeProxies = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("normalizeProxies[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	u, _ := url.Parse(got[0])
	if u.Host != "127.0.0.1:26000" {
		t.Fatalf("parsed host = %q", u.Host)
	}
}

func TestLoopbackEndpointBypassesProxyPoolAndGlobalProxy(t *testing.T) {
	for _, base := range []string{"http://127.0.0.1:8317/v1", "http://localhost:8317/v1", "http://[::1]:8317/v1"} {
		if !IsLoopbackBaseURL(base) {
			t.Fatalf("IsLoopbackBaseURL(%q) = false", base)
		}
	}
	for _, base := range []string{"https://api.vendor.dev/v1", "http://127.0.0.1.example.com/v1", ""} {
		if IsLoopbackBaseURL(base) {
			t.Fatalf("IsLoopbackBaseURL(%q) = true", base)
		}
	}
	ep := Endpoint{ID: "ep-loop", Name: "Upstream", BaseURL: "http://127.0.0.1:8317/v1", APIKey: "k", Proxies: []string{"http://127.0.0.1:26001", "http://127.0.0.1:26002"}}
	if p := egressPoolFor(ep); p != nil {
		t.Fatalf("egressPoolFor(loopback) = %+v, want nil", p)
	}
	cl, proxyURL, err := endpointClient(ep, "k")
	if err != nil {
		t.Fatalf("endpointClient: %v", err)
	}
	if cl != loopbackClient || proxyURL != "" {
		t.Fatalf("endpointClient(loopback) = %p %q, want direct loopback client", cl, proxyURL)
	}
}
