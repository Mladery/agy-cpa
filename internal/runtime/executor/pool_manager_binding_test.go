package executor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// stubPoolController emulates the mihomo external controller: the group member
// list and a counter of pin requests per node.
type stubPoolController struct {
	mu    sync.Mutex
	nodes []string
	pins  map[string]int
	group string
}

func newStubController(nodes []string, group string) *stubPoolController {
	return &stubPoolController{nodes: nodes, pins: map[string]int{}, group: group}
}

func (s *stubPoolController) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /proxies/"+s.group, func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"all": s.nodes})
	})
	mux.HandleFunc("PUT /proxies/"+s.group, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.pins[body.Name]++
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func newTestPoolManager(t *testing.T, nodes []string) (*poolManager, *stubPoolController) {
	t.Helper()
	stub := newStubController(nodes, "pool")
	srv := httptest.NewServer(stub.handler())
	t.Cleanup(srv.Close)
	m := newPoolManager(srv.URL, "", "pool", "", 0)
	ctx := context.Background()
	m.ensureLoaded(ctx)
	if !m.loaded {
		t.Fatal("pool failed to load members")
	}
	return m, stub
}

func TestPoolPinNodeForExclusiveBinding(t *testing.T) {
	m, _ := newTestPoolManager(t, []string{"n1", "n2", "n3", "n4", "n5"})
	ctx := context.Background()

	// Two different credentials must never get the same node.
	nodeA := m.PinNodeFor(ctx, "auth-A")
	nodeB := m.PinNodeFor(ctx, "auth-B")
	if nodeA == "" || nodeB == "" {
		t.Fatalf("expected two nodes, got %q and %q", nodeA, nodeB)
	}
	if nodeA == nodeB {
		t.Fatalf("auth-A and auth-B share node %q, expected exclusive binding", nodeA)
	}

	// Each auth keeps its node on subsequent requests (sticky across window).
	for i := 0; i < 5; i++ {
		if got := m.PinNodeFor(ctx, "auth-A"); got != nodeA {
			t.Fatalf("auth-A node changed: got %q want %q", got, nodeA)
		}
		if got := m.PinNodeFor(ctx, "auth-B"); got != nodeB {
			t.Fatalf("auth-B node changed: got %q want %q", got, nodeB)
		}
	}
}

func TestPoolPinNodeForKickReleasesBinding(t *testing.T) {
	m, _ := newTestPoolManager(t, []string{"n1", "n2", "n3"})
	ctx := context.Background()

	nodeA := m.PinNodeFor(ctx, "auth-A")
	if nodeA == "" {
		t.Fatal("expected a node for auth-A")
	}

	// Region problem: the bound node gets geo-blocked and kicked.
	m.KickNode(nodeA, "location-blocked")

	// The auth must rebind to a different, healthy node.
	re := m.PinNodeFor(ctx, "auth-A")
	if re == "" {
		t.Fatal("auth-A failed to rebind after kick")
	}
	if re == nodeA {
		t.Fatalf("auth-A rebound to the kicked node %q", re)
	}
}

func TestPoolPinNodeForRefreshRebinds(t *testing.T) {
	m, _ := newTestPoolManager(t, []string{"n1", "n2", "n3"})
	ctx := context.Background()

	m.PinNodeFor(ctx, "auth-A")
	m.PinNodeFor(ctx, "auth-B")
	if got := len(m.binding); got != 2 {
		t.Fatalf("expected 2 bindings, got %d", got)
	}

	// A refresh opens a new window: bindings are cleared so credentials re-pick.
	if err := m.Refresh(ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if got := len(m.binding); got != 0 {
		t.Fatalf("expected bindings cleared after refresh, got %d", got)
	}
	m.PinNodeFor(ctx, "auth-A")
	m.PinNodeFor(ctx, "auth-B")
	if got := len(m.binding); got != 2 {
		t.Fatalf("expected 2 bindings after rebind, got %d", got)
	}
}

func TestPoolPinNodeForPoolSmallerThanCreds(t *testing.T) {
	m, _ := newTestPoolManager(t, []string{"n1"})
	ctx := context.Background()

	// Single-node pool: every auth must still get a node (shared fallback).
	if node := m.PinNodeFor(ctx, "auth-A"); node != "n1" {
		t.Fatalf("auth-A expected n1, got %q", node)
	}
	if node := m.PinNodeFor(ctx, "auth-B"); node != "n1" {
		t.Fatalf("auth-B expected n1 fallback, got %q", node)
	}
}
