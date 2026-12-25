package nebula

// Request filtering.
//
// Routing here is random: the same body can land on a chat-wire gateway, a
// responses-wire gateway, a Claude model behind an OpenAI shim, or a text-only
// model that refuses image parts. A parameter one channel ignores is a hard 400
// on the next, so a caller's stray field (n: 3, logit_bias, temperature: 1.8,
// max_tokens: 8) used to fail whichever channel the dice picked.
//
// So every request is normalised once, before a channel is drawn, down to the
// intersection of what these gateways accept: a fixed field set, values clamped
// into range, structurally invalid sub-objects removed. The filter never
// rewrites the conversation — text, roles and images the caller asked for stay
// as they are; only fields that cannot survive a random draw are touched.
//
// Whatever is removed or clamped is reported in x-nebula-filtered rather than
// disappearing silently, because a caller whose `n` quietly became 1 deserves
// to know.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

const (
	// minOutputTokens is the floor the Responses wire enforces. The chat wire
	// accepts less, so the floor is the common denominator.
	minOutputTokens  = 16
	maxStopSequences = 4
	maxMetadataKeys  = 16
	maxLogitBias     = 300
	maxToolCalls     = 128
	maxUserName      = 256
	// maxTemperature is Claude's ceiling. gpt-* allows 2, but a random draw can
	// hand the same body to a Claude channel, where 1.5 is a 400.
	maxTemperature = 1.0
)

// chatKeepFields is the whole surface a request may use. Everything else is
// dropped: vendor extras (extra_body, thinking, enable_thinking, cache_control)
// are not portable across a random pool and several gateways reject unknown
// fields outright.
var chatKeepFields = map[string]bool{
	"model": true, "messages": true, "stream": true, "stream_options": true,
	"max_tokens": true, "max_completion_tokens": true,
	"temperature": true, "top_p": true, "n": true, "stop": true,
	"presence_penalty": true, "frequency_penalty": true,
	"logit_bias": true, "logprobs": true, "top_logprobs": true, "seed": true,
	"response_format": true, "tools": true, "tool_choice": true,
	"parallel_tool_calls": true, "user": true, "metadata": true,
	"reasoning_effort": true,
}

// filterChatRequest normalises one chat completion body. It returns the body to
// send upstream and the names of the fields it removed or clamped, sorted and
// deduplicated.
//
// A body that is not a JSON object is returned untouched: ServeChat rejects it
// earlier with a clearer message than "messages is missing" would be.
func filterChatRequest(body []byte) ([]byte, []string) {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(body, &in); err != nil || in == nil {
		return body, nil
	}
	dropped := make([]string, 0, 4)
	out := make(map[string]any, len(in))

	if raw, ok := in["model"]; ok {
		if s, ok := asString(raw); ok && strings.TrimSpace(s) != "" {
			out["model"] = strings.TrimSpace(s)
		} else {
			dropped = append(dropped, "model")
		}
	}

	if raw, ok := in["messages"]; ok {
		msgs, notes := filterMessages(raw)
		out["messages"] = msgs
		dropped = append(dropped, notes...)
	}

	if raw, ok := in["stream"]; ok {
		if b, ok := asBool(raw); ok {
			out["stream"] = b
		} else {
			dropped = append(dropped, "stream")
		}
	}
	streaming, _ := out["stream"].(bool)
	if raw, ok := in["stream_options"]; ok {
		if opts, ok := filterStreamOptions(raw); ok && streaming {
			out["stream_options"] = opts
		} else {
			// include_usage on a non-streaming request is a 400 on most of
			// these gateways.
			dropped = append(dropped, "stream_options")
		}
	}

	// Both budget spellings: keep one, clamped, never both. Gateways disagree
	// on which one wins and several reject the pair outright.
	if raw, ok := in["max_completion_tokens"]; ok {
		if v, ok := asInt(raw); ok {
			out["max_completion_tokens"] = clampOutputTokens(v)
			if v < minOutputTokens {
				dropped = append(dropped, "max_completion_tokens")
			}
			if rawMax, hasMax := in["max_tokens"]; hasMax {
				_ = rawMax
				dropped = append(dropped, "max_tokens")
			}
		} else {
			dropped = append(dropped, "max_completion_tokens")
		}
	} else if raw, ok := in["max_tokens"]; ok {
		if v, ok := asInt(raw); ok {
			out["max_tokens"] = clampOutputTokens(v)
			if v < minOutputTokens {
				dropped = append(dropped, "max_tokens")
			}
		} else {
			dropped = append(dropped, "max_tokens")
		}
	}

	if raw, ok := in["temperature"]; ok {
		if v, ok := asFloat(raw); ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
			clamped := clampFloat(v, 0, maxTemperature)
			out["temperature"] = clamped
			if clamped != v {
				dropped = append(dropped, "temperature")
			}
		} else {
			dropped = append(dropped, "temperature")
		}
	}
	if raw, ok := in["top_p"]; ok {
		if v, ok := asFloat(raw); ok && !math.IsNaN(v) && v > 0 {
			clamped := clampFloat(v, 0, 1)
			out["top_p"] = clamped
			if clamped != v {
				dropped = append(dropped, "top_p")
			}
		} else {
			dropped = append(dropped, "top_p")
		}
	}
	for _, key := range []string{"presence_penalty", "frequency_penalty"} {
		raw, ok := in[key]
		if !ok {
			continue
		}
		if v, ok := asFloat(raw); ok && !math.IsNaN(v) {
			clamped := clampFloat(v, -2, 2)
			out[key] = clamped
			if clamped != v {
				dropped = append(dropped, key)
			}
		} else {
			dropped = append(dropped, key)
		}
	}

	// A pool member that serves one choice serves it exactly once: n > 1 is
	// rejected by nearly every free gateway, and the caller asked for a random
	// model anyway.
	if raw, ok := in["n"]; ok {
		if v, ok := asInt(raw); ok {
			out["n"] = 1
			if v > 1 {
				dropped = append(dropped, "n")
			}
		} else {
			dropped = append(dropped, "n")
		}
	}

	if raw, ok := in["stop"]; ok {
		if seqs, ok, truncated := filterStop(raw); ok {
			out["stop"] = seqs
			if truncated {
				dropped = append(dropped, "stop")
			}
		} else {
			dropped = append(dropped, "stop")
		}
	}
	if raw, ok := in["seed"]; ok {
		if v, ok := asInt(raw); ok {
			out["seed"] = v
		} else {
			dropped = append(dropped, "seed")
		}
	}
	if raw, ok := in["logit_bias"]; ok {
		if bias, ok := filterLogitBias(raw); ok {
			out["logit_bias"] = bias
		} else {
			dropped = append(dropped, "logit_bias")
		}
	}

	logprobs := false
	if raw, ok := in["logprobs"]; ok {
		if b, ok := asBool(raw); ok && b {
			out["logprobs"] = true
			logprobs = true
		} else {
			// logprobs: false is the default and some gateways still 400 on it.
			dropped = append(dropped, "logprobs")
		}
	}
	if raw, ok := in["top_logprobs"]; ok {
		if v, ok := asInt(raw); ok && logprobs && v > 0 {
			if v > 20 {
				v = 20
			}
			out["top_logprobs"] = v
		} else {
			dropped = append(dropped, "top_logprobs")
		}
	}

	if raw, ok := in["response_format"]; ok {
		if format, ok := filterResponseFormat(raw); ok {
			out["response_format"] = format
		} else {
			dropped = append(dropped, "response_format")
		}
	}

	tools := make([]any, 0)
	if raw, ok := in["tools"]; ok {
		var notes []string
		tools, notes = filterTools(raw)
		dropped = append(dropped, notes...)
		if len(tools) > 0 {
			out["tools"] = tools
		} else {
			dropped = append(dropped, "tools")
		}
	}
	if raw, ok := in["tool_choice"]; ok {
		if len(tools) == 0 {
			dropped = append(dropped, "tool_choice")
		} else if choice, ok := filterToolChoice(raw, tools); ok {
			out["tool_choice"] = choice
		} else {
			dropped = append(dropped, "tool_choice")
		}
	}
	if raw, ok := in["parallel_tool_calls"]; ok {
		if b, ok := asBool(raw); ok && len(tools) > 0 {
			out["parallel_tool_calls"] = b
		} else {
			dropped = append(dropped, "parallel_tool_calls")
		}
	}

	if raw, ok := in["user"]; ok {
		if s, ok := asString(raw); ok {
			s = strings.TrimSpace(s)
			if s != "" {
				if len(s) > maxUserName {
					s = s[:maxUserName]
				}
				out["user"] = s
			} else {
				dropped = append(dropped, "user")
			}
		} else {
			dropped = append(dropped, "user")
		}
	}
	if raw, ok := in["metadata"]; ok {
		if meta, ok, truncated := filterMetadata(raw); ok {
			out["metadata"] = meta
			if truncated {
				dropped = append(dropped, "metadata")
			}
		} else {
			dropped = append(dropped, "metadata")
		}
	}
	if raw, ok := in["reasoning_effort"]; ok {
		s, _ := asString(raw)
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "minimal", "low", "medium", "high":
			out["reasoning_effort"] = strings.ToLower(strings.TrimSpace(s))
		default:
			dropped = append(dropped, "reasoning_effort")
		}
	}

	for key := range in {
		if !chatKeepFields[key] {
			dropped = append(dropped, key)
		}
	}

	raw, err := json.Marshal(out)
	if err != nil {
		// Marshalling a map of values we just decoded cannot fail; if it ever
		// does, sending the original body is strictly better than sending
		// nothing.
		return body, nil
	}
	return raw, dedupeStrings(dropped)
}

// ---- messages ----

func filterMessages(raw json.RawMessage) ([]any, []string) {
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return []any{}, nil
	}
	out := make([]any, 0, len(list))
	dropped := make([]string, 0)
	for i, item := range list {
		msg, ok := filterMessage(item)
		if !ok {
			dropped = append(dropped, fmt.Sprintf("messages[%d]", i))
			continue
		}
		out = append(out, msg)
	}
	return out, dropped
}

func filterMessage(raw json.RawMessage) (map[string]any, bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, false
	}
	roleStr, _ := asString(m["role"])
	role := normalizeRole(roleStr)
	if role == "" {
		return nil, false
	}
	msg := map[string]any{"role": role}
	if name, ok := asString(m["name"]); ok {
		name = strings.TrimSpace(name)
		if name != "" && len(name) <= 64 && role != "tool" {
			msg["name"] = name
		}
	}

	calls, hasCalls := filterToolCalls(m["tool_calls"])
	if hasCalls {
		msg["tool_calls"] = calls
	}

	if role == "tool" {
		id, _ := asString(m["tool_call_id"])
		id = strings.TrimSpace(id)
		if id == "" {
			// A tool result nobody can match is not a message the upstream can
			// use; dropping it keeps the rest of the conversation valid.
			return nil, false
		}
		msg["tool_call_id"] = id
		text, _ := flattenContent(m["content"])
		msg["content"] = text
		return msg, true
	}

	content, ok := filterContent(m["content"])
	if !ok {
		if !hasCalls {
			return nil, false
		}
	} else {
		msg["content"] = content
	}
	return msg, true
}

func normalizeRole(r string) string {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case "system", "developer":
		// developer is valid on the current OpenAI wire and rejected by most
		// compatible gateways; system carries the same meaning.
		return "system"
	case "user", "human":
		return "user"
	case "assistant", "ai", "model", "bot":
		return "assistant"
	case "tool", "function":
		return "tool"
	default:
		return ""
	}
}

// filterContent accepts the two shapes chat allows — a string or an array of
// parts — and reports false when there is nothing left worth sending.
func filterContent(raw json.RawMessage) (any, bool) {
	if isEmptyJSON(raw) {
		return nil, false
	}
	if s, ok := asString(raw); ok {
		return s, true
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, false
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		part, ok := filterContentPart(p)
		if !ok {
			continue
		}
		out = append(out, part)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func filterContentPart(raw json.RawMessage) (any, bool) {
	var p map[string]json.RawMessage
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, false
	}
	typ, _ := asString(p["type"])
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "text", "input_text", "output_text":
		txt, ok := asString(p["text"])
		if !ok {
			return nil, false
		}
		// Normalised to the chat spelling: input_text/output_text are responses
		// wire types that chat gateways reject.
		return map[string]any{"type": "text", "text": txt}, true
	case "image_url", "input_image":
		url, detail := imageRef(p)
		if url == "" {
			return nil, false
		}
		ref := map[string]any{"url": url}
		if detail != "" {
			ref["detail"] = detail
		}
		return map[string]any{"type": "image_url", "image_url": ref}, true
	default:
		// audio, file, refusal and vendor parts: no portable chat equivalent.
		return nil, false
	}
}

// imageRef reads the url out of both shapes seen in the wild: a bare string,
// {"url": …}, and the responses wire's input_image.
func imageRef(p map[string]json.RawMessage) (string, string) {
	detail := normalizeDetail(p["detail"])
	raw, ok := p["image_url"]
	if !ok {
		return "", detail
	}
	if s, ok := asString(raw); ok {
		return strings.TrimSpace(s), detail
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return "", detail
	}
	if detail == "" {
		detail = normalizeDetail(obj["detail"])
	}
	url, _ := asString(obj["url"])
	return strings.TrimSpace(url), detail
}

func normalizeDetail(raw json.RawMessage) string {
	d, _ := asString(raw)
	switch d = strings.ToLower(strings.TrimSpace(d)); d {
	case "auto", "low", "high":
		return d
	}
	return ""
}

func filterToolCalls(raw json.RawMessage) ([]any, bool) {
	if isEmptyJSON(raw) {
		return nil, false
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, false
	}
	out := make([]any, 0, len(list))
	for i, item := range list {
		var call map[string]json.RawMessage
		if json.Unmarshal(item, &call) != nil {
			continue
		}
		if typ, _ := asString(call["type"]); typ != "" && strings.ToLower(strings.TrimSpace(typ)) != "function" {
			continue
		}
		var fn map[string]json.RawMessage
		if json.Unmarshal(call["function"], &fn) != nil {
			continue
		}
		name, _ := asString(fn["name"])
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		id, _ := asString(call["id"])
		if strings.TrimSpace(id) == "" {
			id = fmt.Sprintf("call_%d", i)
		}
		args, ok := flattenContent(fn["arguments"])
		if !ok {
			args = ""
		}
		out = append(out, map[string]any{
			"id":   id,
			"type": "function",
			"function": map[string]any{
				"name":      name,
				"arguments": args,
			},
		})
	}
	if len(out) == 0 {
		return nil, false
	}
	if len(out) > maxToolCalls {
		out = out[:maxToolCalls]
	}
	return out, true
}

// ---- tools ----

func filterTools(raw json.RawMessage) ([]any, []string) {
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil, nil
	}
	out := make([]any, 0, len(list))
	dropped := make([]string, 0)
	for _, item := range list {
		var tool map[string]json.RawMessage
		if json.Unmarshal(item, &tool) != nil {
			dropped = append(dropped, "tools[]")
			continue
		}
		typ, _ := asString(tool["type"])
		if strings.ToLower(strings.TrimSpace(typ)) != "function" {
			// Hosted tools (web_search, file_search, code_interpreter) are not
			// portable across a random pool.
			dropped = append(dropped, "tools[]")
			continue
		}
		var fn map[string]json.RawMessage
		if json.Unmarshal(tool["function"], &fn) != nil {
			dropped = append(dropped, "tools[]")
			continue
		}
		name, _ := asString(fn["name"])
		name = strings.TrimSpace(name)
		if name == "" {
			dropped = append(dropped, "tools[]")
			continue
		}
		def := map[string]any{"name": name}
		if d, ok := asString(fn["description"]); ok && d != "" {
			def["description"] = d
		}
		if params, ok := fn["parameters"]; ok && !isEmptyJSON(params) {
			var obj map[string]any
			if json.Unmarshal(params, &obj) == nil {
				def["parameters"] = obj
			} else {
				dropped = append(dropped, "tools[].parameters")
			}
		}
		if strict, ok := asBool(fn["strict"]); ok {
			def["strict"] = strict
		}
		out = append(out, map[string]any{"type": "function", "function": def})
	}
	if len(out) == 0 {
		return nil, dropped
	}
	return out, dropped
}

func filterToolChoice(raw json.RawMessage, tools []any) (any, bool) {
	if isEmptyJSON(raw) {
		return nil, false
	}
	if s, ok := asString(raw); ok {
		switch s = strings.ToLower(strings.TrimSpace(s)); s {
		case "none", "auto", "required":
			return s, true
		default:
			return nil, false
		}
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil, false
	}
	if typ, _ := asString(obj["type"]); strings.ToLower(strings.TrimSpace(typ)) != "function" {
		return nil, false
	}
	var fn map[string]json.RawMessage
	if json.Unmarshal(obj["function"], &fn) != nil {
		return nil, false
	}
	name, _ := asString(fn["name"])
	name = strings.TrimSpace(name)
	if name == "" || !toolNamed(tools, name) {
		// Naming a tool that was just filtered out is the same 400 the filter is
		// here to prevent.
		return nil, false
	}
	return map[string]any{"type": "function", "function": map[string]any{"name": name}}, true
}

func toolNamed(tools []any, name string) bool {
	for _, t := range tools {
		m, _ := t.(map[string]any)
		fn, _ := m["function"].(map[string]any)
		if s, _ := fn["name"].(string); s == name {
			return true
		}
	}
	return false
}

func filterResponseFormat(raw json.RawMessage) (any, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil, false
	}
	typ, _ := asString(obj["type"])
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "text":
		return map[string]any{"type": "text"}, true
	case "json_object":
		return map[string]any{"type": "json_object"}, true
	case "json_schema":
		var js map[string]json.RawMessage
		if json.Unmarshal(obj["json_schema"], &js) != nil {
			return nil, false
		}
		schema, ok := js["schema"]
		if !ok || isEmptyJSON(schema) {
			return nil, false
		}
		var schemaObj map[string]any
		if json.Unmarshal(schema, &schemaObj) != nil {
			return nil, false
		}
		name, _ := asString(js["name"])
		name = strings.TrimSpace(name)
		if name == "" {
			name = "response"
		}
		format := map[string]any{"type": "json_schema", "name": name, "schema": schemaObj}
		if strict, ok := asBool(js["strict"]); ok {
			format["strict"] = strict
		}
		return format, true
	default:
		return nil, false
	}
}

// ---- scalars ----

func filterStreamOptions(raw json.RawMessage) (map[string]any, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil, false
	}
	out := map[string]any{}
	if b, ok := asBool(obj["include_usage"]); ok {
		out["include_usage"] = b
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func filterStop(raw json.RawMessage) ([]string, bool, bool) {
	if isEmptyJSON(raw) {
		return nil, false, false
	}
	if one, ok := asString(raw); ok {
		if strings.TrimSpace(one) == "" {
			return nil, false, false
		}
		return []string{one}, true, false
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil, false, false
	}
	out := make([]string, 0, len(list))
	truncated := false
	for _, item := range list {
		s, ok := asString(item)
		if !ok || strings.TrimSpace(s) == "" {
			continue
		}
		if len(out) == maxStopSequences {
			// OpenAI caps stop at four sequences and a fifth is a 400, so the
			// extras are cut — and reported, not dropped quietly.
			truncated = true
			break
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, false, false
	}
	return out, true, truncated
}

func filterLogitBias(raw json.RawMessage) (map[string]float64, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil, false
	}
	out := make(map[string]float64, len(m))
	for k, v := range m {
		f, ok := asFloat(v)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
			continue
		}
		out[k] = clampFloat(f, -100, 100)
		if len(out) >= maxLogitBias {
			break
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func filterMetadata(raw json.RawMessage) (map[string]string, bool, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil, false, false
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if s, ok := asString(v); ok {
			out[k] = s
		}
	}
	if len(out) == 0 {
		return nil, false, false
	}
	if len(out) > maxMetadataKeys {
		keys := make([]string, 0, len(out))
		for k := range out {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		trimmed := make(map[string]string, maxMetadataKeys)
		for _, k := range keys[:maxMetadataKeys] {
			trimmed[k] = out[k]
		}
		return trimmed, true, true
	}
	return out, true, false
}

// flattenContent turns a content value into text: a string as-is, an array of
// text parts joined, and anything else (an object where a JSON string belongs)
// into its compact serialisation so no information is lost.
func flattenContent(raw json.RawMessage) (string, bool) {
	if isEmptyJSON(raw) {
		return "", false
	}
	if s, ok := asString(raw); ok {
		return s, true
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			var part map[string]json.RawMessage
			if json.Unmarshal(p, &part) != nil {
				continue
			}
			if t, ok := asString(part["text"]); ok {
				b.WriteString(t)
			}
		}
		return b.String(), true
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return "", false
	}
	return buf.String(), true
}

func isEmptyJSON(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	switch strings.TrimSpace(string(raw)) {
	case "", "null":
		return true
	default:
		return false
	}
}

func asString(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func asBool(raw json.RawMessage) (bool, bool) {
	var b bool
	if len(raw) == 0 || json.Unmarshal(raw, &b) != nil {
		return false, false
	}
	return b, true
}

func asFloat(raw json.RawMessage) (float64, bool) {
	var f float64
	if len(raw) == 0 || json.Unmarshal(raw, &f) != nil {
		return 0, false
	}
	return f, true
}

func asInt(raw json.RawMessage) (int, bool) {
	f, ok := asFloat(raw)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, false
	}
	// A value outside int range would overflow on conversion; the callers all
	// clamp anyway, so reporting "not an int" is the honest answer.
	if f > math.MaxInt32 || f < math.MinInt32 {
		return 0, false
	}
	return int(f), true
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	sort.Strings(in)
	out := in[:0]
	prev := ""
	for i, s := range in {
		if i > 0 && s == prev {
			continue
		}
		out = append(out, s)
		prev = s
	}
	return out
}
