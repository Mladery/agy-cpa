package executor

import (
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// compatExecutor builds an executor whose single OpenAI-compatible provider is
// named "wf-test" and has the passthrough switch in the requested state. The
// auth resolves to it through the provider name, which is how a config-driven
// channel is matched at runtime.
func compatExecutor(t *testing.T, passthrough bool) (*OpenAICompatExecutor, *cliproxyauth.Auth) {
	t.Helper()
	cfg := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{{
			Name:                     "wf-test",
			BaseURL:                  "https://gw.example.test/v1",
			PassthroughClientHeaders: passthrough,
		}},
	}
	auth := &cliproxyauth.Auth{Provider: "wf-test", Attributes: map[string]string{"base_url": "https://gw.example.test/v1"}}
	return &OpenAICompatExecutor{cfg: cfg}, auth
}

// The switch is per channel, so both directions matter: off must copy nothing
// (or every existing provider starts leaking the client's headers), on must copy
// what the gateway needs.
func TestApplyClientHeaderPassthroughRespectsChannelSwitch(t *testing.T) {
	incoming := http.Header{}
	incoming.Set("X-Litellm-Trace-Id", "trace-123")
	incoming.Set("User-Agent", "claude-cli/2.0.1")

	off, offAuth := compatExecutor(t, false)
	req := &http.Request{Header: http.Header{}}
	off.applyClientHeaderPassthrough(req, offAuth, cliproxyexecutor.Options{Headers: incoming})
	if got := req.Header.Get("X-Litellm-Trace-Id"); got != "" {
		t.Fatalf("passthrough copied a header while the channel has it off: %q", got)
	}

	on, onAuth := compatExecutor(t, true)
	req = &http.Request{Header: http.Header{}}
	on.applyClientHeaderPassthrough(req, onAuth, cliproxyexecutor.Options{Headers: incoming})
	if got := req.Header.Get("X-Litellm-Trace-Id"); got != "trace-123" {
		t.Fatalf("passthrough dropped the gateway header: %q", got)
	}
	if got := req.Header.Get("User-Agent"); got != "claude-cli/2.0.1" {
		t.Fatalf("user-agent = %q", got)
	}
}

func TestApplyClientHeaderPassthroughNeverForwardsCredentials(t *testing.T) {
	incoming := http.Header{}
	incoming.Set("Authorization", "Bearer sk-client-secret")
	incoming.Set("X-Api-Key", "sk-client-secret")
	incoming.Set("Cookie", "session=abc")
	incoming.Set("Content-Length", "42")
	incoming.Set("Connection", "X-Drop-Me")
	incoming.Set("X-Drop-Me", "connection-scoped")
	incoming.Set("X-Forwarded-For", "203.0.113.9")

	exec, auth := compatExecutor(t, true)
	req := &http.Request{Header: http.Header{}}
	exec.applyClientHeaderPassthrough(req, auth, cliproxyexecutor.Options{Headers: incoming})

	for _, banned := range []string{"Authorization", "X-Api-Key", "Cookie", "Content-Length", "X-Drop-Me", "X-Forwarded-For"} {
		if got := req.Header.Get(banned); got != "" {
			t.Fatalf("%s leaked upstream: %q", banned, got)
		}
	}
}

func TestApplyClientHeaderPassthroughKeepsMultiValue(t *testing.T) {
	incoming := http.Header{}
	incoming.Add("X-Multi", "a")
	incoming.Add("X-Multi", "b")

	exec, auth := compatExecutor(t, true)
	req := &http.Request{Header: http.Header{}}
	exec.applyClientHeaderPassthrough(req, auth, cliproxyexecutor.Options{Headers: incoming})
	if values := req.Header.Values("X-Multi"); len(values) != 2 {
		t.Fatalf("multi-value header = %v, want both values", values)
	}
}

// A provider added through the single-item management endpoint is registered
// incrementally; the executor keeps the *config.Config it was built with, so it
// cannot see the new entry. The switch therefore has to work from the auth
// attribute alone — otherwise a freshly bound windfarbet key silently drops the
// caller's headers until the process restarts.
func TestApplyClientHeaderPassthroughReadsAuthAttributeWithoutConfig(t *testing.T) {
	incoming := http.Header{}
	incoming.Set("X-Litellm-Trace-Id", "trace-abc")

	// Config knows nothing about this provider: the exact shape of an
	// incrementally added channel from the executor's point of view.
	exec := &OpenAICompatExecutor{cfg: &config.Config{}}
	auth := &cliproxyauth.Auth{
		Provider: "openai-compatible-wf-new",
		Attributes: map[string]string{
			"compat_name": "wf-new",
			cliproxyauth.AttributePassthroughClientHeaders: "true",
		},
	}
	req := &http.Request{Header: http.Header{}}
	exec.applyClientHeaderPassthrough(req, auth, cliproxyexecutor.Options{Headers: incoming})
	if got := req.Header.Get("X-Litellm-Trace-Id"); got != "trace-abc" {
		t.Fatalf("attribute-driven passthrough dropped the header: %q", got)
	}

	// The attribute must also be able to turn the channel off even when the
	// config snapshot still says on: that is the same staleness, other direction.
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name: "wf-new", BaseURL: "https://gw.example.test/v1", PassthroughClientHeaders: true,
	}}}
	exec = &OpenAICompatExecutor{cfg: cfg}
	auth = &cliproxyauth.Auth{
		Provider:   "openai-compatible-wf-new",
		Attributes: map[string]string{"compat_name": "wf-new", cliproxyauth.AttributePassthroughClientHeaders: "false"},
	}
	req = &http.Request{Header: http.Header{}}
	exec.applyClientHeaderPassthrough(req, auth, cliproxyexecutor.Options{Headers: incoming})
	if got := req.Header.Get("X-Litellm-Trace-Id"); got != "" {
		t.Fatalf("attribute=false still forwarded the header: %q", got)
	}
}
