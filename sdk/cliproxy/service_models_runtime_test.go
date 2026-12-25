package cliproxy

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
)

// compatProviderModelIDs lists the model ids a compat provider currently owns in
// the global registry.
func compatProviderModelIDs(t *testing.T, name string) []string {
	t.Helper()
	infos := registry.GetGlobalRegistry().GetAvailableModelsByProvider(util.OpenAICompatibleProviderKey(name))
	ids := make([]string, 0, len(infos))
	for _, info := range infos {
		if info != nil {
			ids = append(ids, info.ID)
		}
	}
	return ids
}

// compatProviderClientID mirrors the id syncOpenAICompatProviderModels uses.
func compatProviderClientID(name string) string {
	return "openai-compat-provider:" + name
}

// A provider added while the process is already running must reach the model
// registry. Before this existed the Discord portal could bind an AIS credential
// — writing the provider into the config and reloading it — and every request
// for the new model still failed with 400 "unknown provider for model" until
// somebody restarted the server.
func TestSyncOpenAICompatProviderModelsRegistersAtRuntime(t *testing.T) {
	const providerName = "ais-runtimeprobe"
	registry.GetGlobalRegistry().UnregisterClient(compatProviderClientID(providerName))
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(compatProviderClientID(providerName)) })

	// Reverse control: the provider must be absent beforehand, otherwise "it is
	// there afterwards" would prove nothing.
	if ids := compatProviderModelIDs(t, providerName); len(ids) != 0 {
		t.Fatalf("provider already registered before the test: %v", ids)
	}

	service := &Service{}
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name:    providerName,
		BaseURL: "http://127.0.0.1:8820/v1",
		Models:  []config.OpenAICompatibilityModel{{Name: "pg-deadbeef-gemini-3.8-flash"}},
	}}}
	service.syncOpenAICompatProviderModels(context.Background(), cfg)

	ids := compatProviderModelIDs(t, providerName)
	if len(ids) != 1 || ids[0] != "pg-deadbeef-gemini-3.8-flash" {
		t.Fatalf("registered models = %v, want the single pg- model", ids)
	}

	// Removing the provider has to reclaim its models, or the id stays routable
	// to an upstream that no longer exists.
	service.syncOpenAICompatProviderModels(context.Background(), &config.Config{})
	if ids := compatProviderModelIDs(t, providerName); len(ids) != 0 {
		t.Fatalf("models survived provider removal: %v", ids)
	}
}

// A disabled provider must not advertise models either, and flipping the flag
// back on must restore them without a restart.
func TestSyncOpenAICompatProviderModelsHonoursDisabled(t *testing.T) {
	const providerName = "ais-disabledprobe"
	registry.GetGlobalRegistry().UnregisterClient(compatProviderClientID(providerName))
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(compatProviderClientID(providerName)) })

	service := &Service{}
	disabled := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name:     providerName,
		BaseURL:  "http://127.0.0.1:8820/v1",
		Disabled: true,
		Models:   []config.OpenAICompatibilityModel{{Name: "pg-deadbeef-gemini-3.8-flash"}},
	}}}
	service.syncOpenAICompatProviderModels(context.Background(), disabled)
	if ids := compatProviderModelIDs(t, providerName); len(ids) != 0 {
		t.Fatalf("disabled provider advertised models: %v", ids)
	}

	enabled := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name:    providerName,
		BaseURL: "http://127.0.0.1:8820/v1",
		Models:  []config.OpenAICompatibilityModel{{Name: "pg-deadbeef-gemini-3.8-flash"}},
	}}}
	service.syncOpenAICompatProviderModels(context.Background(), enabled)
	if ids := compatProviderModelIDs(t, providerName); len(ids) != 1 {
		t.Fatalf("re-enabled provider models = %v, want 1", ids)
	}
}

// A provider with no models must unregister instead of leaving an empty client
// behind, and an unnamed provider must be skipped rather than registered under
// an empty key.
func TestSyncOpenAICompatProviderModelsSkipsEmptyProviders(t *testing.T) {
	service := &Service{}
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{
		{Name: "ais-emptymodels", BaseURL: "http://127.0.0.1:8820/v1"},
		{Name: "  ", BaseURL: "http://127.0.0.1:8820/v1", Models: []config.OpenAICompatibilityModel{{Name: "ghost"}}},
	}}
	service.syncOpenAICompatProviderModels(context.Background(), cfg)

	if ids := compatProviderModelIDs(t, "ais-emptymodels"); len(ids) != 0 {
		t.Fatalf("provider without models registered: %v", ids)
	}
	for clientID := range openAICompatModelClients {
		if clientID == compatProviderClientID("") {
			t.Fatalf("a provider with a blank name was registered")
		}
	}
}
