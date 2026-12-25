package executor

// Gemini app (gemini.google.com) wire protocol.
//
// This channel differs from the Generative Language API in three ways:
//   - Authentication is a browser cookie plus the page token `SNlM0e` (the `at`
//     form field). There is no API key and no BotGuard proof, so a signed-in
//     browser can replay the request through the websocket relay.
//   - The request is form-urlencoded `at` + `f.req`; the response is Google's
//     length-prefixed frame stream, where the length counts UTF-16 code units.
//   - The model is selected by the `x-goog-ext-525001261-jspb` header, whose two
//     trailing slots must carry this request's UUID and a thinking flag, and the
//     same UUID has to appear in slot 59 of the body. A mismatch is dropped
//     silently by the upstream.
//
// The model catalog is account-level, not global: the app's picker is populated
// by a batchexecute RPC that returns different entries per subscription tier.
// Models advertised by this channel therefore always come from a live read of the
// account behind the credential, never from a hardcoded list.

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	gemAppPageURL   = "https://gemini.google.com/app"
	gemAppStreamURL = "https://gemini.google.com/_/BardChatUi/data/assistant.lamda.BardFrontendService/StreamGenerate"
	gemAppBatchURL  = "https://gemini.google.com/_/BardChatUi/data/batchexecute"
	gemAppOrigin    = "https://gemini.google.com"
	gemAppStatusRPC = "otAQ7b"
	// gemAppModelPrefix is the channel namespace; gemAppSlugPrefix is what the
	// public model name looks like, e.g. robin-gemini-3.8-flash.
	gemAppModelPrefix = "robin-"
	gemAppSlugPrefix  = gemAppModelPrefix + "gemini-"

	// gemAppModelHeader selects the model; gemAppTraceHeader carries the request UUID.
	gemAppModelHeader = "x-goog-ext-525001261-jspb"
	gemAppTraceHeader = "x-goog-ext-525005358-jspb"

	gemAppUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36"

	// Attributes on the runtime auth where the executor connector publishes the
	// page tokens it reads from its own browser session.
	gemAppAttrAT  = "gemapp_at"
	gemAppAttrBL  = "gemapp_bl"
	gemAppAttrSID = "gemapp_fsid"
)

// IsGemAppModel reports whether name belongs to the Gemini App channel.
//
// It is exported because the channel decides billing as well as routing: these
// models run on the caller's own browser session, so the quota they spend is
// Google's, not the site's. Callers outside this package (the daily-quota
// counter in internal/api) must reach the same verdict with the same rule, and
// a second copy of the prefix over there is exactly how the two would drift.
func IsGemAppModel(name string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(name)), gemAppModelPrefix)
}

// gemAppModel is one entry of the account-level model picker.
//
// id is Google's internal hex identifier, not an API model name; changing one
// character yields a different model. capacity and number feed the model slot in
// the body (index 79), and field decides whether the tier occupies one slot (12)
// or two (13).
type gemAppModel struct {
	id       string
	number   int
	capacity int
	field    int
	name     string
	display  string
	category string
}

// gemAppBuiltinModels are the two identifiers verified against a live account.
// They only serve as a fallback when the catalog RPC fails, so that a temporary
// upstream hiccup does not take the whole channel down with it.
var gemAppBuiltinModels = []gemAppModel{
	{id: "9d8ca3786ebdfbea", number: 3, capacity: 1, field: 12, name: "robin-gemini-pro", display: "Pro", category: "Pro"},
	{id: "fbb127bbb056c959", number: 1, capacity: 1, field: 12, name: "robin-gemini-flash", display: "Flash", category: "Flash"},
}

// gemAppModelNames lists the fallback identifiers advertised by this channel.
func gemAppModelNames() []string {
	out := make([]string, 0, len(gemAppBuiltinModels))
	for _, model := range gemAppBuiltinModels {
		out = append(out, model.name)
	}
	return out
}

// mergeGemAppModels unions the live catalog with the builtin entries, live first.
//
// The live catalog is the account's own model picker and it silently drops
// entries upstream renamed or temporarily hid. Letting it replace the builtin
// list therefore retires long-standing model names: a client that stored
// "robin-gemini-flash" gets "unknown provider for model robin-gemini-flash"
// even though the account can still select that tier. Unioning keeps every
// builtin name addressable while the live read decides which entries to add.
func mergeGemAppModels(live, builtin []gemAppModel) []gemAppModel {
	out := make([]gemAppModel, 0, len(live)+len(builtin))
	seen := make(map[string]struct{}, len(live)+len(builtin))
	for _, model := range live {
		key := strings.ToLower(strings.TrimSpace(model.name))
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, model)
	}
	for _, model := range builtin {
		key := strings.ToLower(strings.TrimSpace(model.name))
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, model)
	}
	return out
}

// gemAppModelFingerprint returns a stable summary of a model list, used to
// detect that a catalog read changed the advertised set.
func gemAppModelFingerprint(models []gemAppModel) string {
	if len(models) == 0 {
		return ""
	}
	names := make([]string, 0, len(models))
	for _, model := range models {
		name := strings.ToLower(strings.TrimSpace(model.name))
		if name == "" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// gemAppModelSlug normalizes a display name into a model identifier fragment.
func gemAppModelSlug(value string) string {
	slug := strings.ToLower(strings.TrimSpace(value))
	slug = strings.NewReplacer(" ", "-", "_", "-", "/", "-", "\t", "-").Replace(slug)
	for strings.Contains(slug, "--") {
		slug = strings.ReplaceAll(slug, "--", "-")
	}
	return strings.Trim(slug, "-")
}

var gemAppVersionRe = regexp.MustCompile(`(\d+)\.(\d+)?`)

// gemAppVersionSlug drops the dot in version fragments so 3.8-flash also answers
// to 3-8-flash.
func gemAppVersionSlug(slot string) string {
	normalized := gemAppVersionRe.ReplaceAllString(slot, "$1-$2")
	normalized = strings.Trim(strings.ReplaceAll(strings.ReplaceAll(normalized, "--", "-"), "-$", ""), "-")
	if normalized == slot {
		return ""
	}
	return normalized
}

// gemAppAliases builds every accepted spelling for one model.
//
// The canonical name is robin-gemini-<display slug>; the aliases cover the
// prefixed and bare forms, the category name, the dot-normalized variant, and the
// internal identifier, so a client can use whichever form it stored.
func gemAppAliases(model gemAppModel) []string {
	displaySlot := gemAppModelSlug(model.display)
	categorySlot := gemAppModelSlug(model.category)
	bare := strings.TrimPrefix(model.name, gemAppModelPrefix)
	aliases := []string{model.name}
	if bare != model.name {
		aliases = append(aliases, bare, strings.TrimPrefix(bare, "gemini-"))
	}
	for _, slot := range []string{displaySlot, categorySlot} {
		if slot == "" {
			continue
		}
		aliases = append(aliases,
			gemAppSlugPrefix+slot,
			"gemini-"+slot,
			gemAppModelPrefix+slot,
			slot,
		)
		if versioned := gemAppVersionSlug(slot); versioned != "" {
			aliases = append(aliases,
				gemAppSlugPrefix+versioned,
				"gemini-"+versioned,
				gemAppModelPrefix+versioned,
				versioned,
			)
		}
	}
	if model.id != "" {
		aliases = append(aliases, model.id)
	}
	return aliases
}

func gemAppModelMatches(model gemAppModel, key string) bool {
	for _, alias := range gemAppAliases(model) {
		if alias != "" && alias == key {
			return true
		}
	}
	return false
}

// matchGemAppModel matches exactly first, then by alias. Order is fixed so a short
// name like "pro" cannot pull in a different tier.
func matchGemAppModel(models []gemAppModel, requested string) (gemAppModel, bool) {
	key := strings.ToLower(strings.TrimSpace(requested))
	key = strings.NewReplacer(" ", "-", "_", "-").Replace(key)
	for _, model := range models {
		if model.name == key {
			return model, true
		}
	}
	for _, model := range models {
		if gemAppModelMatches(model, key) {
			return model, true
		}
	}
	return gemAppModel{}, false
}

// gemAppCapacity mirrors the reference implementation's compute_capacity. Tier
// flags decide both the capacity value and whether it occupies one slot or two.
// Guessing wrong does not fail loudly: the upstream silently downgrades the
// account, so the flags have to be read.
func gemAppCapacity(tierFlags, capabilityFlags []any) (int, int) {
	has := func(values []any, want float64) bool {
		for _, value := range values {
			if number, ok := value.(float64); ok && number == want {
				return true
			}
		}
		return false
	}
	switch {
	case has(tierFlags, 21):
		return 1, 13
	case has(tierFlags, 22):
		return 2, 13
	case has(capabilityFlags, 115):
		return 4, 12
	case has(tierFlags, 16), has(capabilityFlags, 106):
		return 3, 12
	case has(tierFlags, 8), has(capabilityFlags, 19):
		return 2, 12
	default:
		return 1, 12
	}
}

// parseGemAppUserStatus decodes the otAQ7b part body into a model list.
func parseGemAppUserStatus(payload []json.RawMessage) ([]gemAppModel, error) {
	var modelsRaw []json.RawMessage
	if !gemAppNestedOK(payload, &modelsRaw, 15) {
		return nil, fmt.Errorf("gemapp: model catalog is not in slot 15 (upstream changed?)")
	}
	var tierFlags, capabilityFlags []any
	_ = json.Unmarshal(gemAppSlot(payload, 16), &tierFlags)
	_ = json.Unmarshal(gemAppSlot(payload, 17), &capabilityFlags)
	capacity, field := gemAppCapacity(tierFlags, capabilityFlags)

	models := make([]gemAppModel, 0, len(modelsRaw))
	for _, raw := range modelsRaw {
		var fields []json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			continue
		}
		id := gemAppNestedString(fields, 0)
		if id == "" {
			continue
		}
		category := gemAppNestedString(fields, 1)
		if category == "" {
			category = gemAppNestedString(fields, 10)
		}
		display := gemAppNestedString(fields, 11)
		if display == "" {
			display = gemAppNestedString(fields, 19)
		}
		if display == "" {
			display = category
		}
		number := gemAppNestedInt(fields, 17)
		if number == 0 {
			number = gemAppNestedInt(fields, 9)
		}
		if number == 0 {
			number = 1
		}
		slug := gemAppModelSlug(display)
		if slug == "" {
			slug = gemAppModelSlug(category)
		}
		if slug == "" {
			slug = id
		}
		models = append(models, gemAppModel{
			id: id, number: number, capacity: capacity, field: field,
			name: gemAppSlugPrefix + slug, display: display, category: category,
		})
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("gemapp: model catalog is empty")
	}
	sort.SliceStable(models, func(i, j int) bool { return models[i].number < models[j].number })
	return models, nil
}

// gemAppFindRPCResult extracts one rpcid's part body from a batchexecute frame
// stream.
func gemAppFindRPCResult(raw []byte, rpcID string) ([]json.RawMessage, error) {
	parser := newGemAppFrameParser()
	var found []json.RawMessage
	collect := func(payload []byte) error {
		var parts []json.RawMessage
		if json.Unmarshal(payload, &parts) != nil {
			return nil
		}
		for _, part := range parts {
			var fields []json.RawMessage
			if json.Unmarshal(part, &fields) != nil || len(fields) < 3 {
				continue
			}
			if gemAppNestedString(fields, 1) != rpcID {
				continue
			}
			var payloadJSON string
			if json.Unmarshal(fields[2], &payloadJSON) != nil || payloadJSON == "" {
				continue
			}
			var decoded []json.RawMessage
			if json.Unmarshal([]byte(payloadJSON), &decoded) != nil {
				continue
			}
			found = decoded
		}
		return nil
	}
	parser.emitRaw = collect
	if err := parser.feedRaw(raw); err != nil {
		return nil, err
	}
	if found == nil {
		return nil, fmt.Errorf("gemapp: no %s result in the response (signed out or downgraded to guest?)", rpcID)
	}
	return found, nil
}

func gemAppSlot(raw []json.RawMessage, index int) []byte {
	if index < 0 || index >= len(raw) {
		return []byte("null")
	}
	return raw[index]
}

func gemAppNestedOK(raw []json.RawMessage, target *[]json.RawMessage, index int) bool {
	if index < 0 || index >= len(raw) {
		return false
	}
	return json.Unmarshal(raw[index], target) == nil
}

// ---------------------------------------------------------------- request building

// gemAppBuildInner assembles the 81-slot request body array.
//
// Slot layout comes from the reference implementation, not from guessing:
// 0=message, 1=language, 59=request UUID, 79=model ordinal, 80=thinking flag;
// the remaining populated slots are fixed scaffolding.
func gemAppBuildInner(prompt string, model gemAppModel, sessionUUID string, extended bool) []any {
	inner := make([]any, 81)
	inner[0] = []any{prompt, 0, nil, nil, nil, nil, 0}
	inner[1] = []any{"en"}
	inner[2] = []any{"", "", "", nil, nil, nil, nil, nil, nil, ""}
	inner[6] = []any{1}
	inner[7] = 1
	inner[10] = 1
	inner[11] = 0
	inner[17] = []any{[]any{0}}
	inner[18] = 0
	inner[27] = 1
	inner[30] = []any{4}
	inner[41] = []any{1}
	inner[53] = 0
	inner[59] = sessionUUID
	inner[61] = []any{}
	inner[68] = 1
	inner[79] = model.number
	if extended {
		inner[80] = 2
	} else {
		inner[80] = 1
	}
	return inner
}

// gemAppModelHeaderValue builds the model selector header.
//
// The leading slots are fixed; the tail is the thinking flag and this request's
// UUID. Dropping the tail makes the upstream answer with metadata-only frames.
func gemAppModelHeaderValue(model gemAppModel, sessionUUID string, extended bool) string {
	think := 1
	if extended {
		think = 2
	}
	capacity := strconv.Itoa(model.capacity)
	if model.field == 13 {
		capacity = "null," + capacity
	}
	return fmt.Sprintf(
		`[1,null,null,null,"%s",null,null,0,[4,5,6,8],null,null,%s,null,null,%d,%d,"%s"]`,
		model.id, capacity, model.number, think, sessionUUID)
}

// gemAppExtended maps the reasoning effort onto the app's on/off thinking switch.
// The app exposes no low/medium/high tiers.
func gemAppExtended(effort string) bool {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low", "minimal", "none", "off":
		return false
	default:
		return true
	}
}

// ---------------------------------------------------------------- response parsing

// gemAppDelta is one incremental slice of the answer.
type gemAppDelta struct {
	Text      string
	Reasoning string
}

// gemAppState tracks what has already been emitted so deltas stay incremental.
type gemAppState struct {
	text      string
	reasoning string
	done      bool
}

// gemAppFrameParser splits the upstream body into frames across arbitrary chunk
// boundaries.
//
// Frame lengths count UTF-16 code units: a BMP character is one unit and an
// astral character (emoji, some CJK extensions) is two. Counting bytes instead
// misaligns every following frame, which surfaces as a length digit read out of
// the middle of a JSON string.
type gemAppFrameParser struct {
	buf        []byte
	prefixDone bool
	state      gemAppState
	// emitRaw, when set, receives decoded frames directly (catalog reads) and
	// suppresses content parsing.
	emitRaw   func([]byte) error
	emitDelta func(gemAppDelta) error
}

func newGemAppFrameParser() *gemAppFrameParser {
	return &gemAppFrameParser{}
}

// Feed appends a chunk and drains every complete frame found in the buffer.
func (p *gemAppFrameParser) Feed(chunk []byte, emit func(gemAppDelta) error) error {
	p.emitRaw = nil
	p.emitDelta = emit
	return p.feedRaw(chunk)
}

// feedRaw appends a chunk and drains frames, routing them to emitRaw when set.
func (p *gemAppFrameParser) feedRaw(chunk []byte) error {
	if len(chunk) > 0 {
		p.buf = append(p.buf, chunk...)
	}
	// The XSSI guard is consumed from the buffer rather than remembered as a
	// flag: a flag would skip it again on the next call while the bytes were
	// still there, and the guard would then be parsed as a length marker.
	if !p.prefixDone {
		const guard = ")]}'"
		switch {
		case len(p.buf) < len(guard) && strings.HasPrefix(guard, string(p.buf)):
			return nil
		case len(p.buf) >= len(guard) && string(p.buf[:len(guard)]) == guard:
			p.buf = p.buf[len(guard):]
			p.prefixDone = true
		default:
			p.prefixDone = true
		}
	}
	for {
		payload, consumed, ok := nextGemAppFrame(p.buf)
		if !ok {
			return nil
		}
		p.buf = p.buf[consumed:]
		if len(payload) == 0 {
			continue
		}
		if p.emitRaw != nil {
			if err := p.emitRaw(payload); err != nil {
				return err
			}
			continue
		}
		if err := gemAppConsumeFrame(payload, &p.state, p.emitDelta); err != nil {
			return err
		}
	}
}

// nextGemAppFrame returns one frame payload and how many bytes it consumed.
func nextGemAppFrame(buf []byte) ([]byte, int, bool) {
	offset := 0
	for offset < len(buf) && isFrameSpace(buf[offset]) {
		offset++
	}
	digitStart := offset
	length := 0
	for offset < len(buf) && buf[offset] >= '0' && buf[offset] <= '9' {
		length = length*10 + int(buf[offset]-'0')
		offset++
	}
	if offset == digitStart {
		return nil, 0, false
	}
	if offset >= len(buf) {
		// The digit run may continue in the next chunk; wait for it.
		return nil, 0, false
	}
	// The length counts from the character right after the digits, which is
	// normally the newline. Both head and tail carry whitespace, trimmed after
	// extraction.
	end, ok := scanFrameUnits(buf, offset, length)
	if !ok {
		return nil, 0, false
	}
	return bytes.TrimSpace(buf[offset:end]), end, true
}

func isFrameSpace(value byte) bool {
	return value == '\n' || value == '\r' || value == ' ' || value == '\t'
}

// scanFrameUnits walks runes from start until length UTF-16 code units are
// covered, returning the byte offset just past the frame.
func scanFrameUnits(buf []byte, start, length int) (int, bool) {
	units := 0
	offset := start
	for units < length {
		if offset >= len(buf) {
			return 0, false
		}
		if !utf8.FullRune(buf[offset:]) {
			return 0, false
		}
		value, size := utf8.DecodeRune(buf[offset:])
		offset += size
		if value > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return offset, true
}

// gemAppConsumeFrame extracts incremental text from one decoded frame.
func gemAppConsumeFrame(payload []byte, state *gemAppState, emit func(gemAppDelta) error) error {
	var parts []json.RawMessage
	if err := json.Unmarshal(payload, &parts); err != nil {
		return nil // control or heartbeat frame, not an array
	}
	for _, raw := range parts {
		var fields []json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || len(fields) < 3 {
			continue
		}
		var rpc string
		if json.Unmarshal(fields[0], &rpc) != nil || rpc != "wrb.fr" {
			continue
		}
		if code := gemAppNestedInt(fields, 5, 2, 0, 1, 0); code != 0 {
			return gemAppProtocolError(code)
		}
		var bodyRaw string
		if json.Unmarshal(fields[2], &bodyRaw) != nil || bodyRaw == "" {
			continue
		}
		var body []json.RawMessage
		if json.Unmarshal([]byte(bodyRaw), &body) != nil {
			continue
		}
		candidatesRaw, ok := gemAppNested(body, 4)
		if !ok {
			continue
		}
		var candidates []json.RawMessage
		if json.Unmarshal(candidatesRaw, &candidates) != nil || len(candidates) == 0 {
			continue
		}
		for _, candidate := range candidates {
			var candidateFields []json.RawMessage
			if json.Unmarshal(candidate, &candidateFields) != nil {
				continue
			}
			text := gemAppNestedString(candidateFields, 1, 0)
			thoughts := gemAppNestedString(candidateFields, 37, 0, 0)
			if gemAppNestedInt(candidateFields, 8, 0) == 2 {
				state.done = true
			}
			deltaText := gemAppDeltaOf(state.text, text)
			state.text = gemAppLonger(state.text, text)
			deltaThought := gemAppDeltaOf(state.reasoning, thoughts)
			state.reasoning = gemAppLonger(state.reasoning, thoughts)
			if deltaText == "" && deltaThought == "" {
				continue
			}
			if emit != nil {
				if err := emit(gemAppDelta{Text: deltaText, Reasoning: deltaThought}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// gemAppLonger keeps the longer variant: the upstream occasionally rewinds to a
// shorter intermediate snapshot, and remembering the short one would resend text.
func gemAppLonger(previous, current string) string {
	if len(current) >= len(previous) {
		return current
	}
	return previous
}

// gemAppDeltaOf computes the newly appended text using the longest common prefix.
func gemAppDeltaOf(previous, current string) string {
	if current == "" || current == previous {
		return ""
	}
	if strings.HasPrefix(current, previous) {
		return current[len(previous):]
	}
	index := 0
	for index < len(previous) && index < len(current) && previous[index] == current[index] {
		index++
	}
	if index >= len(current) {
		return ""
	}
	return current[index:]
}

// gemAppProtocolError translates upstream error codes into readable failures.
func gemAppProtocolError(code int) error {
	switch code {
	case 1013:
		return errors.New("gemapp: upstream temporary error 1013, retry later")
	case 1037:
		return errors.New("gemapp: app-side quota exhausted (1037)")
	case 1050:
		return errors.New("gemapp: the app requires a single model per conversation (1050)")
	case 1052:
		return errors.New("gemapp: model selector header rejected (1052), the model may be retired")
	case 1060:
		return errors.New("gemapp: this egress IP is temporarily blocked by the app (1060)")
	}
	return fmt.Errorf("gemapp: upstream returned unknown error code %d", code)
}

func gemAppNestedInt(raw []json.RawMessage, path ...int) int {
	value, ok := gemAppNested(raw, path...)
	if !ok {
		return 0
	}
	var out int
	if json.Unmarshal(value, &out) != nil {
		return 0
	}
	return out
}

func gemAppNestedString(raw []json.RawMessage, path ...int) string {
	value, ok := gemAppNested(raw, path...)
	if !ok {
		return ""
	}
	var out string
	if json.Unmarshal(value, &out) != nil {
		return ""
	}
	return out
}

func gemAppNested(raw []json.RawMessage, path ...int) (json.RawMessage, bool) {
	current := raw
	for index, slot := range path {
		if slot < 0 || slot >= len(current) {
			return nil, false
		}
		value := current[slot]
		if index == len(path)-1 {
			return value, true
		}
		var next []json.RawMessage
		if json.Unmarshal(value, &next) != nil {
			return nil, false
		}
		current = next
	}
	return nil, false
}

// newGemAppUUID returns the per-request identifier. The upstream only requires it
// to be self-consistent, but crypto/rand keeps it out of fingerprintable
// territory.
func newGemAppUUID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return strings.ToUpper(fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]))
}
