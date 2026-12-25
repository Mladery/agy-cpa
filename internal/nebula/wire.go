package nebula

// Wire protocol translation.
//
// Half of the free-tier upstreams in this pool no longer serve
// /v1/chat/completions: they answer 400 chat_completions_disabled (omniai,
// xingchi), 404 "only supports the Responses API" (openmind) or 410 "retired"
// (freegg). A channel therefore declares which wire it speaks, and a chat
// request is translated per channel instead of failing over to a protocol the
// upstream does not have.
//
// The translation is deliberately one-way and lossless where it matters:
// messages, tool calls, tools, json mode, max tokens, temperature, stream.
// Anything the Responses API has no equivalent for (n, logprobs, logit_bias,
// stop sequences) is dropped rather than passed through, because an unknown
// field is a hard 400 on most of these gateways.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Wire values a channel may declare.
const (
	WireChat      = "chat"
	WireResponses = "responses"
)

// Wire returns the stored protocol, defaulting to chat. An unknown value is
// treated as chat so a typo cannot silently disable a channel.
func (e Endpoint) Wire() string {
	switch strings.ToLower(strings.TrimSpace(e.WireProtocol)) {
	case WireResponses, "response", "openai-responses":
		return WireResponses
	case WireChat, "", "openai", "chat-completions":
		return WireChat
	default:
		return WireChat
	}
}

// UsesResponses reports whether this channel needs the translation.
func (e Endpoint) UsesResponses() bool { return e.Wire() == WireResponses }

// ---- chat request -> responses request ----

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  []chatToolCall  `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

type chatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// responseInputItem is one entry of the Responses "input" array. The type field
// is omitted for plain messages (the API infers "message" from role).
type responseInputItem struct {
	Type    string              `json:"type,omitempty"`
	Role    string              `json:"role,omitempty"`
	Content []responseInputPart `json:"content,omitempty"`
	// function_call
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	// function_call_output
	Output string `json:"output,omitempty"`
}

type responseInputPart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// clampOutputTokens raises a token budget to the smallest the Responses API
// accepts. Callers routinely send max_tokens: 8 for a one-word probe; the chat
// wire tolerates it, while the responses wire answers
// 400 "Invalid 'max_output_tokens': integer below minimum value" and the whole
// request dies on a channel that would have served it.
func clampOutputTokens(n int) int {
	if n < minOutputTokens {
		return minOutputTokens
	}
	return n
}

// chatToResponses rewrites an OpenAI chat completion request into the response
// API shape and pins the upstream model id.
//
// forceStream asks the upstream for SSE even when the caller wanted one JSON
// object. Several of these gateways refuse non-streaming requests outright
// ("stream_required"), and the gateway can aggregate the stream itself — see
// aggregateResponsesSSE — so the caller still gets the shape it asked for.
func chatToResponses(body []byte, upstreamModel string, forceStream bool) ([]byte, error) {
	var in struct {
		Model               string          `json:"model"`
		Messages            []chatMessage   `json:"messages"`
		MaxTokens           int             `json:"max_tokens"`
		MaxCompletionTokens int             `json:"max_completion_tokens"`
		Temperature         *float64        `json:"temperature"`
		TopP                *float64        `json:"top_p"`
		Stream              bool            `json:"stream"`
		Tools               []chatTool      `json:"tools"`
		ToolChoice          json.RawMessage `json:"tool_choice"`
		ResponseFormat      json.RawMessage `json:"response_format"`
		ParallelToolCalls   *bool           `json:"parallel_tool_calls"`
		User                string          `json:"user"`
		Metadata            json.RawMessage `json:"metadata"`
		ReasoningEffort     string          `json:"reasoning_effort"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("parse chat request: %w", err)
	}

	out := map[string]any{"model": upstreamModel}
	if in.Stream || forceStream {
		out["stream"] = true
	}
	if in.MaxCompletionTokens > 0 {
		out["max_output_tokens"] = clampOutputTokens(in.MaxCompletionTokens)
	} else if in.MaxTokens > 0 {
		out["max_output_tokens"] = clampOutputTokens(in.MaxTokens)
	}
	if in.Temperature != nil {
		out["temperature"] = clampFloat(*in.Temperature, 0, maxTemperature)
	}
	if in.TopP != nil && *in.TopP > 0 {
		out["top_p"] = clampFloat(*in.TopP, 0, 1)
	}
	if in.User != "" {
		out["user"] = in.User
	}
	if len(in.Metadata) > 0 && string(in.Metadata) != "null" {
		out["metadata"] = in.Metadata
	}
	if in.ParallelToolCalls != nil {
		out["parallel_tool_calls"] = *in.ParallelToolCalls
	}
	if strings.TrimSpace(in.ReasoningEffort) != "" {
		out["reasoning"] = map[string]any{"effort": strings.TrimSpace(in.ReasoningEffort)}
	}

	var instructions []string
	items := make([]responseInputItem, 0, len(in.Messages))
	for _, msg := range in.Messages {
		switch strings.ToLower(strings.TrimSpace(msg.Role)) {
		case "system", "developer":
			if text := textOfContent(msg.Content); text != "" {
				instructions = append(instructions, text)
			}
		case "tool":
			items = append(items, responseInputItem{
				Type:   "function_call_output",
				CallID: msg.ToolCallID,
				Output: textOfContent(msg.Content),
			})
		default:
			partType := "input_text"
			if msg.Role == "assistant" {
				partType = "output_text"
			}
			text := textOfContent(msg.Content)
			if text != "" || len(msg.ToolCalls) == 0 {
				items = append(items, responseInputItem{
					Role:    msg.Role,
					Content: []responseInputPart{{Type: partType, Text: text}},
				})
			}
			for _, call := range msg.ToolCalls {
				items = append(items, responseInputItem{
					Type:      "function_call",
					CallID:    call.ID,
					Name:      call.Function.Name,
					Arguments: call.Function.Arguments,
				})
			}
		}
	}
	if len(instructions) > 0 {
		out["instructions"] = strings.Join(instructions, "\n\n")
	}
	out["input"] = items

	if len(in.Tools) > 0 {
		tools := make([]map[string]any, 0, len(in.Tools))
		for _, t := range in.Tools {
			if strings.ToLower(strings.TrimSpace(t.Type)) != "function" || t.Function.Name == "" {
				// Hosted tools (web_search, file_search) have a different shape
				// and are not translated: passing a mangled definition would
				// make the upstream reject the whole request.
				continue
			}
			item := map[string]any{
				"type":       "function",
				"name":       t.Function.Name,
				"parameters": t.Function.Parameters,
			}
			if t.Function.Description != "" {
				item["description"] = t.Function.Description
			}
			if t.Function.Strict != nil {
				item["strict"] = *t.Function.Strict
			}
			tools = append(tools, item)
		}
		if len(tools) > 0 {
			out["tools"] = tools
			if choice := responsesToolChoice(in.ToolChoice); choice != nil {
				out["tool_choice"] = choice
			}
		}
	}

	if format := responsesTextFormat(in.ResponseFormat); format != nil {
		out["text"] = map[string]any{"format": format}
	}

	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

type chatTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Strict      *bool           `json:"strict"`
	} `json:"function"`
}

// textOfContent flattens the two content shapes chat allows: a plain string or
// an array of parts. Image and audio parts are not translated; their text is.
func textOfContent(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return string(raw)
}

func responsesToolChoice(raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch s {
		case "auto", "none", "required":
			return s
		default:
			return nil
		}
	}
	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Function.Name != "" {
		return map[string]any{"type": "function", "name": obj.Function.Name}
	}
	return nil
}

func responsesTextFormat(raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var obj struct {
		Type       string          `json:"type"`
		JSONSchema json.RawMessage `json:"json_schema"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(obj.Type)) {
	case "json_object":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		var schema struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
			Strict *bool           `json:"strict"`
		}
		if err := json.Unmarshal(obj.JSONSchema, &schema); err != nil || len(schema.Schema) == 0 {
			return nil
		}
		format := map[string]any{
			"type":   "json_schema",
			"name":   schema.Name,
			"schema": schema.Schema,
		}
		if schema.Name == "" {
			format["name"] = "response"
		}
		if schema.Strict != nil {
			format["strict"] = *schema.Strict
		}
		return format
	default:
		return nil
	}
}

// ---- responses response -> chat completion ----

type responsesPayload struct {
	ID        string          `json:"id"`
	Object    string          `json:"object"`
	CreatedAt int64           `json:"created_at"`
	Model     string          `json:"model"`
	Status    string          `json:"status"`
	Output    []responsesItem `json:"output"`
	Usage     *responsesUsage `json:"usage"`
}

type responsesItem struct {
	Type    string            `json:"type"`
	ID      string            `json:"id"`
	Role    string            `json:"role"`
	Content []responsesPart   `json:"content"`
	CallID  string            `json:"call_id"`
	Name    string            `json:"name"`
	Args    string            `json:"arguments"`
	Status  string            `json:"status"`
	Summary []responsesPart   `json:"summary"`
	Action  json.RawMessage   `json:"action"`
	Error   json.RawMessage   `json:"error"`
	Tools   []json.RawMessage `json:"tools"`
}

type responsesPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type responsesUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

// responsesToChat turns a completed response object into a chat.completion.
func responsesToChat(body []byte, model string) ([]byte, error) {
	var p responsesPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("parse responses payload: %w", err)
	}
	text, reasoning, calls := collectOutput(p.Output)
	msg := map[string]any{"role": "assistant"}
	if text != "" || len(calls) == 0 {
		msg["content"] = text
	} else {
		msg["content"] = nil
	}
	if reasoning != "" {
		msg["reasoning_content"] = reasoning
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	finish := "stop"
	if len(calls) > 0 {
		finish = "tool_calls"
	}
	if strings.EqualFold(p.Status, "incomplete") {
		finish = "length"
	}
	out := map[string]any{
		"id":      chatID(p.ID),
		"object":  "chat.completion",
		"created": createdOrNow(p.CreatedAt),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": finish,
		}},
	}
	if p.Usage != nil {
		out["usage"] = map[string]int{
			"prompt_tokens":     p.Usage.InputTokens,
			"completion_tokens": p.Usage.OutputTokens,
			"total_tokens":      p.Usage.TotalTokens,
		}
	}
	return json.Marshal(out)
}

// collectOutput flattens a response's output array into assistant text,
// reasoning text (the Responses API's "reasoning" items carry it in summary
// and/or content parts) plus OpenAI-shaped tool calls.
func collectOutput(items []responsesItem) (string, string, []map[string]any) {
	var text strings.Builder
	var reasoning strings.Builder
	calls := make([]map[string]any, 0)
	for _, item := range items {
		switch strings.ToLower(item.Type) {
		case "message", "":
			for _, part := range item.Content {
				if part.Text != "" {
					text.WriteString(part.Text)
				}
			}
		case "reasoning":
			for _, part := range item.Summary {
				if part.Text != "" {
					reasoning.WriteString(part.Text)
				}
			}
			for _, part := range item.Content {
				if part.Text != "" {
					reasoning.WriteString(part.Text)
				}
			}
		case "function_call":
			calls = append(calls, map[string]any{
				"id":   item.CallID,
				"type": "function",
				"function": map[string]any{
					"name":      item.Name,
					"arguments": item.Args,
				},
			})
		}
	}
	return text.String(), reasoning.String(), calls
}

func chatID(id string) string {
	if strings.TrimSpace(id) == "" {
		return fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	return "chatcmpl-" + strings.TrimPrefix(id, "resp_")
}

func createdOrNow(v int64) int64 {
	if v > 0 {
		return v
	}
	return time.Now().Unix()
}

// ---- streaming translation ----

// streamResponsesToChat reads the response API SSE stream and writes chat
// completion chunks. The caller has already set the status and content type.
//
// The two formats disagree on almost everything, so this is an event-by-event
// mapper: text deltas become content deltas, function-call argument deltas
// become tool_calls deltas, and the terminal event carries the finish reason
// and usage.
func streamResponsesToChat(w http.ResponseWriter, body io.Reader, model, canonical string) {
	flusher, _ := w.(http.Flusher)
	sentRole := false
	sentFinish := false
	toolIndex := -1
	toolByCallID := map[string]int{}
	var pendingToolName string

	write := func(payload any) bool {
		raw, err := json.Marshal(payload)
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	chunk := func(delta map[string]any, finish any, usage map[string]int) map[string]any {
		payload := map[string]any{
			"id":      "chatcmpl-nebula",
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
		if usage != nil {
			payload["usage"] = usage
		}
		return payload
	}

	start := func() {
		if sentRole {
			return
		}
		sentRole = true
		write(chunk(map[string]any{"role": "assistant"}, nil, nil))
	}

	scanner := newSSEScanner(body)
	for {
		event, data, ok := scanner.next()
		if !ok {
			break
		}
		if len(data) == 0 {
			continue
		}
		switch event {
		case "response.output_text.delta":
			var ev struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(data, &ev) != nil || ev.Delta == "" {
				continue
			}
			start()
			write(chunk(map[string]any{"content": ev.Delta}, nil, nil))
		case "response.refusal.delta":
			var ev struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(data, &ev) != nil || ev.Delta == "" {
				continue
			}
			start()
			write(chunk(map[string]any{"content": ev.Delta}, nil, nil))
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			var ev struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(data, &ev) != nil || ev.Delta == "" {
				continue
			}
			start()
			write(chunk(map[string]any{"reasoning_content": ev.Delta}, nil, nil))
		case "response.output_item.added":
			var ev struct {
				Item struct {
					Type   string `json:"type"`
					CallID string `json:"call_id"`
					Name   string `json:"name"`
				} `json:"item"`
			}
			if json.Unmarshal(data, &ev) != nil {
				continue
			}
			if ev.Item.Type == "function_call" {
				start()
				toolIndex++
				id := ev.Item.CallID
				if id == "" {
					id = fmt.Sprintf("call_%d", toolIndex)
				}
				toolByCallID[id] = toolIndex
				pendingToolName = ev.Item.Name
				write(chunk(map[string]any{"tool_calls": []map[string]any{{
					"index":    toolIndex,
					"id":       id,
					"type":     "function",
					"function": map[string]any{"name": ev.Item.Name, "arguments": ""},
				}}}, nil, nil))
			}
		case "response.function_call_arguments.delta":
			var ev struct {
				ItemID string `json:"item_id"`
				CallID string `json:"call_id"`
				Delta  string `json:"delta"`
			}
			if json.Unmarshal(data, &ev) != nil || ev.Delta == "" {
				continue
			}
			idx, ok := toolByCallID[ev.CallID]
			if !ok {
				idx, ok = toolByCallID[ev.ItemID]
			}
			if !ok {
				idx = toolIndex + 1
				toolIndex = idx
				sent := map[string]any{
					"index":    idx,
					"id":       stringOr(ev.CallID, fmt.Sprintf("call_%d", idx)),
					"type":     "function",
					"function": map[string]any{"name": pendingToolName, "arguments": ""},
				}
				start()
				write(chunk(map[string]any{"tool_calls": []map[string]any{sent}}, nil, nil))
			}
			write(chunk(map[string]any{"tool_calls": []map[string]any{{
				"index":    idx,
				"function": map[string]any{"arguments": ev.Delta},
			}}}, nil, nil))
		case "response.completed", "response.incomplete":
			var ev struct {
				Response responsesPayload `json:"response"`
			}
			_ = json.Unmarshal(data, &ev)
			var usage map[string]int
			if ev.Response.Usage != nil {
				usage = map[string]int{
					"prompt_tokens":     ev.Response.Usage.InputTokens,
					"completion_tokens": ev.Response.Usage.OutputTokens,
					"total_tokens":      ev.Response.Usage.TotalTokens,
				}
			}
			finish := "stop"
			if len(ev.Response.Output) > 0 {
				if _, _, calls := collectOutput(ev.Response.Output); len(calls) > 0 {
					finish = "tool_calls"
				}
			}
			if event == "response.incomplete" {
				finish = "length"
			}
			start()
			write(chunk(map[string]any{}, finish, usage))
			sentFinish = true
		case "response.failed", "error":
			var ev struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(data, &ev)
			errPayload := map[string]any{
				"error": map[string]any{
					"message": stringOr(ev.Message, "upstream stream failed"),
					"type":    "upstream_error",
				},
			}
			write(errPayload)
			sentFinish = true
		}
		if sentFinish {
			break
		}
	}
	if !sentFinish {
		start()
		write(chunk(map[string]any{}, "stop", nil))
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func stringOr(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

// aggregateResponsesSSE folds a Responses API stream into one chat.completion.
//
// It exists because the upstream may only answer in SSE while the caller asked
// for a single JSON body: forcing the stream is what makes those channels
// usable at all, and this is the other half of that translation.
func aggregateResponsesSSE(body io.Reader, model string) ([]byte, error) {
	var text strings.Builder
	var reasoning strings.Builder
	type aggCall struct {
		id   string
		name string
		args strings.Builder
	}
	calls := make([]*aggCall, 0, 2)
	byID := map[string]*aggCall{}
	var usage map[string]int
	finish := "stop"
	completed := false

	sc := newSSEScanner(body)
	for {
		event, data, ok := sc.next()
		if !ok {
			break
		}
		if len(data) == 0 {
			continue
		}
		switch event {
		case "response.output_text.delta":
			var ev struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(data, &ev) == nil {
				text.WriteString(ev.Delta)
			}
		case "response.refusal.delta":
			var ev struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(data, &ev) == nil {
				text.WriteString(ev.Delta)
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			var ev struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(data, &ev) == nil {
				reasoning.WriteString(ev.Delta)
			}
		case "response.output_item.added":
			var ev struct {
				Item struct {
					Type   string `json:"type"`
					CallID string `json:"call_id"`
					Name   string `json:"name"`
				} `json:"item"`
			}
			if json.Unmarshal(data, &ev) != nil || ev.Item.Type != "function_call" {
				continue
			}
			call := &aggCall{id: ev.Item.CallID, name: ev.Item.Name}
			if call.id == "" {
				call.id = fmt.Sprintf("call_%d", len(calls))
			}
			calls = append(calls, call)
			byID[call.id] = call
		case "response.function_call_arguments.delta":
			var ev struct {
				CallID string `json:"call_id"`
				ItemID string `json:"item_id"`
				Delta  string `json:"delta"`
			}
			if json.Unmarshal(data, &ev) != nil {
				continue
			}
			call := byID[ev.CallID]
			if call == nil {
				call = byID[ev.ItemID]
			}
			if call != nil {
				call.args.WriteString(ev.Delta)
			}
		case "response.completed", "response.incomplete":
			var ev struct {
				Response responsesPayload `json:"response"`
			}
			_ = json.Unmarshal(data, &ev)
			if ev.Response.Usage != nil {
				usage = map[string]int{
					"prompt_tokens":     ev.Response.Usage.InputTokens,
					"completion_tokens": ev.Response.Usage.OutputTokens,
					"total_tokens":      ev.Response.Usage.TotalTokens,
				}
			}
			// Text and calls repeated in the terminal payload win: a stream that
			// dropped a delta must not produce a truncated answer.
			if t, r, c := collectOutput(ev.Response.Output); t != "" || r != "" || len(c) > 0 {
				if t != "" {
					text.Reset()
					text.WriteString(t)
				}
				if r != "" {
					reasoning.Reset()
					reasoning.WriteString(r)
				}
				if len(c) > 0 {
					calls = calls[:0]
					byID = map[string]*aggCall{}
					for _, raw := range c {
						fn, _ := raw["function"].(map[string]any)
						name, _ := fn["name"].(string)
						args, _ := fn["arguments"].(string)
						id, _ := raw["id"].(string)
						call := &aggCall{id: id, name: name}
						call.args.WriteString(args)
						calls = append(calls, call)
					}
				}
			}
			if event == "response.incomplete" {
				finish = "length"
			}
			completed = true
		}
		if completed {
			break
		}
	}

	msg := map[string]any{"role": "assistant"}
	content := text.String()
	if r := reasoning.String(); r != "" {
		msg["reasoning_content"] = r
	}
	if len(calls) > 0 {
		if content == "" {
			msg["content"] = nil
		} else {
			msg["content"] = content
		}
		out := make([]map[string]any, 0, len(calls))
		for _, call := range calls {
			out = append(out, map[string]any{
				"id":   call.id,
				"type": "function",
				"function": map[string]any{
					"name":      call.name,
					"arguments": call.args.String(),
				},
			})
		}
		msg["tool_calls"] = out
		finish = "tool_calls"
	} else {
		msg["content"] = content
	}
	payload := map[string]any{
		"id":      "chatcmpl-nebula",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": finish,
		}},
	}
	if usage != nil {
		payload["usage"] = usage
	}
	return json.Marshal(payload)
}

// sseScanner is a line-based SSE reader. It is deliberately small: the
// upstream streams are plain "event: x\ndata: {...}\n\n" frames, and using
// bufio.Scanner here would cap the frame at its default 64K token size.
type sseScanner struct {
	r     *lineReader
	event string
	data  []byte
	err   error
}

func newSSEScanner(r io.Reader) *sseScanner {
	return &sseScanner{r: newLineReader(r)}
}

func (s *sseScanner) next() (string, []byte, bool) {
	s.event = ""
	s.data = s.data[:0]
	for {
		line, err := s.r.readLine()
		if err != nil {
			if len(s.data) > 0 {
				return s.event, s.data, true
			}
			return "", nil, false
		}
		if len(line) == 0 {
			if len(s.data) > 0 {
				return s.event, s.data, true
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			s.event = strings.TrimSpace(line[len("event:"):])
			continue
		}
		if strings.HasPrefix(line, "data:") {
			piece := strings.TrimSpace(line[len("data:"):])
			if len(s.data) > 0 {
				s.data = append(s.data, '\n')
			}
			s.data = append(s.data, piece...)
		}
	}
}

// lineReader reads one line without Scanner's token ceiling.
type lineReader struct {
	r   io.Reader
	buf []byte
}

func newLineReader(r io.Reader) *lineReader {
	return &lineReader{r: r, buf: make([]byte, 0, 4096)}
}

func (l *lineReader) readLine() (string, error) {
	for {
		if i := indexByte(l.buf, '\n'); i >= 0 {
			line := string(l.buf[:i])
			l.buf = l.buf[i+1:]
			return strings.TrimSuffix(line, "\r"), nil
		}
		chunk := make([]byte, 32*1024)
		n, err := l.r.Read(chunk)
		if n > 0 {
			l.buf = append(l.buf, chunk[:n]...)
			continue
		}
		if err != nil {
			if len(l.buf) > 0 {
				line := string(l.buf)
				l.buf = nil
				return strings.TrimSuffix(line, "\r"), nil
			}
			return "", err
		}
	}
}

func indexByte(b []byte, c byte) int {
	for i := range b {
		if b[i] == c {
			return i
		}
	}
	return -1
}

// wantsStream reports whether a chat request asked for SSE.
func wantsStream(body []byte) bool {
	var probe struct {
		Stream bool `json:"stream"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return false
	}
	return probe.Stream
}

// copyResponseRaw streams a chat-shaped upstream answer straight through.
func copyResponseRaw(w http.ResponseWriter, res *http.Response) {
	copyResponse(w, res)
}
