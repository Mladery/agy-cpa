package nebula

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestEndpointAPIKeysPersistAndSurvivePanelEdit(t *testing.T) {
	fresh(t)
	ep, err := UpsertEndpoint(Endpoint{
		Name:    "vendor",
		BaseURL: "https://api.example.com/v1",
		APIKeys: []string{" key-1 ", "key-2", "key-1", ""},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if ep.APIKey != "key-1" || len(ep.APIKeys) != 2 || ep.APIKeys[1] != "key-2" {
		t.Fatalf("normalised keys = api_key=%q api_keys=%v", ep.APIKey, ep.APIKeys)
	}

	// The panel edits the endpoint back with empty key fields (it only ever
	// saw the mask). Both the single key and the pool must survive.
	ep.APIKey = ""
	ep.APIKeys = nil
	ep.Name = "renamed"
	saved, err := UpsertEndpoint(ep)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if saved.APIKey != "key-1" || len(saved.APIKeys) != 2 {
		t.Fatalf("panel edit wiped keys: api_key=%q api_keys=%v", saved.APIKey, saved.APIKeys)
	}
	list := LoadEndpoints()
	if len(list) != 1 || len(list[0].APIKeys) != 2 || list[0].APIKey != "key-1" {
		t.Fatalf("reload lost keys: %+v", list)
	}
}

func TestMultiKeyRotatesOn429(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	if _, err := SaveModes(true, false); err != nil {
		t.Fatalf("save modes: %v", err)
	}
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("authorization")
		mu.Lock()
		seen = append(seen, auth)
		mu.Unlock()
		if auth == "Bearer key-1" {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"quota exhausted"}}`))
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	ep, err := UpsertEndpoint(Endpoint{
		Name:         "vendor",
		BaseURL:      srv.URL,
		APIKeys:      []string{"key-1", "key-2"},
		WireProtocol: WireChat,
		Client:       ClientOff,
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("upsert endpoint: %v", err)
	}
	t.Cleanup(func() { forgetKeys(ep.ID) })
	if _, err := GroupModels(ep.ID, []string{"m"}, defaultWeight, nil); err != nil {
		t.Fatalf("group: %v", err)
	}
	body := []byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)

	rec := serve(body)
	if rec.Code != http.StatusOK {
		t.Fatalf("first request status=%d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), seen...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "Bearer key-1" || got[1] != "Bearer key-2" {
		t.Fatalf("first request keys tried = %v, want key-1 then key-2", got)
	}

	// key-1 is cooling now, so the next request goes straight to key-2.
	rec2 := serve(body)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second request status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	mu.Lock()
	got = append([]string(nil), seen...)
	mu.Unlock()
	if len(got) != 3 || got[2] != "Bearer key-2" {
		t.Fatalf("second request keys tried = %v, want key-2 only", got)
	}
}

func TestMultiKeyAllFailedReturnsLastStatus(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("authorization"))
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"quota exhausted"}}`))
	}))
	defer srv.Close()

	ep, err := UpsertEndpoint(Endpoint{Name: "vendor", BaseURL: srv.URL, APIKeys: []string{"k1", "k2"}, Enabled: true})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	t.Cleanup(func() { forgetKeys(ep.ID); health.mu.Lock(); delete(health.entries, ep.ID); health.mu.Unlock() })
	if _, err := GroupModels(ep.ID, []string{"m"}, defaultWeight, nil); err != nil {
		t.Fatalf("group: %v", err)
	}
	rec := serve([]byte(`{"model":"nebula-m","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d body=%s, want 429 from last key", rec.Code, rec.Body.String())
	}
	mu.Lock()
	n := len(seen)
	mu.Unlock()
	if n != 2 {
		t.Fatalf("tried %d keys, want 2", n)
	}
	if !strings.Contains(rec.Body.String(), "quota exhausted") {
		t.Fatalf("body = %s, want upstream error", rec.Body.String())
	}
}
