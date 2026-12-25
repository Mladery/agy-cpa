// Package session derives stable conversation identities from protocol request roots.
package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

const (
	identityVersion = "cpa-session-root-v1"
	identityPrefix  = "ctx:v1:"
	// CallerAffinityPrefix marks a caller-scoped affinity key, distinguishably from the
	// derived identity prefix, in the routing key and in affinity log lines.
	CallerAffinityPrefix = "caller:v1:"
	// affinityScopeCaller is the "caller" value of routing.session-affinity-identity-scope.
	affinityScopeCaller  = "caller"
	instructionRuneLimit = 50
)

var legacyClaudeSessionPattern = regexp.MustCompile(`_session_([a-f0-9-]+)$`)

type canonicalRoot struct {
	Version      string          `json:"version"`
	Format       string          `json:"format"`
	CallerScope  string          `json:"caller_scope"`
	Instructions []string        `json:"instructions,omitempty"`
	User         []canonicalPart `json:"user,omitempty"`
	Resource     string          `json:"resource,omitempty"`
}

type canonicalPart struct {
	Kind  string `json:"kind"`
	MIME  string `json:"mime,omitempty"`
	Value string `json:"value"`
}

// NormalizeExplicitID validates an explicit client-provided session identifier.
// It preserves opaque printable values while rejecting oversized or control-bearing IDs.
func NormalizeExplicitID(raw string) string {
	for _, r := range raw {
		if unicode.IsControl(r) {
			return ""
		}
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 256 {
		return ""
	}
	return raw
}

// ClaudeMetadataSessionID extracts the explicit Claude Code session from
// current JSON metadata or the legacy user_id suffix before bounding the
// surrounding metadata container.
func ClaudeMetadataSessionID(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	userID := strings.TrimSpace(gjson.GetBytes(payload, "metadata.user_id").String())
	if userID == "" {
		return ""
	}
	if strings.HasPrefix(userID, "{") {
		return NormalizeExplicitID(gjson.Get(userID, "session_id").String())
	}
	if matches := legacyClaudeSessionPattern.FindStringSubmatch(userID); len(matches) >= 2 {
		return NormalizeExplicitID(matches[1])
	}
	return ""
}

// CallerScope returns an irreversible namespace for a downstream caller credential.
func CallerScope(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("cli-proxy-api:caller-scope:v1\x00" + value))
	return hex.EncodeToString(sum[:])
}

// DerivedID returns a derived session identity stored in execution metadata.
func DerivedID(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	value, _ := metadata[cliproxyexecutor.DerivedSessionIDMetadataKey].(string)
	return strings.TrimSpace(value)
}

// CallerAffinityKey returns the caller-scoped session affinity key stored in execution
// metadata. It is empty when no caller scope was known, which makes the affinity selector
// fall back to the derived session identity.
func CallerAffinityKey(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	value, _ := metadata[cliproxyexecutor.AffinityScopeMetadataKey].(string)
	return strings.TrimSpace(value)
}

// CallerScopeAffinityKey hashes one caller scope into the affinity namespace used by
// SessionAffinitySelector when routing.session-affinity-identity-scope is "caller".
//
// The source format is deliberately absent from the hashed value: a caller's requests must
// keep sharing one credential when the client protocol changes (for example the same client
// switching between the OpenAI, Claude and Gemini endpoints). The identity version is
// included so a future identity scheme cannot silently reuse today's caller bindings.
// An empty caller scope yields an empty key, which callers treat as "not caller-scoped".
func CallerScopeAffinityKey(callerScope string) string {
	callerScope = strings.TrimSpace(callerScope)
	if callerScope == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(identityVersion + "\x00caller-affinity\x00" + callerScope))
	return CallerAffinityPrefix + hex.EncodeToString(sum[:])
}

// callerAffinityIdentity reports the affinity key of one metadata set for the given scope.
// Only the caller scope yields a key: every other scope (including an unrecognized value)
// resolves to an empty key, so those requests keep the derived session identity.
func callerAffinityIdentity(metadata map[string]any, scope string) string {
	if !sessionAffinityScopeCaller(scope) {
		return ""
	}
	return CallerScopeAffinityKey(metadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey))
}

// sessionAffinityScopeCaller reports whether scope selects the caller-scoped affinity key.
// The comparison is duplicated from the configuration package on purpose: this package must
// not depend on internal/config, and an unknown value must behave exactly like the default.
func sessionAffinityScopeCaller(scope string) bool {
	return strings.EqualFold(strings.TrimSpace(scope), affinityScopeCaller)
}

// firstCallerAffinityKey prefers the option metadata caller scope, then the request metadata.
func firstCallerAffinityKey(scope string, metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if key := callerAffinityIdentity(metadata, scope); key != "" {
			return key
		}
	}
	return ""
}

// Enrich derives a session identity once and places it in both request and option metadata.
func Enrich(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Request, cliproxyexecutor.Options) {
	return EnrichWithOptions(req, opts, DeriveOptions{})
}

// EnrichWithOptions is Enrich with explicit derivation options.
//
// It exists because Enrich is called from the api/service layer, which cannot reach
// the routing configuration that owns the stateless-prefix switch, and the flag must
// be threaded through as a value rather than kept in package-level mutable state so
// concurrent requests with different configurations cannot interfere.
func EnrichWithOptions(req cliproxyexecutor.Request, opts cliproxyexecutor.Options, deriveOpts DeriveOptions) (cliproxyexecutor.Request, cliproxyexecutor.Options) {
	payload := opts.OriginalRequest
	if len(payload) == 0 && len(req.Payload) > 0 {
		opts.OriginalRequest = bytes.Clone(req.Payload)
		payload = opts.OriginalRequest
	}
	if executionID := firstNormalizedMetadataID(cliproxyexecutor.ExecutionSessionMetadataKey, opts.Metadata, req.Metadata); executionID != "" {
		affinityKey := firstCallerAffinityKey(deriveOpts.AffinityScope, opts.Metadata, req.Metadata)
		req.Metadata = metadataWithAffinityScope(
			metadataWithValue(metadataWithoutKey(req.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey), cliproxyexecutor.ExecutionSessionMetadataKey, executionID),
			affinityKey)
		opts.Metadata = metadataWithAffinityScope(
			metadataWithValue(metadataWithoutKey(opts.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey), cliproxyexecutor.ExecutionSessionMetadataKey, executionID),
			affinityKey)
		return req, opts
	}
	affinityKey := firstCallerAffinityKey(deriveOpts.AffinityScope, opts.Metadata, req.Metadata)
	req.Metadata = metadataWithAffinityScope(metadataWithoutKey(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey), affinityKey)
	opts.Metadata = metadataWithAffinityScope(metadataWithoutKey(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey), affinityKey)
	if hasExplicitSession(opts.Headers, payload) {
		// An explicit client session is authoritative, so a stale derived identity and any
		// caller-scoped affinity key are dropped together.
		req.Metadata = metadataWithoutKey(metadataWithoutKey(req.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey), cliproxyexecutor.AffinityScopeMetadataKey)
		opts.Metadata = metadataWithoutKey(metadataWithoutKey(opts.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey), cliproxyexecutor.AffinityScopeMetadataKey)
		return req, opts
	}

	derivedID := firstNormalizedMetadataID(cliproxyexecutor.DerivedSessionIDMetadataKey, opts.Metadata, req.Metadata)
	req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey)
	opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey)
	if derivedID == "" {
		callerScope := metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
		if callerScope == "" {
			callerScope = metadataString(req.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
		}
		derivedID = DeriveIDWithOptions(opts.SourceFormat, payload, callerScope, deriveOpts)
	}
	if derivedID == "" {
		return req, opts
	}
	req.Metadata = metadataWithValue(req.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey, derivedID)
	opts.Metadata = metadataWithValue(opts.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey, derivedID)
	return req, opts
}

func hasExplicitSession(headers map[string][]string, payload []byte) bool {
	for _, header := range []string{"X-Claude-Code-Session-Id", "X-Session-ID", "Session-Id", "Session_id", "X-Session-Affinity", "X-Client-Request-Id"} {
		if NormalizeExplicitID(headerValue(headers, header)) != "" {
			return true
		}
	}
	if len(payload) == 0 {
		return false
	}
	// Parsing without copying matters here: this runs on every request and the
	// payload can be multiple megabytes.
	root := util.ParseGJSONBytesNoCopy(payload)
	for _, path := range []string{"session_id", "sessionId", "conversation_id", "prompt_cache_key"} {
		if NormalizeExplicitID(root.Get(path).String()) != "" {
			return true
		}
	}
	if ClaudeMetadataSessionID(payload) != "" {
		return true
	}
	userID := strings.TrimSpace(root.Get("metadata.user_id").String())
	if NormalizeExplicitID(userID) != "" {
		return true
	}
	conversation := root.Get("conversation")
	if NormalizeExplicitID(conversation.Get("id").String()) != "" {
		return true
	}
	return conversation.Type == gjson.String && NormalizeExplicitID(conversation.String()) != ""
}

func headerValue(headers map[string][]string, name string) string {
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if normalized := NormalizeExplicitID(value); normalized != "" {
				return normalized
			}
		}
	}
	return ""
}

// DeriveOptions controls optional derived-identity behaviour.
type DeriveOptions struct {
	// StatelessPrefix makes a stateless request bind on its stable instruction prefix
	// instead of on its per-request user text. A request is stateless when its payload
	// carries exactly one user turn and no model/assistant/tool turn in the source
	// format's conversation field (messages, contents, or input): such requests are
	// one-shot prompts that share an upstream prompt-cache prefix, so hashing the user
	// text would hand every one of them a different credential with a cold upstream cache.
	//
	// Only requests with a non-empty instruction prefix are affected. Without
	// instructions the user text is still hashed, otherwise every no-instruction
	// request of one caller would collapse onto a single credential. Requests with
	// conversation history are never affected: their first user message is a stable
	// root and keeps the per-request identity.
	StatelessPrefix bool

	// AffinityScope is the configured routing.session-affinity-identity-scope value.
	//
	// It only decides whether the caller-scoped affinity key is published in metadata:
	// with "caller" the key is written for a request that carries a caller scope, and
	// SessionAffinitySelector uses it instead of the derived session identity. Every
	// other value (including an empty or unrecognized one) publishes nothing, so the
	// selector keeps keying on the derived identity. The derived session identity itself
	// is never affected, because Antigravity reasoning replay and the provider
	// prompt_cache_key/session ids must stay per-conversation.
	AffinityScope string
}

// DeriveID builds a stable identity from leading instructions and the first complete user input.
// It is DeriveIDWithOptions with the legacy behaviour (no options), so existing callers
// and tests stay source compatible.
func DeriveID(format sdktranslator.Format, payload []byte, callerScope string) string {
	return DeriveIDWithOptions(format, payload, callerScope)
}

// DeriveIDWithOptions builds a session identity for the payload, applying the stateless-prefix
// rule when the caller enables it in opts. It accepts variadic options so zero options
// reproduce today's hash byte for byte.
func DeriveIDWithOptions(format sdktranslator.Format, payload []byte, callerScope string, opts ...DeriveOptions) string {
	if len(payload) == 0 {
		return ""
	}
	var body map[string]any
	if errUnmarshal := json.Unmarshal(payload, &body); errUnmarshal != nil {
		return ""
	}
	statelessPrefix := false
	for _, opt := range opts {
		if opt.StatelessPrefix {
			statelessPrefix = true
		}
	}

	root := canonicalRoot{
		Version:     identityVersion,
		Format:      format.String(),
		CallerScope: strings.TrimSpace(callerScope),
	}
	stateless := false
	if sourceFormatEqual(format, sdktranslator.FormatGemini) {
		root.Resource = stringField(body, "cachedContent", "cached_content")
	}

	switch {
	case sourceFormatEqual(format, sdktranslator.FormatGemini):
		root.Instructions, root.User, stateless = geminiRoot(body)
	case sourceFormatEqual(format, sdktranslator.FormatInteractions):
		root.Instructions, root.User, stateless = interactionsRoot(body)
	case sourceFormatEqual(format, sdktranslator.FormatOpenAIResponse), sourceFormatEqual(format, sdktranslator.FormatCodex):
		root.Instructions, root.User, stateless = responsesRoot(body)
	case sourceFormatEqual(format, sdktranslator.FormatClaude):
		root.Instructions, root.User = messagesRoot(body, true)
		stateless = statelessClaudeConversation(body)
	default:
		root.Instructions, root.User = messagesRoot(body, false)
		stateless = statelessConversation(body)
	}
	if len(root.User) == 0 {
		return ""
	}
	// A Gemini explicit cached-content resource is a prefix shared by unrelated prompts,
	// so such a request keeps the legacy per-request identity.
	if statelessPrefix && stateless && len(root.Instructions) > 0 && root.Resource == "" {
		// Deliberately drop the user text: for a stateless request it is per-request
		// content, while the instruction prefix is the stable upstream cache root.
		root.User = nil
	}
	return hashRoot(root)
}

// statelessConversation reports whether a messages-style conversation holds exactly
// one user turn and nothing else: no history, and exactly one user message.
func statelessConversation(body map[string]any) bool {
	messages, _ := body["messages"].([]any)
	userTurns := 0
	hasHistory := false
	for _, rawMessage := range messages {
		message, okMessage := rawMessage.(map[string]any)
		if !okMessage {
			continue
		}
		role := normalizedString(message["role"])
		switch role {
		case "user":
			userTurns++
		case "system", "developer":
			// Leading instructions are part of the stable prefix.
		default:
			// Unknown roles are treated as history, so the new behaviour never triggers
			// on a payload shape this code cannot classify.
			hasHistory = true
		}
	}
	return userTurns == 1 && !hasHistory
}

// statelessClaudeConversation reports whether a Claude messages conversation is a
// single live user turn. Unlike OpenAI, a user message carrying only tool_result parts
// is a continuation of an earlier assistant tool call, so it proves history.
func statelessClaudeConversation(body map[string]any) bool {
	messages, _ := body["messages"].([]any)
	userTurns := 0
	hasHistory := false
	pendingToolResults := false
	for _, rawMessage := range messages {
		message, okMessage := rawMessage.(map[string]any)
		if !okMessage {
			continue
		}
		switch normalizedString(message["role"]) {
		case "user":
			if isClaudeToolResultOnly(message["content"]) {
				pendingToolResults = true
				continue
			}
			if pendingToolResults {
				hasHistory = true
				continue
			}
			userTurns++
		case "system", "developer":
			// Top-level system instructions are part of the stable prefix.
		default:
			hasHistory = true
		}
	}
	return userTurns == 1 && !hasHistory
}

// isClaudeToolResultOnly reports whether every content part of a message is a tool result.
func isClaudeToolResultOnly(content any) bool {
	parts, okParts := content.([]any)
	if !okParts || len(parts) == 0 {
		return false
	}
	for _, rawPart := range parts {
		part, okPart := rawPart.(map[string]any)
		if !okPart || normalizedString(part["type"]) != "tool_result" {
			return false
		}
	}
	return true
}

func messagesRoot(body map[string]any, includeTopLevelSystem bool) ([]string, []canonicalPart) {
	instructions := make([]string, 0)
	if includeTopLevelSystem {
		if system, ok := body["system"]; ok {
			instructions = appendInstruction(instructions, system)
		}
	}
	messages, _ := body["messages"].([]any)
	for _, rawMessage := range messages {
		message, ok := rawMessage.(map[string]any)
		if !ok {
			continue
		}
		role := normalizedString(message["role"])
		switch role {
		case "system", "developer":
			instructions = appendInstruction(instructions, message["content"])
		case "user":
			return instructions, canonicalParts(message["content"])
		}
	}
	return instructions, nil
}

func responsesRoot(body map[string]any) ([]string, []canonicalPart, bool) {
	instructions := make([]string, 0)
	if value, ok := body["instructions"]; ok {
		instructions = appendInstruction(instructions, value)
	}
	input, ok := body["input"]
	if !ok {
		return instructions, nil, false
	}
	if inputString, okString := input.(string); okString {
		return instructions, canonicalParts(inputString), true
	}
	items, _ := input.([]any)
	userTurns := 0
	hasOtherTurn := false
	var user []canonicalPart
	for _, rawItem := range items {
		item, okItem := rawItem.(map[string]any)
		if !okItem {
			continue
		}
		role := normalizedString(item["role"])
		itemType := normalizedString(item["type"])
		switch {
		case role == "system" || role == "developer" || itemType == "system_instruction" || itemType == "developer_instruction":
			instructions = appendInstruction(instructions, item["content"])
		case role == "user" || itemType == "user_input" || itemType == "message":
			userTurns++
			if user == nil {
				user = canonicalParts(item["content"])
			}
		default:
			hasOtherTurn = true
		}
	}
	return instructions, user, userTurns == 1 && !hasOtherTurn
}

func geminiRoot(body map[string]any) ([]string, []canonicalPart, bool) {
	instructions := make([]string, 0)
	if value, ok := firstField(body, "systemInstruction", "system_instruction"); ok {
		instructions = appendInstruction(instructions, contentValue(value))
	}
	contents, _ := body["contents"].([]any)
	var user []canonicalPart
	userTurns := 0
	hasOtherTurn := false
	for _, rawContent := range contents {
		content, okContent := rawContent.(map[string]any)
		if !okContent {
			continue
		}
		if normalizedString(content["role"]) != "user" {
			// A model turn, a function/tool turn, or an unrecognized role all prove history.
			hasOtherTurn = true
			continue
		}
		userTurns++
		if user == nil {
			user = canonicalParts(contentValue(content))
		}
	}
	return instructions, user, userTurns == 1 && !hasOtherTurn
}

func interactionsRoot(body map[string]any) ([]string, []canonicalPart, bool) {
	instructions := make([]string, 0)
	if value, ok := firstField(body, "system_instruction", "systemInstruction"); ok {
		instructions = appendInstruction(instructions, contentValue(value))
	}
	input, ok := body["input"]
	if !ok {
		return instructions, nil, false
	}
	if inputString, okString := input.(string); okString {
		return instructions, canonicalParts(inputString), true
	}
	var user []canonicalPart
	userTurns := 0
	hasOtherTurn := false
	for _, entry := range flattenInteractionEntries(input) {
		if text, okString := entry.(string); okString {
			userTurns++
			if user == nil {
				user = canonicalParts(text)
			}
			continue
		}
		step, okStep := entry.(map[string]any)
		if !okStep {
			// An entry this code cannot classify must not switch on the new behaviour.
			hasOtherTurn = true
			continue
		}
		role := normalizedString(step["role"])
		stepType := normalizedString(step["type"])
		if role == "system" || role == "developer" || stepType == "system_instruction" || stepType == "developer_instruction" {
			instructions = appendInstruction(instructions, contentValue(step))
			continue
		}
		if role == "user" || stepType == "user_input" || ((stepType == "message" || stepType == "") && role == "") {
			userTurns++
			if user == nil {
				user = canonicalParts(contentValue(step))
			}
			continue
		}
		hasOtherTurn = true
	}
	return instructions, user, userTurns == 1 && !hasOtherTurn
}

func flattenInteractionEntries(value any) []any {
	entries := make([]any, 0)
	var appendValue func(any, string)
	appendValue = func(current any, inheritedRole string) {
		switch typed := current.(type) {
		case []any:
			for _, child := range typed {
				appendValue(child, inheritedRole)
			}
		case map[string]any:
			role := normalizedString(typed["role"])
			if role == "" {
				role = inheritedRole
			}
			if steps, ok := typed["steps"].([]any); ok {
				for _, child := range steps {
					appendValue(child, role)
				}
				return
			}
			if role != "" && normalizedString(typed["role"]) == "" {
				cloned := make(map[string]any, len(typed)+1)
				for key, child := range typed {
					cloned[key] = child
				}
				cloned["role"] = role
				typed = cloned
			}
			entries = append(entries, typed)
		default:
			entries = append(entries, typed)
		}
	}
	appendValue(value, "")
	return entries
}

func appendInstruction(instructions []string, value any) []string {
	parts := canonicalParts(value)
	var builder strings.Builder
	for _, part := range parts {
		if part.Kind != "text" || part.Value == "" {
			continue
		}
		if builder.Len() > 0 {
			builder.WriteByte('\n')
		}
		builder.WriteString(part.Value)
	}
	if builder.Len() == 0 {
		return instructions
	}
	return append(instructions, truncateRunes(builder.String(), instructionRuneLimit))
}

func canonicalParts(value any) []canonicalPart {
	parts := make([]canonicalPart, 0)
	appendCanonicalParts(&parts, value)
	return parts
}

func appendCanonicalParts(parts *[]canonicalPart, value any) {
	switch typed := value.(type) {
	case nil:
		return
	case string:
		if typed != "" {
			*parts = append(*parts, canonicalPart{Kind: "text", Value: typed})
		}
	case []any:
		for _, child := range typed {
			appendCanonicalParts(parts, child)
		}
	case map[string]any:
		if text, ok := typed["text"].(string); ok {
			appendCanonicalParts(parts, text)
			return
		}
		if nested, ok := typed["content"]; ok {
			appendCanonicalParts(parts, nested)
			return
		}
		if nested, ok := typed["parts"]; ok {
			appendCanonicalParts(parts, nested)
			return
		}
		if imageURL, ok := typed["image_url"]; ok {
			appendMediaPart(parts, "image", imageURL, "")
			return
		}
		if inlineData, ok := firstField(typed, "inlineData", "inline_data"); ok {
			appendMediaPart(parts, "inline_data", inlineData, "")
			return
		}
		if fileData, ok := firstField(typed, "fileData", "file_data"); ok {
			appendMediaPart(parts, "file", fileData, "")
			return
		}
		if source, ok := typed["source"]; ok {
			appendMediaPart(parts, normalizedString(typed["type"]), source, normalizedString(typed["media_type"]))
			return
		}
		normalized := normalizeJSONValue(typed)
		encoded, errMarshal := json.Marshal(normalized)
		if errMarshal == nil && len(encoded) > 0 {
			*parts = append(*parts, canonicalPart{Kind: "json", Value: string(encoded)})
		}
	default:
		encoded, errMarshal := json.Marshal(typed)
		if errMarshal == nil && len(encoded) > 0 {
			*parts = append(*parts, canonicalPart{Kind: "json", Value: string(encoded)})
		}
	}
}

func appendMediaPart(parts *[]canonicalPart, kind string, value any, fallbackMIME string) {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = "media"
	}
	switch typed := value.(type) {
	case string:
		if typed != "" {
			*parts = append(*parts, canonicalPart{Kind: kind, MIME: fallbackMIME, Value: typed})
		}
	case map[string]any:
		mime := stringField(typed, "mimeType", "mime_type", "media_type")
		if mime == "" {
			mime = fallbackMIME
		}
		mediaValue := stringField(typed, "url", "uri", "fileUri", "file_uri", "data")
		if mediaValue != "" {
			*parts = append(*parts, canonicalPart{Kind: kind, MIME: mime, Value: mediaValue})
		}
	default:
		appendCanonicalParts(parts, typed)
	}
}

func contentValue(value any) any {
	object, ok := value.(map[string]any)
	if !ok {
		return value
	}
	if content, exists := object["content"]; exists {
		return content
	}
	if parts, exists := object["parts"]; exists {
		return parts
	}
	if text, exists := object["text"]; exists {
		return text
	}
	return object
}

func normalizeJSONValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		normalized := make(map[string]any, len(typed))
		for key, child := range typed {
			if strings.EqualFold(strings.TrimSpace(key), "cache_control") {
				continue
			}
			normalized[key] = normalizeJSONValue(child)
		}
		return normalized
	case []any:
		normalized := make([]any, len(typed))
		for index, child := range typed {
			normalized[index] = normalizeJSONValue(child)
		}
		return normalized
	default:
		return value
	}
}

func hashRoot(root canonicalRoot) string {
	encoded, errMarshal := json.Marshal(root)
	if errMarshal != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return identityPrefix + hex.EncodeToString(sum[:])
}

func metadataWithValue(metadata map[string]any, key string, value any) map[string]any {
	cloned := make(map[string]any, len(metadata)+1)
	for existingKey, existingValue := range metadata {
		cloned[existingKey] = existingValue
	}
	cloned[key] = value
	return cloned
}

// metadataWithAffinityScope stores the caller-scoped affinity key. An empty key leaves only
// the key absent, so traffic without a downstream caller scope carries no affinity key and
// keeps its derived session identity.
func metadataWithAffinityScope(metadata map[string]any, affinityKey string) map[string]any {
	if affinityKey == "" {
		return metadataWithoutKey(metadata, cliproxyexecutor.AffinityScopeMetadataKey)
	}
	return metadataWithValue(metadata, cliproxyexecutor.AffinityScopeMetadataKey, affinityKey)
}

func metadataWithoutKey(metadata map[string]any, key string) map[string]any {
	if metadata == nil {
		return nil
	}
	if _, exists := metadata[key]; !exists {
		return metadata
	}
	cloned := make(map[string]any, len(metadata)-1)
	for existingKey, existingValue := range metadata {
		if existingKey != key {
			cloned[existingKey] = existingValue
		}
	}
	return cloned
}

func firstNormalizedMetadataID(key string, metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if metadata == nil {
			continue
		}
		raw, ok := metadata[key].(string)
		if !ok {
			continue
		}
		if normalized := NormalizeExplicitID(raw); normalized != "" {
			return normalized
		}
	}
	return ""
}

func firstMetadataString(key string, metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if value := metadataString(metadata, key); value != "" {
			return value
		}
	}
	return ""
}

func metadataString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, ok := metadata[key]
	if !ok || value == nil {
		return ""
	}
	if text, okText := value.(string); okText {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func firstField(object map[string]any, keys ...string) (any, bool) {
	for _, key := range keys {
		if value, ok := object[key]; ok {
			return value, true
		}
	}
	return nil, false
}

func stringField(object map[string]any, keys ...string) string {
	value, ok := firstField(object, keys...)
	if !ok {
		return ""
	}
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func normalizedString(value any) string {
	text, _ := value.(string)
	return strings.ToLower(strings.TrimSpace(text))
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

func sourceFormatEqual(left, right sdktranslator.Format) bool {
	return strings.EqualFold(strings.TrimSpace(left.String()), strings.TrimSpace(right.String()))
}
