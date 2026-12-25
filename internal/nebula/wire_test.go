package nebula

// Tests for the three things added after the first deployment: the Responses
// API translation, the per-person allowance/switch, and the per-channel rate
// limits.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ---- wire translation ----

func TestChatToResponsesMapsMessagesAndTools(t *testing.T) {
	in := []byte(`{
		"model":"nebula-x",
		"max_tokens":128,
		"temperature":0.2,
		"stream":true,
		"messages":[
			{"role":"system","content":"be brief"},
			{"role":"user","content":[{"type":"text","text":"hi there"}]},
			{"role":"assistant","content":"calling","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"ok"}
		],
		"tools":[{"type":"function","function":{"name":"f","description":"d","parameters":{"type":"object"}}}],
		"tool_choice":"auto",
		"response_format":{"type":"json_object"}
	}`)
	out, err := chatToResponses(in, "vendor-x", false)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload["model"] != "vendor-x" {
		t.Fatalf("model = %v", payload["model"])
	}
	if payload["max_output_tokens"] != float64(128) {
		t.Fatalf("max_output_tokens = %v", payload["max_output_tokens"])
	}
	if payload["instructions"] != "be brief" {
		t.Fatalf("instructions = %v", payload["instructions"])
	}
	if payload["stream"] != true {
		t.Fatalf("stream = %v", payload["stream"])
	}
	items, _ := payload["input"].([]any)
	if len(items) != 4 {
		t.Fatalf("input has %d items, want message/assistant/function_call/function_call_output: %s", len(items), out)
	}
	tool := items[3].(map[string]any)
	if tool["type"] != "function_call_output" || tool["call_id"] != "call_1" || tool["output"] != "ok" {
		t.Fatalf("tool output item = %+v", tool)
	}
	tools, _ := payload["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v", payload["tools"])
	}
	if got := tools[0].(map[string]any); got["type"] != "function" || got["name"] != "f" {
		t.Fatalf("tool shape = %+v", got)
	}
	if text, _ := payload["text"].(map[string]any); text["format"].(map[string]any)["type"] != "json_object" {
		t.Fatalf("text.format = %v", payload["text"])
	}
	// A chat-only field must not leak into the responses payload.
	if got := payload["tool_choice"]; got != "auto" {
		t.Fatalf("tool_choice = %v, want the flat \"auto\"", got)
	}
	for _, dead := range []string{"messages", "max_tokens", "response_format"} {
		if _, found := payload[dead]; found {
			t.Fatalf("%q leaked into the responses payload", dead)
		}
	}
}

func TestResponsesToChatNonStreaming(t *testing.T) {
	in := []byte(`{
		"id":"resp_abc","object":"response","created_at":1700000000,"model":"vendor-x","status":"completed",
		"output":[
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello "},{"type":"output_text","text":"world"}]},
			{"type":"function_call","call_id":"call_9","name":"f","arguments":"{\"a\":2}"}
		],
		"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14}
	}`)
	out, err := responsesToChat(in, "nebula-x")
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	var payload struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Created int64  `json:"created"`
		Choices []struct {
			Message struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]int `json:"usage"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload.Object != "chat.completion" || payload.Model != "nebula-x" {
		t.Fatalf("shape = %+v", payload)
	}
	choice := payload.Choices[0]
	if choice.Message.Content != "hello world" {
		t.Fatalf("content = %q", choice.Message.Content)
	}
	if choice.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason = %q", choice.FinishReason)
	}
	if len(choice.Message.ToolCalls) != 1 || choice.Message.ToolCalls[0].Function.Name != "f" {
		t.Fatalf("tool calls = %+v", choice.Message.ToolCalls)
	}
	if payload.Usage["prompt_tokens"] != 10 || payload.Usage["completion_tokens"] != 4 {
		t.Fatalf("usage = %v", payload.Usage)
	}
}

func TestStreamingResponsesBecomesChatSSE(t *testing.T) {
	stream := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_1"}}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"Hel"}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"lo"}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Hello"}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	streamResponsesToChat(rec, strings.NewReader(stream), "nebula-x", "")

	body := rec.Body.String()
	if !strings.Contains(body, `"content":"Hel"`) || !strings.Contains(body, `"content":"lo"`) {
		t.Fatalf("deltas missing:\n%s", body)
	}
	if !strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("no finish chunk:\n%s", body)
	}
	if !strings.Contains(body, `"completion_tokens":2`) {
		t.Fatalf("usage not carried:\n%s", body)
	}
	if !strings.HasSuffix(strings.TrimSpace(body), "data: [DONE]") {
		t.Fatalf("stream does not end with [DONE]:\n%s", body)
	}
}

// A channel that only speaks /responses must be usable end to end: the request
// is translated, the answer is translated back, and /chat/completions is never
// called on it.
func TestResponsesWireChannelEndToEnd(t *testing.T) {
	fresh(t)
	if _, err := SaveSettings(true, 50); err != nil {
		t.Fatal(err)
	}
	var gotPath, gotModel, gotInstructions string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"chat_completions_disabled"}}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Model        string `json:"model"`
			Instructions string `json:"instructions"`
		}
		_ = json.Unmarshal(body, &payload)
		gotModel, gotInstructions = payload.Model, payload.Instructions
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"completed","model":"vendor-m",
			"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"pong"}]}],
			"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`))
	}))
	defer srv.Close()

	ep, err := UpsertEndpoint(Endpoint{
		Name: "only-responses", BaseURL: srv.URL + "/v1", APIKey: "sk-x",
		WireProtocol: "responses", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GroupModels(ep.ID, []string{"vendor-m"}, 10, map[string]string{"vendor-m": "m"}); err != nil {
		t.Fatal(err)
	}

	rec := serve([]byte(`{"model":"nebula-m","messages":[{"role":"system","content":"be nice"},{"role":"user","content":"ping"}]}`))
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1/responses" {
		t.Fatalf("upstream path = %q, want /v1/responses", gotPath)
	}
	if gotModel != "vendor-m" {
		t.Fatalf("upstream model = %q", gotModel)
	}
	if gotInstructions != "be nice" {
		t.Fatalf("instructions = %q", gotInstructions)
	}
	if !strings.Contains(rec.Body.String(), `"content":"pong"`) {
		t.Fatalf("chat body not produced: %s", rec.Body.String())
	}
	if rec.Header().Get("x-nebula-wire") != "responses" {
		t.Fatalf("x-nebula-wire = %q", rec.Header().Get("x-nebula-wire"))
	}
}

func TestEndpointWireDefaultsToChat(t *testing.T) {
	cases := map[string]string{
		"":                  WireChat,
		"chat":              WireChat,
		"responses":         WireResponses,
		" Responses ":       WireResponses,
		"openai-responses":  WireResponses,
		"something-unknown": WireChat,
	}
	for raw, want := range cases {
		ep := Endpoint{WireProtocol: raw}
		if got := ep.Wire(); got != want {
			t.Fatalf("Wire(%q) = %q, want %q", raw, got, want)
		}
	}
}

// ---- per-person allowance and switch ----

// resolverFor swaps the identity resolver for one test and restores it after.
func resolverFor(t *testing.T, id string, known bool) {
	t.Helper()
	SetUserResolver(func(context.Context) Caller { return Caller{ID: id, Known: known} })
	t.Cleanup(func() { SetUserResolver(nil) })
}

func serveAs(body []byte) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	ServeChat(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body))), body)
	return rec
}

// 50 calls is per person: one caller exhausting their day must not touch
// anyone else's counter.
func TestQuotaIsPerCaller(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 2)
	ok := upstream(t, 200, nil)
	defer ok.Close()
	addChannel(t, "ok", ok.URL, "m")

	resolverFor(t, "alice", true)
	_ = SaveUserEnabled("alice", true)
	_ = SaveUserEnabled("bob", true)
	resolverFor(t, "alice", true)
	for i := 0; i < 2; i++ {
		if rec := serveAs([]byte(`{"model":"nebula-m"}`)); rec.Code != 200 {
			t.Fatalf("alice call %d = %d", i, rec.Code)
		}
	}
	if rec := serveAs([]byte(`{"model":"nebula-m"}`)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("alice third call = %d, want 429", rec.Code)
	}
	if v := QuotaFor("alice"); v.Used != 2 {
		t.Fatalf("alice used = %d", v.Used)
	}
	if v := QuotaFor("bob"); v.Used != 0 {
		t.Fatalf("bob was charged for alice's calls: %+v", v)
	}

	resolverFor(t, "bob", true)
	if rec := serveAs([]byte(`{"model":"nebula-m"}`)); rec.Code != 200 {
		t.Fatalf("bob should still have his own allowance, got %d %s", rec.Code, rec.Body.String())
	}
	if v := QuotaFor("bob"); v.Used != 1 {
		t.Fatalf("bob used = %d", v.Used)
	}
}

// The portal page is opt-in: a portal account that never touched its switch is
// refused, and a caller the gateway cannot map to an account is not.
func TestPersonalSwitchGate(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	ok := upstream(t, 200, nil)
	defer ok.Close()
	addChannel(t, "ok", ok.URL, "m")

	resolverFor(t, "carol", true)
	rec := serveAs([]byte(`{"model":"nebula-m"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for an account that never opted in", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "user_disabled") {
		t.Fatalf("code = %s", rec.Body.String())
	}

	if err := SaveUserEnabled("carol", true); err != nil {
		t.Fatal(err)
	}
	if rec := serveAs([]byte(`{"model":"nebula-m"}`)); rec.Code != 200 {
		t.Fatalf("after opting in status = %d body=%s", rec.Code, rec.Body.String())
	}

	// An unmapped key (management, probe) is bound by the global switch only.
	resolverFor(t, "some-management-key", false)
	if rec := serveAs([]byte(`{"model":"nebula-m"}`)); rec.Code != 200 {
		t.Fatalf("unmapped caller refused: %d %s", rec.Code, rec.Body.String())
	}
}

// The catalogue must follow the two switches, not just the all-model one: a
// name whose entry point is closed is a name the client can only fail on.
func TestCatalogueFollowsModes(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	ep, err := UpsertEndpoint(Endpoint{Name: "c", BaseURL: "https://c.example.com/v1", APIKey: "k", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GroupModels(ep.ID, []string{"m-one"}, 10, nil); err != nil {
		t.Fatal(err)
	}

	// Both open: both names.
	_, _ = SaveModes(true, true)
	if ids := catalogueIDs(); !ids["nebula-m-one"] || !ids["nebula-allmodel"] {
		t.Fatalf("both modes: %v", ids)
	}
	// Only the per-model entry.
	_, _ = SaveModes(true, false)
	if ids := catalogueIDs(); !ids["nebula-m-one"] || ids["nebula-allmodel"] {
		t.Fatalf("model only: %v", ids)
	}
	// Only the all-model entry.
	_, _ = SaveModes(false, true)
	if ids := catalogueIDs(); ids["nebula-m-one"] || !ids["nebula-allmodel"] {
		t.Fatalf("allmodel only: %v", ids)
	}
	// Both closed: nothing advertised.
	_, _ = SaveModes(false, false)
	if ids := catalogueIDs(); len(ids) != 0 {
		t.Fatalf("both closed: %v", ids)
	}
}

func catalogueIDs() map[string]bool {
	out := map[string]bool{}
	for _, m := range Catalogue() {
		out[m.ID] = true
	}
	return out
}

// ---- per-channel rate limits ----

// One channel, RPM 1: the second call finds it over budget, and with no other
// route the pool reports busy instead of spending the caller's allowance.
func TestRPMBudgetSkipsChannel(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	ok := upstream(t, 200, nil)
	defer ok.Close()
	ep, err := UpsertEndpoint(Endpoint{Name: "tight", BaseURL: ok.URL, APIKey: "k", RPM: 1, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GroupModels(ep.ID, []string{"m"}, 10, nil); err != nil {
		t.Fatal(err)
	}

	if rec := serve([]byte(`{"model":"nebula-m"}`)); rec.Code != 200 {
		t.Fatalf("first = %d", rec.Code)
	}
	rec := serve([]byte(`{"model":"nebula-m"}`))
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "pool_busy") {
		t.Fatalf("second = %d %s", rec.Code, rec.Body.String())
	}
	if v := CurrentQuota(); v.Used != 1 {
		t.Fatalf("a busy request consumed allowance: %+v", v)
	}
}

// A second channel with budget left must take the call the first one refuses.
func TestRPMBusyChannelFailsOver(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	first := upstream(t, 200, nil)
	defer first.Close()
	second := upstream(t, 200, nil)
	defer second.Close()
	a, _ := UpsertEndpoint(Endpoint{Name: "a", BaseURL: first.URL, APIKey: "k", RPM: 1, Enabled: true})
	b, _ := UpsertEndpoint(Endpoint{Name: "b", BaseURL: second.URL, APIKey: "k", Enabled: true})
	if _, err := GroupModels(a.ID, []string{"m"}, 10, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := GroupModels(b.ID, []string{"m"}, 10, nil); err != nil {
		t.Fatal(err)
	}
	// Both routes point at the same model; whichever is tried first, the second
	// request must still be served by the channel with budget left.
	for i := 0; i < 2; i++ {
		if rec := serve([]byte(`{"model":"nebula-m"}`)); rec.Code != 200 {
			t.Fatalf("call %d = %d %s", i, rec.Code, rec.Body.String())
		}
	}
}

func TestConcurrencyCapSkipsChannel(t *testing.T) {
	fresh(t)
	ep := Endpoint{ID: "busy", MaxConcurrency: 1}
	release, ok, why := acquireChannel(ep, time.Now())
	if !ok {
		t.Fatalf("first acquire refused: %s", why)
	}
	if _, ok, why := acquireChannel(ep, time.Now()); ok || why != "concurrency" {
		t.Fatalf("second acquire = %v %q", ok, why)
	}
	release()
	if _, ok, why := acquireChannel(ep, time.Now()); !ok {
		t.Fatalf("after release acquire refused: %s", why)
	}
}

// 渠道存的是 chat，但上游已经把 /chat/completions 关了：请求必须自动改走
// responses 并成功，而不是把 400 直接甩给客户端。存储里的协议不被改写 ——
// 面板才是那个值的唯一主人。
func TestChatChannelAutoUpgradesToResponses(t *testing.T) {
	fresh(t)
	_, _ = SaveSettings(true, 50)
	var chatHits, respHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			chatHits++
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"chat_completions_disabled","message":"本站已停用 /v1/chat/completions 接口，请改用 /v1/responses"}}`))
		case "/v1/responses":
			respHits++
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_2","object":"response","status":"completed","model":"vendor-m",
				"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"auto"}]}],
				"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ep, err := UpsertEndpoint(Endpoint{Name: "chat-only", BaseURL: srv.URL + "/v1", APIKey: "k", Enabled: true})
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
	if chatHits != 1 || respHits != 1 {
		t.Fatalf("chat=%d responses=%d, want one of each (chat then the responses retry)", chatHits, respHits)
	}
	if !strings.Contains(rec.Body.String(), `"content":"auto"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if got := LoadEndpoints()[0].Wire(); got != WireChat {
		t.Fatalf("stored wire was rewritten to %q; the panel owns that field", got)
	}
	if rec.Header().Get("x-nebula-wire") != "responses" {
		t.Fatalf("x-nebula-wire = %q", rec.Header().Get("x-nebula-wire"))
	}
}

// The Responses API carries reasoning in "reasoning" items (summary/content
// parts) and in reasoning_*_text.delta events. The chat shape has one field
// for it, reasoning_content, so the translation must not drop it.
func TestResponsesReasoningBecomesReasoningContent(t *testing.T) {
	in := []byte(`{
		"id":"resp_r","object":"response","model":"vendor-x","status":"completed",
		"output":[
			{"type":"reasoning","summary":[{"type":"summary_text","text":"step one. "}],"content":[{"type":"reasoning_text","text":"step two."}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"42"}]}
		]
	}`)
	out, err := responsesToChat(in, "nebula-x")
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	var payload struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := payload.Choices[0].Message.ReasoningContent; got != "step one. step two." {
		t.Fatalf("reasoning_content = %q", got)
	}
	if payload.Choices[0].Message.Content != "42" {
		t.Fatalf("content = %q", payload.Choices[0].Message.Content)
	}
}

func TestStreamingResponsesReasoningDeltas(t *testing.T) {
	stream := strings.Join([]string{
		`event: response.reasoning_summary_text.delta`,
		`data: {"type":"response.reasoning_summary_text.delta","delta":"think "}`,
		``,
		`event: response.reasoning_text.delta`,
		`data: {"type":"response.reasoning_text.delta","delta":"more"}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"answer"}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"answer"}]}]}}`,
		``,
	}, "\n")
	rec := httptest.NewRecorder()
	streamResponsesToChat(rec, strings.NewReader(stream), "nebula-x", "")
	body := rec.Body.String()
	if !strings.Contains(body, `"reasoning_content":"think "`) || !strings.Contains(body, `"reasoning_content":"more"`) {
		t.Fatalf("reasoning deltas missing:\n%s", body)
	}
	if !strings.Contains(body, `"content":"answer"`) {
		t.Fatalf("content delta missing:\n%s", body)
	}
}

func TestAggregateResponsesKeepsReasoning(t *testing.T) {
	stream := strings.Join([]string{
		`event: response.reasoning_summary_text.delta`,
		`data: {"type":"response.reasoning_summary_text.delta","delta":"pondering"}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"done"}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}}`,
		``,
	}, "\n")
	out, err := aggregateResponsesSSE(strings.NewReader(stream), "nebula-x")
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	var payload struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload.Choices[0].Message.ReasoningContent != "pondering" || payload.Choices[0].Message.Content != "done" {
		t.Fatalf("message = %+v", payload.Choices[0].Message)
	}
}
