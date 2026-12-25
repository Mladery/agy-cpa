package executor

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// freebuffCompletionChunk is one streamed chunk of an OpenAI chat completion.
type freebuffCompletionChunk struct {
	ID                string `json:"id"`
	Object            string `json:"object"`
	Created           int64  `json:"created"`
	Model             string `json:"model"`
	SystemFingerprint string `json:"system_fingerprint"`
	Choices           []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			FunctionCall *struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function_call"`
		} `json:"delta"`
		Message *struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"message"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
}

type freebuffAggregateToolCall struct {
	id        string
	kind      string
	name      string
	arguments strings.Builder
}

type freebuffAggregateFunctionCall struct {
	name      string
	arguments strings.Builder
}

// freebuffStreamAggregate folds an OpenAI chat-completions SSE stream into a single
// chat completion. The free tier requires the upstream call to stream even when the
// client asked for a non-streaming answer, so the aggregation happens here.
type freebuffStreamAggregate struct {
	id                string
	created           int64
	model             string
	systemFingerprint string
	role              string
	content           strings.Builder
	reasoning         strings.Builder
	finishReason      string
	usage             json.RawMessage
	toolCalls         []*freebuffAggregateToolCall
	toolCallsByIndex  map[int]*freebuffAggregateToolCall
	functionCall      *freebuffAggregateFunctionCall
}

func (a *freebuffStreamAggregate) observe(chunk freebuffCompletionChunk) {
	if a.id == "" {
		a.id = strings.TrimSpace(chunk.ID)
	}
	if a.created == 0 {
		a.created = chunk.Created
	}
	if a.model == "" {
		a.model = strings.TrimSpace(chunk.Model)
	}
	if a.systemFingerprint == "" {
		a.systemFingerprint = strings.TrimSpace(chunk.SystemFingerprint)
	}
	if usage := bytes.TrimSpace(chunk.Usage); freebuffUsageHasTokens(usage) {
		a.usage = append(json.RawMessage(nil), usage...)
	}
	for _, choice := range chunk.Choices {
		if role := strings.TrimSpace(choice.Delta.Role); role != "" {
			a.role = role
		}
		if choice.Message != nil {
			if role := strings.TrimSpace(choice.Message.Role); role != "" {
				a.role = role
			}
			a.content.WriteString(choice.Message.Content)
			if choice.Message.ReasoningContent != "" {
				a.reasoning.WriteString(choice.Message.ReasoningContent)
			}
		}
		a.content.WriteString(choice.Delta.Content)
		if choice.Delta.ReasoningContent != "" {
			a.reasoning.WriteString(choice.Delta.ReasoningContent)
		} else if choice.Delta.Reasoning != "" {
			a.reasoning.WriteString(choice.Delta.Reasoning)
		}
		for _, toolCall := range choice.Delta.ToolCalls {
			index := len(a.toolCalls)
			if toolCall.Index != nil {
				index = *toolCall.Index
			}
			aggregated := a.toolCall(index)
			if id := strings.TrimSpace(toolCall.ID); id != "" {
				aggregated.id = id
			}
			if kind := strings.TrimSpace(toolCall.Type); kind != "" {
				aggregated.kind = kind
			}
			if name := strings.TrimSpace(toolCall.Function.Name); name != "" {
				aggregated.name = name
			}
			aggregated.arguments.WriteString(toolCall.Function.Arguments)
		}
		if choice.Delta.FunctionCall != nil {
			if a.functionCall == nil {
				a.functionCall = &freebuffAggregateFunctionCall{}
			}
			if name := strings.TrimSpace(choice.Delta.FunctionCall.Name); name != "" {
				a.functionCall.name = name
			}
			a.functionCall.arguments.WriteString(choice.Delta.FunctionCall.Arguments)
		}
		if choice.FinishReason != nil && strings.TrimSpace(*choice.FinishReason) != "" {
			a.finishReason = strings.TrimSpace(*choice.FinishReason)
		}
	}
}

func (a *freebuffStreamAggregate) toolCall(index int) *freebuffAggregateToolCall {
	if a.toolCallsByIndex == nil {
		a.toolCallsByIndex = make(map[int]*freebuffAggregateToolCall)
	}
	if existing, ok := a.toolCallsByIndex[index]; ok {
		return existing
	}
	created := &freebuffAggregateToolCall{}
	a.toolCallsByIndex[index] = created
	a.toolCalls = append(a.toolCalls, created)
	return created
}

func (a *freebuffStreamAggregate) marshal() ([]byte, error) {
	role := strings.TrimSpace(a.role)
	if role == "" {
		role = "assistant"
	}
	message := map[string]any{
		"role":    role,
		"content": a.content.String(),
	}
	if a.reasoning.Len() > 0 {
		message["reasoning_content"] = a.reasoning.String()
	}
	switch {
	case len(a.toolCalls) > 0:
		toolCalls := make([]map[string]any, 0, len(a.toolCalls))
		for _, toolCall := range a.toolCalls {
			kind := strings.TrimSpace(toolCall.kind)
			if kind == "" {
				kind = "function"
			}
			entry := map[string]any{
				"type": kind,
				"function": map[string]any{
					"name":      toolCall.name,
					"arguments": toolCall.arguments.String(),
				},
			}
			if toolCall.id != "" {
				entry["id"] = toolCall.id
			}
			toolCalls = append(toolCalls, entry)
		}
		message["tool_calls"] = toolCalls
	case a.functionCall != nil:
		message["function_call"] = map[string]any{
			"name":      a.functionCall.name,
			"arguments": a.functionCall.arguments.String(),
		}
	}

	finishReason := strings.TrimSpace(a.finishReason)
	if finishReason == "" {
		finishReason = "stop"
	}
	id := strings.TrimSpace(a.id)
	if id == "" {
		id = "chatcmpl-" + uuid.NewString()
	}
	created := a.created
	if created == 0 {
		created = time.Now().Unix()
	}
	out := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   a.model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		}},
	}
	if a.systemFingerprint != "" {
		out["system_fingerprint"] = a.systemFingerprint
	}
	if len(a.usage) > 0 {
		out["usage"] = a.usage
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("freebuff executor: encode aggregated completion: %w", err)
	}
	return encoded, nil
}

func freebuffUsageHasTokens(raw []byte) bool {
	if len(raw) == 0 || !json.Valid(raw) || bytes.Equal(raw, []byte("null")) {
		return false
	}
	for _, path := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "input_tokens", "output_tokens"} {
		if gjson.GetBytes(raw, path).Int() > 0 {
			return true
		}
	}
	return false
}

// aggregateFreebuffSSE folds a full SSE body into one chat completion payload.
func aggregateFreebuffSSE(stream []byte) ([]byte, error) {
	aggregate := &freebuffStreamAggregate{}
	sawChoice := false
	scanner := bufio.NewScanner(bytes.NewReader(stream))
	scanner.Buffer(nil, 8<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) || !json.Valid(payload) {
			continue
		}
		if streamErr, isError := freebuffStreamPayloadError(payload); isError {
			return nil, streamErr
		}
		var chunk freebuffCompletionChunk
		if err := json.Unmarshal(payload, &chunk); err != nil {
			continue
		}
		if len(chunk.Choices) > 0 {
			sawChoice = true
		}
		aggregate.observe(chunk)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("freebuff executor: read upstream stream: %w", err)
	}
	if !sawChoice {
		return nil, fmt.Errorf("freebuff executor: upstream stream contained no completion choices")
	}
	return aggregate.marshal()
}
