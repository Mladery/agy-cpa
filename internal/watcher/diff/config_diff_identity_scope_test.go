package diff

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// TestBuildConfigChangeDetails_SessionAffinityIdentityScope covers the change reporting for
// the two new routing keys: they must be reported when they change and stay silent when the
// effective configuration is unchanged.
func TestBuildConfigChangeDetails_SessionAffinityIdentityScope(t *testing.T) {
	t.Parallel()

	oldCfg := &config.Config{Routing: config.RoutingConfig{
		SessionAffinity:              true,
		SessionAffinityIdentityScope: config.SessionAffinityIdentityScopeConversation,
		SessionAffinityPersistPath:   "auths/session-affinity-old.json",
	}}
	newCfg := &config.Config{Routing: config.RoutingConfig{
		SessionAffinity:              true,
		SessionAffinityIdentityScope: config.SessionAffinityIdentityScopeCaller,
		SessionAffinityPersistPath:   "auths/session-affinity-new.json",
	}}

	details := BuildConfigChangeDetails(oldCfg, newCfg)
	expectContains(t, details, `routing.session-affinity-identity-scope: "conversation" -> "caller"`)
	expectContains(t, details, `routing.session-affinity-persist-path: "auths/session-affinity-old.json" -> "auths/session-affinity-new.json"`)

	same := BuildConfigChangeDetails(newCfg, newCfg)
	if len(same) != 0 {
		t.Fatalf("identical routing configuration reported changes: %v", same)
	}

	// Padding must not be reported as a change for the scope key, exactly like the persist path.
	padded := &config.Config{Routing: config.RoutingConfig{
		SessionAffinity:              true,
		SessionAffinityIdentityScope: "  caller  ",
		SessionAffinityPersistPath:   "auths/session-affinity-new.json",
	}}
	if got := BuildConfigChangeDetails(newCfg, padded); len(got) != 0 {
		t.Fatalf("whitespace-padded scope reported changes: %v", got)
	}
	if joined := strings.Join(details, "\n"); strings.Contains(joined, "session-affinity-ttl") {
		t.Fatalf("unchanged TTL reported a change: %s", joined)
	}
}
