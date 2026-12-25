package cliproxy

import (
	"context"
	"path/filepath"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

func TestWeightedRoundRobinRoutingSelector(t *testing.T) {
	state := normalizedRoutingRuntimeState(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{Strategy: "wrr"},
	})
	if state.strategy != "weighted-round-robin" {
		t.Fatalf("strategy = %q, want weighted-round-robin", state.strategy)
	}
	if _, ok := newRoutingSelector(state).(*coreauth.WeightedRoundRobinSelector); !ok {
		t.Fatalf("selector type = %T, want *auth.WeightedRoundRobinSelector", newRoutingSelector(state))
	}
}

// TestRoutingRuntimeStateSessionAffinityPersistPath covers the restart-durability switch: a
// configured path is carried into the affinity selector, and an unset or blank value keeps the
// legacy in-memory binding table.
func TestRoutingRuntimeStateSessionAffinityPersistPath(t *testing.T) {
	configured := filepath.Join(t.TempDir(), "session-affinity.json")

	state := normalizedRoutingRuntimeState(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{
			SessionAffinity:            true,
			SessionAffinityPersistPath: "  " + configured + "  ",
		},
	})
	if state.sessionAffinityPersistPath != configured {
		t.Fatalf("sessionAffinityPersistPath = %q, want %q", state.sessionAffinityPersistPath, configured)
	}
	// Session stickiness is owned by the credential scheduler, so the routing state
	// carries the persist path and hands it to SetSchedulerSessionAffinity; the
	// selector itself stays the plain strategy selector it always was.
	if _, ok := newRoutingSelector(state).(*coreauth.RoundRobinSelector); !ok {
		t.Fatalf("selector type = %T, want *auth.RoundRobinSelector", newRoutingSelector(state))
	}

	unset := normalizedRoutingRuntimeState(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinity: true},
	})
	if unset.sessionAffinityPersistPath != "" {
		t.Fatalf("unset sessionAffinityPersistPath = %q, want empty", unset.sessionAffinityPersistPath)
	}
	blank := normalizedRoutingRuntimeState(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinity: true, SessionAffinityPersistPath: "   "},
	})
	if blank.sessionAffinityPersistPath != "" {
		t.Fatalf("blank sessionAffinityPersistPath = %q, want empty", blank.sessionAffinityPersistPath)
	}
	if nilState := normalizedRoutingRuntimeState(nil); nilState.sessionAffinityPersistPath != "" {
		t.Fatalf("nil config sessionAffinityPersistPath = %q, want empty", nilState.sessionAffinityPersistPath)
	}
}

func TestServiceRejectsInvalidCredentialWeightConfigCommit(t *testing.T) {
	originalCfg := &internalconfig.Config{}
	service := &Service{cfg: originalCfg}
	invalidWeight := internalconfig.MaxCredentialWeight + 1
	newCfg := &internalconfig.Config{
		VertexCompatAPIKey: []internalconfig.VertexCompatKey{{
			APIKey: "vertex-key",
			Weight: &invalidWeight,
		}},
	}

	if service.applyConfigUpdateWithAuthSynthesis(nil, newCfg, true) {
		t.Fatal("hot config application accepted an invalid credential weight")
	}
	if service.cfg != originalCfg {
		t.Fatal("invalid hot config replaced the active config")
	}
	if service.configSequence != 0 {
		t.Fatalf("config sequence = %d, want 0", service.configSequence)
	}
}

type trackingStoppableSelector struct {
	stopped bool
}

func (s *trackingStoppableSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*coreauth.Auth) (*coreauth.Auth, error) {
	return nil, nil
}

func (s *trackingStoppableSelector) Stop() {
	s.stopped = true
}

func TestApplyManagerConfigStopsReplacedServiceAffinitySelector(t *testing.T) {
	tracking := &trackingStoppableSelector{}
	service := &Service{
		coreManager: coreauth.NewManager(nil, tracking, nil),
	}

	newCfg := &internalconfig.Config{
		Routing: internalconfig.RoutingConfig{
			Strategy: "round-robin",
		},
	}
	commit := configCommit{cfg: newCfg, sequence: 1}
	if !service.applyManagerConfig(context.Background(), commit) {
		t.Fatal("applyManagerConfig failed")
	}

	if !tracking.stopped {
		t.Fatal("expected replaced selector to be stopped during routing config apply")
	}
}
