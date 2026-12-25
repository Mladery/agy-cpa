package auth

import (
	"encoding/json"
	"os"
	"strings"
)

// Is403DisableNote reports whether a credential's stored note records an
// upstream 403 auto-disable (e.g. "403 PERMISSION_DENIED TOS_VIOLATION: ..."
// for Antigravity, or "403 banned: ..." for a Freebuff ban). Such a note means
// the credential was permanently disabled by the executor; the note is
// authoritative even if the separate "disabled" flag was reset.
func Is403DisableNote(note string) bool {
	n := strings.TrimSpace(note)
	if n == "" || !strings.HasPrefix(n, "403") {
		return false
	}
	upper := strings.ToUpper(n)
	return strings.Contains(upper, "PERMISSION_DENIED") ||
		strings.Contains(upper, "TOS_VIOLATION") ||
		strings.Contains(upper, "UNSUPPORTED_LOCATION") ||
		strings.Contains(upper, "VALIDATION_REQUIRED") ||
		strings.Contains(upper, "BANNED")
}

// PreserveStored403Disable re-applies an on-disk 403 auto-disable onto an auth
// that is about to be persisted, unless the incoming auth already carries its
// own note. This prevents a stale token-refresh persist (which cloned the auth
// before the 403 was observed) from clobbering the disable: the refresh flow
// writes auth.Metadata["disabled"] = auth.Disabled from the pre-403 clone, which
// would otherwise revert the file to disabled=false and lose the reason, leaving
// the credential looking active in the portal while it keeps 403-ing upstream.
func PreserveStored403Disable(path string, auth *Auth) {
	if auth == nil || path == "" {
		return
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		return
	}
	var existing map[string]any
	if errUnmarshal := json.Unmarshal(raw, &existing); errUnmarshal != nil {
		return
	}
	note, _ := existing["note"].(string)
	if !Is403DisableNote(note) {
		return
	}
	// The 403 note is the source of truth for an auto-disable: it is only ever
	// written by the executor when upstream returned 403, and it survives even
	// if a stale persist has already reverted the separate "disabled" flag.
	// Re-apply it onto any auth being persisted through the store so a token
	// refresh that cloned the auth before the 403 cannot revert the file to
	// disabled=false. Deliberate management re-enables never pass through
	// store.Save (they write the auth file directly), so this cannot fight an
	// admin action.
	auth.Disabled = true
	auth.Status = StatusDisabled
	if auth.Metadata == nil {
		auth.Metadata = map[string]any{}
	}
	auth.Metadata["disabled"] = true
	auth.Metadata["note"] = note
}

// preserveStored403Disable re-applies an on-disk 403 auto-disable onto an auth
// that is about to be written back to its file. The credential path comes from
// the auth attributes; without one there is no file to consult.
//
// This is the missing half of the 403 auto-disable: the executor writes the
// disable straight to the auth file, while the manager keeps a clone created
// before the 403. That clone shares the metadata map (so the note survives) but
// holds its own Disabled value, so the next token-refresh persist wrote
// disabled=false back over the file and the dead credential returned to
// rotation — producing a permanent 403 storm across the whole pool.
func preserveStored403Disable(auth *Auth) {
	if auth == nil || len(auth.Attributes) == 0 {
		return
	}
	PreserveStored403Disable(strings.TrimSpace(auth.Attributes[AttributePath]), auth)
}
