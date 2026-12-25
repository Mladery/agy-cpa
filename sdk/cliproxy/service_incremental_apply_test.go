package cliproxy

import (
	"context"
	"sort"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// applyOpenAICompatIncrementalRunner mirrors what the management handler does:
// one shared *config.Config mutated in place (the handler's h.cfg is the same
// object the service reads as s.cfg), and a runtime clone passed to the hook.
type applyOpenAICompatIncrementalRunner struct {
	svc *Service
	cfg *config.Config
}

func newApplyRunner(t *testing.T, name string) *applyOpenAICompatIncrementalRunner {
	return newApplyRunnerWithServiceConfig(t, name, true)
}

// newApplyRunnerWithServiceConfig builds the runner the way production looks
// after any full reload: the service keeps its own *config.Config, while the
// management handler mutates a different object and passes a clone to the hook.
// shareServiceConfig=true models a freshly started process, where both point at
// the same object.
func newApplyRunnerWithServiceConfig(t *testing.T, name string, shareServiceConfig bool) *applyOpenAICompatIncrementalRunner {
	t.Helper()
	provider := util.OpenAICompatibleProviderKey(name)
	cfg := &config.Config{}
	svcCfg := cfg
	if !shareServiceConfig {
		svcCfg = cfg.CloneForRuntime()
	}
	svc := &Service{coreManager: coreauth.NewManager(nil, nil, nil), cfg: svcCfg}
	t.Cleanup(func() {
		for _, a := range svc.coreManager.List() {
			if a != nil && a.Provider == provider {
				registry.GetGlobalRegistry().UnregisterClient(a.ID)
			}
		}
		registry.GetGlobalRegistry().UnregisterClient(compatProviderClientID(name))
	})
	return &applyOpenAICompatIncrementalRunner{svc: svc, cfg: cfg}
}

// put writes an entry in place, exactly like PutOpenAICompatItem does.
func (r *applyOpenAICompatIncrementalRunner) put(name string, models ...string) bool {
	entry := config.OpenAICompatibility{
		Name:          name,
		BaseURL:       "http://127.0.0.1:9/v1",
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "incremental-key"}},
	}
	for _, m := range models {
		entry.Models = append(entry.Models, config.OpenAICompatibilityModel{Name: m, Alias: m})
	}
	replaced := false
	for i := range r.cfg.OpenAICompatibility {
		if r.cfg.OpenAICompatibility[i].Name == name {
			r.cfg.OpenAICompatibility[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		r.cfg.OpenAICompatibility = append(r.cfg.OpenAICompatibility, entry)
	}
	r.svc.applyOpenAICompatIncremental(context.Background(), r.cfg.CloneForRuntime(), []string{name})
	return replaced
}

func (r *applyOpenAICompatIncrementalRunner) authModelIDs(t *testing.T, name string) []string {
	t.Helper()
	provider := util.OpenAICompatibleProviderKey(name)
	var authID string
	for _, a := range r.svc.coreManager.List() {
		if a != nil && a.Provider == provider {
			authID = a.ID
			break
		}
	}
	if authID == "" {
		t.Fatalf("no auth was registered for provider %s", provider)
	}
	infos := registry.GetGlobalRegistry().GetModelsForClient(authID)
	ids := make([]string, 0, len(infos))
	for _, info := range infos {
		if info != nil {
			ids = append(ids, info.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// A provider added at runtime must be routable immediately — this is the case
// that broke in production on 2026-10-25 with "503 auth_not_found".
func TestApplyOpenAICompatIncrementalRegistersNewProvider(t *testing.T) {
	const name = "zzinc-append"
	r := newApplyRunner(t, name)

	if replaced := r.put(name, "zzinc-m1"); replaced {
		t.Fatalf("first write reported replace")
	}
	if ids := r.authModelIDs(t, name); len(ids) != 1 || ids[0] != "zzinc-m1" {
		t.Fatalf("auth models after append = %v, want [zzinc-m1]", ids)
	}
}

// Rewriting an existing provider with a different model list must move the
// auth onto the new list. Production 2026-10-25 05:33 showed the provider-level
// registry client being reconciled while the auth-level client kept the old
// models, so every new alias answered 503 auth_not_found.
func TestApplyOpenAICompatIncrementalRefreshesReplacedModels(t *testing.T) {
	const name = "zzinc-replace"
	r := newApplyRunner(t, name)

	if replaced := r.put(name, "zzinc-m1"); replaced {
		t.Fatalf("first write reported replace")
	}
	if replaced := r.put(name, "zzinc-m1", "zzinc-m2"); !replaced {
		t.Fatalf("second write did not report replace")
	}

	ids := r.authModelIDs(t, name)
	want := []string{"zzinc-m1", "zzinc-m2"}
	if len(ids) != len(want) || ids[0] != want[0] || ids[1] != want[1] {
		t.Fatalf("auth models after replace = %v, want %v", ids, want)
	}

	// Dropping a model has to unregister it, otherwise the old alias keeps
	// routing to an upstream that no longer advertises it.
	if replaced := r.put(name, "zzinc-m2"); !replaced {
		t.Fatalf("third write did not report replace")
	}
	if ids := r.authModelIDs(t, name); len(ids) != 1 || ids[0] != "zzinc-m2" {
		t.Fatalf("auth models after shrinking = %v, want [zzinc-m2]", ids)
	}
}

// Same expectations with a service-side config that lags behind the handler's
// copy — the state every reload leaves behind.
func TestApplyOpenAICompatIncrementalUsesPassedConfig(t *testing.T) {
	const name = "zzinc-stale"
	r := newApplyRunnerWithServiceConfig(t, name, false)

	if replaced := r.put(name, "zzinc-m1"); replaced {
		t.Fatalf("first write reported replace")
	}
	if ids := r.authModelIDs(t, name); len(ids) != 1 || ids[0] != "zzinc-m1" {
		t.Fatalf("auth models after append = %v, want [zzinc-m1]", ids)
	}

	if replaced := r.put(name, "zzinc-m2"); !replaced {
		t.Fatalf("second write did not report replace")
	}
	if ids := r.authModelIDs(t, name); len(ids) != 1 || ids[0] != "zzinc-m2" {
		t.Fatalf("auth models after replace = %v, want [zzinc-m2]", ids)
	}
}
