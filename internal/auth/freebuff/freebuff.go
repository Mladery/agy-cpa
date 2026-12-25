// Package freebuff provides credential helpers for the Freebuff free tier that is
// reverse-proxied by the freebuff executor.
//
// Freebuff credentials are not OAuth tokens: the official CLI ships a long-lived
// auth token together with a device fingerprint and the acting user id, and the
// backend exposes no token exchange or refresh endpoint. This package therefore
// only parses and validates auth records; the executor sends the stored values on
// every upstream call.
package freebuff

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

const (
	// ProviderKey is the provider key used by the service wiring and by auth
	// records (metadata "type").
	ProviderKey = "freebuff"
	// DefaultBaseURL is the Freebuff backend base URL.
	DefaultBaseURL = "https://www.codebuff.com"
	// FallbackAgentID is the free agent used for models outside the mapping table.
	FallbackAgentID = "base3-free"

	// ModelAliasPrefix is the optional provider prefix accepted on model names.
	ModelAliasPrefix = "freebuff-"

	// ModelV41Flash is the model name this deployment exposes for the DeepSeek
	// V4.1 Flash tier. The backend calls the same model "deepseek-v4-flash"; the
	// front end publishes the v4.1 name, and modelDisplayNames maps it back to the
	// upstream id the request must carry.
	ModelV41Flash = "deepseek/deepseek-v4.1-flash"
)

// modelDisplayNames maps the model names the front end publishes to the upstream
// ids the backend expects. A display name resolves to the same agent as its
// upstream id, so publishing a renamed model never changes which agent serves it.
var modelDisplayNames = map[string]string{
	ModelV41Flash: "deepseek/deepseek-v4-flash",
}

// ExposedModelIDs returns the model names this deployment publishes, in stable
// order. It is the curated front-end roster: it deliberately lists far fewer
// models than ModelAgentIDs maps, because the extra upstream models are not
// offered to clients.
//
// The DeepSeek entry is published under its v4.1 name while routing to the
// upstream v4-flash id.
func ExposedModelIDs() []string {
	ids := make([]string, 0, len(ExposedModelAgentIDs))
	for id := range ExposedModelAgentIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// ExposedModelAgentIDs is the published roster: every exposed model name with the
// free agent that serves it. Each entry resolves through UpstreamModelForDisplay.
var ExposedModelAgentIDs = map[string]string{
	ModelV41Flash: "base3-free-deepseek-flash",
}

// UpstreamModelForDisplay resolves a published model name to the upstream model id
// the request must carry. Names that are not renamed are returned unchanged.
func UpstreamModelForDisplay(modelID string) string {
	key := strings.ToLower(strings.TrimSpace(modelID))
	if upstream, ok := modelDisplayNames[key]; ok {
		return upstream
	}
	return strings.TrimSpace(modelID)
}

// ModelAgentIDs maps a Freebuff model id to the free-tier agent id that serves it.
// The table is shared by the executor and the model registry so the listed models
// and the routed agent can never drift apart.
var ModelAgentIDs = map[string]string{
	"deepseek/deepseek-v4-pro":        "base3-free-deepseek",
	"deepseek/deepseek-v4-flash":      "base3-free-deepseek-flash",
	"mimo/mimo-v2.5":                  "base3-free-mimo",
	"minimax/minimax-m3":              "base3-free-minimax-m3",
	"openai/gpt-5.6-luna":             "base3-free-luna",
	"openai/gpt-5.6-luna-es":          "base3-free-luna-es",
	"z-ai/glm-5.2":                    "base3-free-glm",
	"z-ai/glm-5.3-flash":              "base3-free-glm-5-3-flash",
	"crof/kimi-k3-eco":                "base3-free-kimi-k3-eco",
	"meta/muse-spark-1.2-contributor": "base3-free-muse-spark",
	"meta/muse-spark-1.3-contributor": "base3-free-muse-spark-1-3",
	"stealth/ox-alpha":                "base3-free-ox-alpha",
	"upstage/solar-pro4":              "base3-free-solar-pro4",
	"google/gemini-3.8-flash":         "base3-free-gemini-3-8-flash",
	"anthropic/claude-fable-5":        "base3-free-fable",
}

// ModelIDs returns the Freebuff model ids in a stable order.
func ModelIDs() []string {
	ids := make([]string, 0, len(ModelAgentIDs))
	for id := range ModelAgentIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// AgentIDForModelID returns the free agent serving a model id. A published
// display name (for example the v4.1 name of the DeepSeek Flash tier) resolves to
// the same agent as the upstream id it stands for, so renaming a model for the
// front end never changes which agent serves it.
func AgentIDForModelID(modelID string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(modelID))
	if agentID, ok := ModelAgentIDs[key]; ok {
		return agentID, ok
	}
	if agentID, ok := ExposedModelAgentIDs[key]; ok {
		return agentID, ok
	}
	upstream := strings.ToLower(UpstreamModelForDisplay(key))
	agentID, ok := ModelAgentIDs[upstream]
	return agentID, ok
}

// AliasModelID returns the provider-prefixed alias of a Freebuff model id. The
// alias is registered alongside the raw id so clients can pin the provider.
func AliasModelID(modelID string) string {
	return ModelAliasPrefix + strings.TrimSpace(modelID)
}

// RegisteredModelIDs returns every model name the provider publishes: each
// exposed model name followed by its prefixed alias, in a stable order. The
// roster is the curated ExposedModelIDs list, not the whole upstream table.
func RegisteredModelIDs() []string {
	display := ExposedModelIDs()
	registered := make([]string, 0, len(display)*2)
	for _, id := range display {
		registered = append(registered, id, AliasModelID(id))
	}
	sort.Strings(registered)
	return registered
}

// Sentinel errors returned by Parse. Callers can match them with errors.Is to
// build a precise diagnostic for a misconfigured auth record.
var (
	// ErrMissingAuthToken reports an auth record without a Freebuff auth token.
	ErrMissingAuthToken = errors.New("freebuff: missing auth token")
	// ErrMissingUserID reports an auth record without the acting user id.
	ErrMissingUserID = errors.New("freebuff: missing user id")
)

// Credentials holds the values required to talk to the Freebuff backend.
type Credentials struct {
	// AuthToken is the CLI auth token sent as "Authorization: Bearer <token>".
	AuthToken string
	// UserID is the acting user id sent as the "x-freebuff-acting-user-id" header.
	UserID string
	// FingerprintID is the optional device fingerprint id of the official client.
	// The verified protocol does not transmit it, so it is carried for diagnostics.
	FingerprintID string
	// FingerprintHash is the optional device fingerprint hash of the official client.
	FingerprintHash string
	// BaseURL is the optional per-credential backend override. When empty the
	// executor falls back to the configured or default base URL.
	BaseURL string
	// ProxyURL is the optional per-credential egress proxy. It exists because the
	// Freebuff backend rejects anonymous/VPN/hosting egress with
	// 403 country_blocked, so the provider bypasses the global proxy pool unless a
	// credential opts back in. The literal value "direct" also forces direct egress.
	ProxyURL string
}

// Validate reports whether the credentials carry everything the protocol needs.
func (c Credentials) Validate() error {
	if strings.TrimSpace(c.AuthToken) == "" {
		return fmt.Errorf("%w: set metadata.auth_token (or metadata.access_token)", ErrMissingAuthToken)
	}
	if strings.TrimSpace(c.UserID) == "" {
		return fmt.Errorf("%w: set metadata.user_id", ErrMissingUserID)
	}
	return nil
}

// Parse reads Freebuff credentials from an auth record. Values are looked up in
// the record metadata (the auth file JSON body) first and in the auth attributes
// second, so both the documented auth file shape and the API-key style attribute
// map work:
//
//	{"type":"freebuff","auth_token":"...","fingerprint_id":"...",
//	 "fingerprint_hash":"...","user_id":"...","label":"Freebuff 1"}
//
// metadata["access_token"] is accepted as an alias for metadata["auth_token"].
//
// proxy_url / proxy-url is read from the attributes first and the metadata second,
// because the auth file loader keeps those two maps while it rewrites (and drops)
// unknown top-level keys of the auth file.
func Parse(metadata map[string]any, attributes map[string]string) (Credentials, error) {
	creds := Credentials{
		AuthToken: firstNonEmpty(
			metadataValue(metadata, "auth_token"),
			metadataValue(metadata, "access_token"),
			attributeValue(attributes, "auth_token"),
			attributeValue(attributes, "access_token"),
			attributeValue(attributes, "api_key"),
		),
		UserID: firstNonEmpty(
			metadataValue(metadata, "user_id"),
			attributeValue(attributes, "user_id"),
		),
		FingerprintID: firstNonEmpty(
			metadataValue(metadata, "fingerprint_id"),
			attributeValue(attributes, "fingerprint_id"),
		),
		FingerprintHash: firstNonEmpty(
			metadataValue(metadata, "fingerprint_hash"),
			attributeValue(attributes, "fingerprint_hash"),
		),
		BaseURL: firstNonEmpty(
			attributeValue(attributes, "base_url"),
			metadataValue(metadata, "base_url"),
		),
		ProxyURL: firstNonEmpty(
			attributeValue(attributes, "proxy_url"),
			attributeValue(attributes, "proxy-url"),
			metadataValue(metadata, "proxy_url"),
			metadataValue(metadata, "proxy-url"),
		),
	}
	if err := creds.Validate(); err != nil {
		return Credentials{}, err
	}
	return creds, nil
}

func metadataValue(metadata map[string]any, key string) string {
	if len(metadata) == 0 {
		return ""
	}
	value, ok := metadata[key]
	if !ok {
		return ""
	}
	text, ok := value.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(text)
}

func attributeValue(attributes map[string]string, key string) string {
	if len(attributes) == 0 {
		return ""
	}
	return strings.TrimSpace(attributes[key])
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
