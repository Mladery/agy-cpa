package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// gemini4CredentialRequiredMessage is the refusal a caller sees when it asks for
// gemini-4 without a credential that has been measured for the family. It names
// the portal so the next step is a credential upload, not a support ticket.
const gemini4CredentialRequiredMessage = "gemini-4 is served only to accounts holding an Antigravity credential " +
	"whose own catalog includes gemini-4; bind such a credential in the portal and retry"

// gemini4EntitlementMiddleware enforces the caller-side half of the gemini-4
// gate: the scheduler already refuses to route the family to an untagged
// credential, but the shared pool would still let a caller with no such
// credential of its own ride someone else's. This checks the caller.
//
// It runs before the daily-quota middleware and does not depend on that feature
// being enabled: the entitlement is a property of the account's credentials,
// not of the quota configuration.
//
// Two kinds of caller pass through untouched:
//   - a request with no gateway identity (plain proxy key, management key),
//     which has no credential registry to consult;
//   - a model outside the gemini-4 family, which this gate has nothing to say
//     about.
func (s *Server) gemini4EntitlementMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		model := readRequestBodyModel(c)
		if model == "" || !coreauth.AntigravityGemini4Model(model) {
			c.Next()
			return
		}
		userID := logging.DiscordUserIDForHeader(c.GetHeader("Authorization"))
		if userID == "" {
			c.Next()
			return
		}
		// A privileged account skips the entitlement check: the gate exists to
		// stop a credential-less account from riding someone else's gemini-4
		// quota, not to lock the operator out of their own pool. Whether the call
		// actually succeeds still depends on some credential carrying gemini-4.
		if s.accountUnlimited(userID) {
			c.Next()
			return
		}
		if logging.UserHoldsGemini4Credential(userID) {
			c.Next()
			return
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
			"error": gin.H{
				"message": gemini4CredentialRequiredMessage,
				"type":    "invalid_request_error",
				"code":    "gemini4_credential_required",
				"param":   "model",
			},
		})
	}
}
