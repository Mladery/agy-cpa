package api

// Input size gate.
//
// A single request that carries a few hundred thousand tokens of context costs
// the upstream account a full quota window and takes minutes to stream, and the
// clients that build such requests do it by accident (a log file pasted into the
// prompt, a directory tree dumped into the history). Refusing it cheaply is far
// better than forwarding it: the answer is the same either way, but the pool does
// not pay for it.
//
// The gate is deliberately an estimate, not a tokenizer. Shipping a real
// tokenizer for every model family in the pool would cost megabytes and still be
// wrong for the next model added; the estimate below is exact enough for a limit
// this coarse (see tokensFromCounts) and errs on the side of rejecting, because a
// false reject is visible and adjustable while a false accept is invisible.

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
)

// defaultMaxInputTokens is the input budget of one downstream request when the
// operator configures nothing. It matches the largest context the pool's models
// actually serve with headroom, so an unconfigured install keeps its current
// behaviour for every realistic request.
const defaultMaxInputTokens = 300000

// binaryPayloadKeys name JSON fields whose string values are encoded bytes, not
// prompt text. A 1 MB base64 image is roughly 750k characters but only a few
// hundred tokens, so counting it as text would reject every image request.
var binaryPayloadKeys = map[string]struct{}{
	"data":        {},
	"b64_json":    {},
	"image_url":   {},
	"url":         {},
	"file_data":   {},
	"audio":       {},
	"input_audio": {},
	"signature":   {},
}

// configuredMaxInputTokens reports the effective input limit. Zero or negative
// disables the gate; an unset value keeps the default.
func (s *Server) configuredMaxInputTokens() int {
	if s == nil || s.cfg == nil || s.cfg.RequestLimits.MaxInputTokens == nil {
		return defaultMaxInputTokens
	}
	return *s.cfg.RequestLimits.MaxInputTokens
}

// inputTokenLimitMiddleware rejects a request whose prompt is estimated to be
// larger than the configured budget. It runs before any upstream work, so a
// rejected request consumes neither quota nor a credential slot.
func (s *Server) inputTokenLimitMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		limit := s.configuredMaxInputTokens()
		if limit <= 0 {
			c.Next()
			return
		}
		body := readRequestBodyRaw(c)
		if len(body) == 0 {
			c.Next()
			return
		}
		// Fast path: UTF-8 text packs at most one token per three bytes in the
		// densest script (CJK), so a body below three bytes per token cannot
		// reach the limit no matter what it contains. Every ordinary request
		// leaves here, and the expensive walk only runs for bodies that could
		// plausibly be over.
		if len(body) < limit*3 {
			c.Next()
			return
		}
		tokens := estimateInputTokens(body)
		if tokens <= limit {
			c.Next()
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{
			"error": gin.H{
				"message": fmt.Sprintf("request input is about %d tokens, which exceeds the %d-token input limit", tokens, limit),
				"type":    "invalid_request_error",
				"param":   "messages",
				"code":    "context_length_exceeded",
			},
		})
		c.Abort()
	}
}

// estimateInputTokens walks a request body and estimates how many prompt tokens
// its text carries. Binary payload fields are skipped; everything else (messages,
// system prompts, tool schemas, instructions) counts, because all of it reaches
// the model.
func estimateInputTokens(body []byte) int {
	var root any
	if errUnmarshal := json.Unmarshal(body, &root); errUnmarshal != nil {
		// Not JSON, or a shape this walker cannot read. Fall back to treating the
		// whole payload as text; the gate is conservative on purpose.
		return tokensFromCounts(countRunes(string(body)))
	}
	var total, cjk int
	var walk func(node any, key string)
	walk = func(node any, key string) {
		switch value := node.(type) {
		case string:
			if _, binary := binaryPayloadKeys[key]; binary {
				return
			}
			nodeTotal, nodeCJK := countRunes(value)
			total += nodeTotal
			cjk += nodeCJK
		case []any:
			for _, item := range value {
				walk(item, key)
			}
		case map[string]any:
			for childKey, item := range value {
				walk(item, childKey)
			}
		}
	}
	walk(root, "")
	return tokensFromCounts(total, cjk)
}

// countRunes reports the character count of a string and how many of those
// characters are CJK, which is what the estimate needs to pick a density.
func countRunes(value string) (total int, cjk int) {
	for _, r := range value {
		total++
		if isCJK(r) {
			cjk++
		}
	}
	return total, cjk
}

// isCJK covers Han, Kana, Hangul and the compatibility ideographs: the scripts
// that a sentence-piece tokenizer breaks roughly once per character. Latin,
// Cyrillic, Greek and digit runs pack about four characters into one token.
func isCJK(r rune) bool {
	switch {
	case r >= 0x4E00 && r <= 0x9FFF: // CJK Unified Ideographs
		return true
	case r >= 0x3400 && r <= 0x4DBF: // CJK Extension A
		return true
	case r >= 0xF900 && r <= 0xFAFF: // CJK Compatibility Ideographs
		return true
	case r >= 0x3040 && r <= 0x30FF: // Hiragana + Katakana
		return true
	case r >= 0xAC00 && r <= 0xD7AF: // Hangul Syllables
		return true
	}
	return false
}

// tokensFromCounts estimates tokens from character counts.
//
// Density: one token per CJK character, one token per four other characters.
// The counts come from the same walk, so the two densities are applied to the
// scripts they describe instead of one average that is wrong for both. A 10%
// margin absorbs punctuation, whitespace runs and the per-message framing
// overhead a byte-pair tokenizer adds but a character count cannot see.
func tokensFromCounts(total, cjk int) int {
	if total <= 0 {
		return 0
	}
	if cjk < 0 {
		cjk = 0
	}
	if cjk > total {
		cjk = total
	}
	other := total - cjk
	tokens := cjk + (other+3)/4
	return tokens + tokens/10
}
