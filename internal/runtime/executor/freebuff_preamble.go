package executor

import (
	_ "embed"
	"strings"
	"time"
)

// freebuffAgentPreamble is the official Freebuff agent preamble, captured from a
// real CLI session (the system message of its chat completion request). The first
// line is the identity the backend fingerprints: a request whose leading system
// message does not start with it is rejected.
//
// The capture also appended environment specific blocks after the bullets (a git
// repository summary, recently read files, OS and shell details). Those describe
// the capture machine, not the model's behaviour, so they are not replayed.
//
//go:embed freebuff_agent_preamble.txt
var freebuffAgentPreamble string

// freebuffAgentPreambleDatePlaceholder is replaced with the current date, the way
// the official client stamps its prompt.
const freebuffAgentPreambleDatePlaceholder = "{{DATE}}"

// freebuffPromptDateLayout is the date format used inside the preamble.
const freebuffPromptDateLayout = "January 2, 2006"

// freebuffSystemPreamble renders the official preamble for the current day.
func freebuffSystemPreamble(now time.Time) string {
	rendered := strings.ReplaceAll(freebuffAgentPreamble, freebuffAgentPreambleDatePlaceholder, now.Format(freebuffPromptDateLayout))
	return strings.TrimRight(rendered, "\r\n \t")
}
