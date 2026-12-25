package nebula

// Tests for the per-channel client identity. Several upstreams only serve
// coding clients and answer 403 client_not_allowed to a bare Go request, so the
// channel now carries a selectable identity — including "off".

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// seenHeaders captures the headers one upstream request arrived with.
type seenHeaders struct {
	ua         string
	app        string
	originator string
	hits       int
}

func captureServer(t *testing.T, seen *seenHeaders) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		seen.hits++
		seen.ua = r.Header.Get("user-agent")
		seen.app = r.Header.Get("x-app")
		seen.originator = r.Header.Get("originator")
		w.Header().Set("content-type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"vendor-m"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"vendor-m",
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
}

func TestClaudeIdentityReachesUpstream(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	var seen seenHeaders
	srv := captureServer(t, &seen)
	defer srv.Close()

	ep, err := UpsertEndpoint(Endpoint{Name: "cl", BaseURL: srv.URL + "/v1", APIKey: "k",
		Client: ClientClaude, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GroupModels(ep.ID, []string{"vendor-m"}, 10, map[string]string{"vendor-m": "m"}); err != nil {
		t.Fatal(err)
	}

	rec := serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if seen.ua != "claude-cli/2.0.55 (external, sdk-cli)" {
		t.Fatalf("upstream user-agent = %q", seen.ua)
	}
	if seen.app != "cli" {
		t.Fatalf("upstream x-app = %q", seen.app)
	}
}

func TestCodexIdentitySendsOriginator(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	var seen seenHeaders
	srv := captureServer(t, &seen)
	defer srv.Close()

	ep, err := UpsertEndpoint(Endpoint{Name: "cx", BaseURL: srv.URL + "/v1", APIKey: "k",
		Client: ClientCodex, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GroupModels(ep.ID, []string{"vendor-m"}, 10, map[string]string{"vendor-m": "m"}); err != nil {
		t.Fatal(err)
	}
	if rec := serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`)); rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(seen.ua, "codex_cli_rs/") {
		t.Fatalf("upstream user-agent = %q", seen.ua)
	}
	if seen.originator != "codex_cli_rs" {
		t.Fatalf("upstream originator = %q", seen.originator)
	}
}

// "off" leaves the identity alone, so the request goes out as net/http would
// send it — which is what an upstream that prefers no identity at all expects.
func TestClientOffSendsGoDefaultAgent(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	var seen seenHeaders
	srv := captureServer(t, &seen)
	defer srv.Close()

	ep, err := UpsertEndpoint(Endpoint{Name: "off", BaseURL: srv.URL + "/v1", APIKey: "k",
		Client: ClientOff, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GroupModels(ep.ID, []string{"vendor-m"}, 10, map[string]string{"vendor-m": "m"}); err != nil {
		t.Fatal(err)
	}
	if rec := serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`)); rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(seen.ua, "Go-http-client/") {
		t.Fatalf("upstream user-agent = %q, want the net/http default", seen.ua)
	}
	if seen.app != "" || seen.originator != "" {
		t.Fatalf("an identity leaked while off: x-app=%q originator=%q", seen.app, seen.originator)
	}
}

func TestClientDefaultsToWorkBuddy(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	var seen seenHeaders
	srv := captureServer(t, &seen)
	defer srv.Close()

	// No Client field at all: the old behaviour must survive.
	addChannel(t, "wb", srv.URL+"/v1", "vendor-m")
	if rec := serve([]byte(`{"model":"nebula-vendor-m","messages":[{"role":"user","content":"hi"}]}`)); rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if seen.ua != "WorkBuddy/1.0" {
		t.Fatalf("upstream user-agent = %q", seen.ua)
	}
}

func TestUnknownClientFallsBackToDefault(t *testing.T) {
	cases := map[string]string{
		"":         ClientWorkBuddy,
		"  ":       ClientWorkBuddy,
		"Claude":   ClientClaude,
		" CODEX ":  ClientCodex,
		"off":      ClientOff,
		"garbage":  ClientWorkBuddy,
		"opencode": ClientOpenCode,
	}
	for raw, want := range cases {
		if got := normalizeClient(raw); got != want {
			t.Fatalf("normalizeClient(%q) = %q, want %q", raw, got, want)
		}
	}
}

// The panel's test button and the model discovery both hit /models, and a bare
// probe is exactly what got 403 client_not_allowed in production: the identity
// has to be applied there too.
func TestProbeCarriesChannelIdentity(t *testing.T) {
	fresh(t)
	var seen seenHeaders
	srv := captureServer(t, &seen)
	defer srv.Close()

	ep, err := UpsertEndpoint(Endpoint{Name: "pr", BaseURL: srv.URL + "/v1", APIKey: "k",
		Client: ClientCodex, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	res := Probe(t.Context(), ep.ID)
	if !res.OK {
		t.Fatalf("probe failed: %+v", res)
	}
	if !strings.HasPrefix(seen.ua, "codex_cli_rs/") {
		t.Fatalf("probe user-agent = %q, want the channel identity", seen.ua)
	}
	if res.Models != 1 {
		t.Fatalf("probe models = %d", res.Models)
	}

	ids, disc := DiscoverModels(t.Context(), ep.ID)
	if !disc.OK {
		t.Fatalf("discover failed: %+v", disc)
	}
	if len(ids) != 1 || ids[0] != "vendor-m" {
		t.Fatalf("discovered = %v", ids)
	}
	if !strings.HasPrefix(seen.ua, "codex_cli_rs/") {
		t.Fatalf("discover user-agent = %q, want the channel identity", seen.ua)
	}
}

// A hand-written header always wins over the profile, so an operator can fix a
// single field without switching the whole identity off.
func TestChannelHeaderOverridesIdentity(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	var seen seenHeaders
	srv := captureServer(t, &seen)
	defer srv.Close()

	ep, err := UpsertEndpoint(Endpoint{Name: "ov", BaseURL: srv.URL + "/v1", APIKey: "k",
		Client: ClientClaude, Headers: map[string]string{"user-agent": "custom/9"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GroupModels(ep.ID, []string{"vendor-m"}, 10, map[string]string{"vendor-m": "m"}); err != nil {
		t.Fatal(err)
	}
	if rec := serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}]}`)); rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if seen.ua != "custom/9" {
		t.Fatalf("upstream user-agent = %q", seen.ua)
	}
}

// The panel needs the list of identities, "off" included.
func TestClientIdentitiesListedForPanel(t *testing.T) {
	list := ClientIdentities()
	if len(list) < 2 {
		t.Fatalf("identity list = %v", list)
	}
	if list[0].Key != ClientOff || list[0].UA != "" {
		t.Fatalf("first identity = %+v, want off", list[0])
	}
	seen := map[string]bool{}
	for _, id := range list {
		seen[id.Key] = true
	}
	for _, want := range []string{ClientWorkBuddy, ClientCodex, ClientClaude, ClientCursor, ClientOpenCode} {
		if !seen[want] {
			t.Fatalf("identity %q missing from %v", want, list)
		}
	}
}
