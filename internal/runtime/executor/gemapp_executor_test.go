package executor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/wsrelay"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// gemAppTestFrame encodes one frame the way the upstream does: the length counts
// UTF-16 code units from the newline that follows the digits, and a trailing
// newline separates the next frame.
func gemAppTestFrame(payload string) string {
	units := 0
	for _, value := range payload {
		if value > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return strings.Join([]string{itoa(int64(units + 1)), payload}, "\n") + "\n"
}

// gemAppTestPayload builds a wrb.fr frame body carrying one candidate snapshot.
func gemAppTestPayload(t *testing.T, text string, final bool) string {
	t.Helper()
	candidate := []any{nil, []any{text}}
	if final {
		// Slot 8 carries [2] on the terminal candidate snapshot.
		for len(candidate) < 8 {
			candidate = append(candidate, nil)
		}
		candidate = append(candidate, []any{2})
	}
	body := make([]any, 5)
	body[4] = []any{candidate}
	bodyJSON, errMarshal := json.Marshal(body)
	if errMarshal != nil {
		t.Fatalf("marshal body: %v", errMarshal)
	}
	outer, errOuter := json.Marshal([]any{[]any{"wrb.fr", nil, string(bodyJSON)}})
	if errOuter != nil {
		t.Fatalf("marshal frame: %v", errOuter)
	}
	return string(outer)
}

func TestGemAppFrameParserHandlesUTF16LengthsAcrossChunks(t *testing.T) {
	first := gemAppTestFrame(gemAppTestPayload(t, "你好", false))
	second := gemAppTestFrame(gemAppTestPayload(t, "你好世界😀", true))
	stream := ")]}'\n\n" + first + second

	parser := newGemAppFrameParser()
	var got []gemAppDelta
	emit := func(delta gemAppDelta) error {
		got = append(got, delta)
		return nil
	}
	// Feed three bytes at a time: frame markers, multi-byte runes and astral
	// characters all have to survive an arbitrary split.
	for offset := 0; offset < len(stream); offset += 3 {
		end := offset + 3
		if end > len(stream) {
			end = len(stream)
		}
		if err := parser.Feed([]byte(stream[offset:end]), emit); err != nil {
			t.Fatalf("Feed() error = %v", err)
		}
	}
	if parser.state.text != "你好世界😀" {
		t.Fatalf("assembled text = %q, want %q", parser.state.text, "你好世界😀")
	}
	var joined strings.Builder
	for _, delta := range got {
		joined.WriteString(delta.Text)
	}
	if joined.String() != "你好世界😀" {
		t.Fatalf("delta join = %q, want %q", joined.String(), "你好世界😀")
	}
	if !parser.state.done {
		t.Fatal("final candidate flag was not observed")
	}
}

func TestGemAppModelNamingUsesRobinPrefixAndLiveSlug(t *testing.T) {
	model := gemAppModel{
		id: "abc123", number: 5, capacity: 1, field: 12,
		name: "robin-gemini-3.8-flash", display: "3.8 Flash", category: "Flash",
	}
	for _, requested := range []string{
		"robin-gemini-3.8-flash",
		"robin-gemini-3-8-flash",
		"robin-3.8-flash",
		"gemini-3.8-flash",
		"3.8-flash",
	} {
		matched, ok := matchGemAppModel([]gemAppModel{model}, requested)
		if !ok || matched.id != model.id {
			t.Fatalf("matchGemAppModel(%q) = %+v, %v; want the 3.8 Flash entry", requested, matched, ok)
		}
	}
	if _, ok := matchGemAppModel([]gemAppModel{model}, "robin-gemini-9.9-ultra"); ok {
		t.Fatal("an unknown model must not resolve")
	}
}

func TestGemAppBuildInnerPopulatesRequiredSlots(t *testing.T) {
	spec, ok := matchGemAppModel(gemAppBuiltinModels, "robin-gemini-pro")
	if !ok {
		t.Fatal("the builtin Pro entry is not resolvable")
	}
	const sessionUUID = "AAAA-BBBB"
	inner := gemAppBuildInner("hi", spec, sessionUUID, true)
	if len(inner) != 81 {
		t.Fatalf("inner length = %d, want 81", len(inner))
	}
	if inner[59] != sessionUUID {
		t.Fatalf("slot 59 = %v, want %q", inner[59], sessionUUID)
	}
	if inner[79] != spec.number {
		t.Fatalf("slot 79 = %v, want %d", inner[79], spec.number)
	}
	if inner[80] != 2 {
		t.Fatalf("slot 80 = %v, want 2 for extended thinking", inner[80])
	}
	header := gemAppModelHeaderValue(spec, sessionUUID, true)
	if !strings.Contains(header, sessionUUID) || !strings.Contains(header, spec.id) {
		t.Fatalf("model header %q is missing the uuid or model id", header)
	}
}

// TestGemAppExecutorStreamsThroughRelay drives the whole path: the executor asks
// the relay for a StreamGenerate call, a fake browser answers with real frame
// bytes, and the output must decode back into Gemini chunks.
func TestGemAppExecutorStreamsThroughRelay(t *testing.T) {
	const authID = "gemapp-test-relay"
	connected := make(chan struct{})
	var connectedOnce sync.Once

	relay := wsrelay.NewManager(wsrelay.Options{
		ProviderFactory: func(*http.Request) (string, error) { return authID, nil },
		OnConnected: func(provider string, _ string) {
			if provider == authID {
				connectedOnce.Do(func() { close(connected) })
			}
		},
	})
	server := httptest.NewServer(relay.Handler())
	defer server.Close()
	defer func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Errorf("relay stop error = %v", errStop)
		}
	}()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + relay.Path()
	conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Errorf("websocket close error = %v", errClose)
		}
	}()
	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for relay connection")
	}

	clientDone := make(chan error, 1)
	go func() {
		for {
			var msg wsrelay.Message
			if errRead := conn.ReadJSON(&msg); errRead != nil {
				clientDone <- nil
				return
			}
			if msg.Type != wsrelay.MessageTypeHTTPReq {
				continue
			}
			url, _ := msg.Payload["url"].(string)
			if strings.Contains(url, "batchexecute") {
				// Catalog read fails on purpose: the executor must fall back to the
				// builtin entry instead of failing the request.
				if errWrite := conn.WriteJSON(wsrelay.Message{
					ID:      msg.ID,
					Type:    wsrelay.MessageTypeError,
					Payload: map[string]any{"status": float64(http.StatusBadGateway), "error": "test: catalog offline"},
				}); errWrite != nil {
					clientDone <- errWrite
					return
				}
				continue
			}
			if !strings.Contains(url, "StreamGenerate") {
				clientDone <- nil
				return
			}
			if errWrite := conn.WriteJSON(wsrelay.Message{
				ID:      msg.ID,
				Type:    wsrelay.MessageTypeStreamStart,
				Payload: map[string]any{"status": float64(http.StatusOK), "headers": map[string]any{"content-type": []any{"text/plain"}}},
			}); errWrite != nil {
				clientDone <- errWrite
				return
			}
			stream := ")]}'\n\n" +
				gemAppTestFrame(gemAppTestPayload(t, "Hello", false)) +
				gemAppTestFrame(gemAppTestPayload(t, "Hello there", true))
			for _, piece := range []string{stream[:len(stream)/2], stream[len(stream)/2:]} {
				if errWrite := conn.WriteJSON(wsrelay.Message{
					ID:      msg.ID,
					Type:    wsrelay.MessageTypeStreamChunk,
					Payload: map[string]any{"data": piece},
				}); errWrite != nil {
					clientDone <- errWrite
					return
				}
			}
			if errWrite := conn.WriteJSON(wsrelay.Message{
				ID:      msg.ID,
				Type:    wsrelay.MessageTypeStreamEnd,
				Payload: map[string]any{"status": float64(http.StatusOK)},
			}); errWrite != nil {
				clientDone <- errWrite
				return
			}
			clientDone <- nil
			return
		}
	}()

	exec := NewGemAppExecutor(&config.Config{}, relay)
	result, errStream := exec.ExecuteStream(context.Background(), &cliproxyauth.Auth{
		ID:         authID,
		Provider:   "gemapp",
		Attributes: map[string]string{gemAppAttrAT: "test-at-token"},
	}, cliproxyexecutor.Request{
		Model:   "robin-gemini-pro",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}

	var text strings.Builder
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		if value := gjson.GetBytes(chunk.Payload, "candidates.0.content.parts.0.text"); value.Exists() {
			text.WriteString(value.String())
		}
	}
	if got := text.String(); got != "Hello there" {
		t.Fatalf("streamed text = %q, want %q", got, "Hello there")
	}
	if errClient := <-clientDone; errClient != nil {
		t.Fatal(errClient)
	}
}

// TestGemAppModelsUnionLiveCatalogWithBuiltins covers the regression that made
// robin-gemini-pro / robin-gemini-flash answer "unknown provider for model …":
// the live catalog for the account returned a single entry, and replacing the
// builtin list with it retired the two long-standing names.
func TestGemAppModelsUnionLiveCatalogWithBuiltins(t *testing.T) {
	const authID = "gemapp-test-union"
	exec := NewGemAppExecutor(&config.Config{}, nil)
	exec.catalogs[authID] = &gemAppCatalog{
		models: []gemAppModel{{
			id: "liveauto", number: 7, capacity: 1, field: 12,
			name: "robin-gemini-auto", display: "Auto", category: "Auto",
		}},
		fetched: time.Now(),
	}
	models := exec.Models(context.Background(), &cliproxyauth.Auth{ID: authID, Provider: "gemapp"})
	got := make(map[string]bool, len(models))
	for _, model := range models {
		if model != nil {
			got[model.ID] = true
		}
	}
	for _, want := range []string{"robin-gemini-auto", "robin-gemini-pro", "robin-gemini-flash"} {
		if !got[want] {
			t.Fatalf("Models() is missing %q; got %v", want, got)
		}
	}
	if len(models) != 3 {
		t.Fatalf("Models() returned %d entries, want 3 (one live, two builtin): %v", len(models), got)
	}
}

// TestGemAppModelsFallBackToBuiltinsOnCatalogError keeps a broken catalog read
// from emptying the channel.
func TestGemAppModelsFallBackToBuiltinsOnCatalogError(t *testing.T) {
	const authID = "gemapp-test-error"
	exec := NewGemAppExecutor(&config.Config{}, nil)
	exec.catalogs[authID] = &gemAppCatalog{
		fetched: time.Now(),
		err:     statusErr{code: http.StatusBadGateway, msg: "catalog read failed"},
	}
	models := exec.Models(context.Background(), &cliproxyauth.Auth{ID: authID, Provider: "gemapp"})
	if len(models) != len(gemAppBuiltinModels) {
		t.Fatalf("Models() returned %d entries on a catalog error, want %d builtin entries", len(models), len(gemAppBuiltinModels))
	}
}

// TestMergeGemAppModelsPrefersLiveEntry locks the union semantics: a live entry
// wins over the builtin entry with the same name, and no name appears twice.
func TestMergeGemAppModelsPrefersLiveEntry(t *testing.T) {
	live := []gemAppModel{{
		id: "livepro", number: 9, capacity: 2, field: 13,
		name: "robin-gemini-pro", display: "Pro", category: "Pro",
	}}
	merged := mergeGemAppModels(live, gemAppBuiltinModels)
	if len(merged) != len(gemAppBuiltinModels) {
		t.Fatalf("merged length = %d, want %d", len(merged), len(gemAppBuiltinModels))
	}
	pro, ok := matchGemAppModel(merged, "robin-gemini-pro")
	if !ok || pro.id != "livepro" {
		t.Fatalf("robin-gemini-pro resolved to %+v, want the live entry", pro)
	}
	if _, ok := matchGemAppModel(merged, "robin-gemini-flash"); !ok {
		t.Fatal("robin-gemini-flash must survive the merge")
	}
}

// TestGemAppModelFingerprintIsOrderInsensitive ensures a catalog that only
// reorders entries does not look like a change and re-trigger registration.
func TestGemAppModelFingerprintIsOrderInsensitive(t *testing.T) {
	a := []gemAppModel{{name: "robin-gemini-auto"}, {name: "robin-gemini-pro"}}
	b := []gemAppModel{{name: "ROBIN-GEMINI-PRO"}, {name: "robin-gemini-auto"}}
	if gemAppModelFingerprint(a) != gemAppModelFingerprint(b) {
		t.Fatalf("fingerprints differ for the same set: %q vs %q", gemAppModelFingerprint(a), gemAppModelFingerprint(b))
	}
	c := []gemAppModel{{name: "robin-gemini-auto"}}
	if gemAppModelFingerprint(a) == gemAppModelFingerprint(c) {
		t.Fatal("a shrunk catalog must produce a different fingerprint")
	}
}

// TestGemAppCatalogChangeHandlerReceivesAuthID pins the contract the service
// relies on: the hook is called with the credential identifier.
func TestGemAppCatalogChangeHandlerReceivesAuthID(t *testing.T) {
	const authID = "gemapp-test-notify"
	exec := NewGemAppExecutor(&config.Config{}, nil)
	notified := make(chan string, 2)
	exec.SetCatalogChangeHandler(func(id string) { notified <- id })
	exec.notifyCatalogChange(authID)
	select {
	case id := <-notified:
		if id != authID {
			t.Fatalf("handler received %q, want %q", id, authID)
		}
	case <-time.After(time.Second):
		t.Fatal("catalog change handler was not invoked")
	}
}
