package auth

import "strings"

// AttrOwnerKey is the Auth.Attributes key that records which API key owns a
// runtime browser connection.
//
// A gemapp-* credential is not an uploaded file: it is a live browser session
// that somebody opened with their own key. Binding it to that key is what makes
// "app 反代只吃自己" enforceable — the scheduler will not hand the connection to
// another account, and the model list will not advertise its robin-* models to
// strangers.
const AttrOwnerKey = "owner_key"

// IsGemAppAuth reports whether auth is a Gemini App (browser) connection.
func IsGemAppAuth(a *Auth) bool {
	if a == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.Provider), "gemapp")
}

// OwnerKey returns the API key that owns a browser connection, or "".
func OwnerKey(a *Auth) string {
	if a == nil || a.Attributes == nil {
		return ""
	}
	return strings.TrimSpace(a.Attributes[AttrOwnerKey])
}

// IsGemAppAuthOwnedBy reports whether auth is a browser connection owned by key.
// An empty key never matches: an unauthenticated request has no claim on
// anybody's browser.
func IsGemAppAuthOwnedBy(a *Auth, key string) bool {
	key = strings.TrimSpace(key)
	if key == "" || !IsGemAppAuth(a) {
		return false
	}
	return OwnerKey(a) == key
}
