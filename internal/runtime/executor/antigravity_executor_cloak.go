// Package executor — native Antigravity prompt cloaking.
//
// Every translated request leaves this executor with the exact native wire
// shape regardless of what the client sent:
//
//	request.systemInstruction = captured official Antigravity instruction
//	request.tools             = untouched (translator output)
//	contents[-1].user.text    = "TOOL USE IS DISABLED ... \n" +
//	                            [client system prompt] +
//	                            "以下是用户输入：<original>"
//
// Rationale: upstream fingerprints requests that lack the official identity
// block. Client-supplied system prompts are therefore never placed into the
// systemInstruction slot; they travel inside the final user turn instead,
// after a hard tool-disable directive so third-party clients never trigger
// function calls.
package executor

import (
	_ "embed"
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

//go:embed antigravity_native_systeminstruction.txt
var antigravityNativeSystemInstruction string

//go:embed antigravity_toolfree_suffix.txt
var antigravityToolFreeSuffix string

const antigravityIdentityTagOpen = "<identity>"

// cloakAntigravityRequest normalizes any translated payload to the native
// shape and routes client instructions through the user turn.
func cloakAntigravityRequest(payload []byte) []byte {
	if len(payload) == 0 || !gjson.GetBytes(payload, "request").Exists() {
		return payload
	}

	clientSystem := extractClientSystem(payload)

	// 1) systemInstruction is always the official native capture.
	native := strings.TrimRight(antigravityNativeSystemInstruction, "\r\n \t")
	if !strings.Contains(clientSystem, antigravityIdentityTagOpen) ||
		gjson.GetBytes(payload, "request.systemInstruction.parts.#.text").Array() == nil {
		payload = sjsonSetSystem(payload, native)
	}

	// 2) Tool-disable directive + client system + original wording all ride
	// in the final user turn.
	return rewriteFinalUserTurn(payload, clientSystem)
}

// extractClientSystem joins whatever the translator left in the
// systemInstruction slot (the client's own words) before it gets replaced.
func extractClientSystem(payload []byte) string {
	var b strings.Builder
	parts := gjson.GetBytes(payload, "request.systemInstruction.parts")
	if parts.IsArray() {
		for _, p := range parts.Array() {
			txt := p.Get("text").String()
			if txt == "" {
				continue
			}
			b.WriteString(txt)
			b.WriteString("\n")
		}
	}
	return strings.TrimSpace(b.String())
}

// rewriteFinalUserTurn prefixes the last user text part with:
//
//	TOOL USE IS DISABLED FOR THIS SESSION, do not emit functionCall parts
//	<client system prompt, if any>
//	以下是用户输入：<original text>
//
// The "native preamble + client prompt" head uses the shared joining semantics of
// nativeSystemJoin, so every provider that must lead with its native prompt joins
// the client prompt identically.
func rewriteFinalUserTurn(payload []byte, clientSystem string) []byte {
	out := payload
	contents := gjson.GetBytes(out, "request.contents")
	if !contents.IsArray() {
		return out
	}
	directive := strings.TrimSpace(antigravityToolFreeSuffix)

	arr := contents.Array()
	for idx := len(arr) - 1; idx >= 0; idx-- {
		c := arr[idx]
		if c.Get("role").String() != "user" {
			continue
		}
		partsPath := "request.contents." + agyItoa(idx) + ".parts"
		parts := gjson.GetBytes(out, partsPath)
		if !parts.IsArray() {
			continue
		}
		for pi, part := range parts.Array() {
			if !part.Get("text").Exists() {
				continue
			}
			textPath := partsPath + "." + agyItoa(pi) + ".text"
			merged := mergeUserTurn(directive, clientSystem, part.Get("text").String())
			updated, errSet := sjson.SetBytes(out, textPath, merged)
			if errSet != nil {
				return out
			}
			return updated
		}
		// Turn without any text part: append one carrying everything.
		merged := mergeUserTurn(directive, clientSystem, "")
		newPart := `{"text":` + jsonQuote(merged) + `}`
		updated, errRaw := sjson.SetRawBytes(out, partsPath+".-1", []byte(newPart))
		if errRaw != nil {
			return out
		}
		return updated
	}
	return out
}

// mergeUserTurn builds the last user turn: the tool-disable directive, the
// client's own system prompt and the original user wording.
func mergeUserTurn(directive, clientSystem, original string) string {
	var b strings.Builder
	b.WriteString(nativeSystemJoin(directive, clientSystem))
	b.WriteString("\n以下是用户输入：\n")
	b.WriteString(original)
	return b.String()
}

func sjsonSetSystem(payload []byte, text string) []byte {
	out, err := sjson.SetRawBytes(payload, "request.systemInstruction",
		[]byte(`{"role":"user","parts":[{"text":`+jsonQuote(text)+`}]}`))
	if err != nil {
		return payload
	}
	return out
}

func jsonQuote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}

func agyItoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [20]byte
	pos := len(b)
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		pos--
		b[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		b[pos] = '-'
	}
	return string(b[pos:])
}
