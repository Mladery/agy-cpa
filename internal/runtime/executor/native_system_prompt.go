package executor

import "strings"

// nativeSystemJoin concatenates a captured native provider preamble with the
// client's own system prompt. It is the joining semantics of the Antigravity
// cloaking path (see antigravity_executor_cloak.go): trailing whitespace of the
// native capture is trimmed, the client prompt is trimmed, and the two are
// separated by exactly one blank line. An absent client prompt leaves the native
// preamble untouched, so the provider gate that fingerprints the native identity
// block always sees it first.
//
// Antigravity and Freebuff both need this: upstream fingerprints requests whose
// leading system text is not the official preamble, so the native text must come
// first, verbatim, with the client's instructions appended after it.
func nativeSystemJoin(preamble, clientSystem string) string {
	head := strings.TrimRight(preamble, "\r\n \t")
	tail := strings.TrimSpace(clientSystem)
	if tail == "" {
		return head
	}
	if head == "" {
		return tail
	}
	return head + "\n\n" + tail
}
