// Package harness identifies the AI coding tool running the CLI.
package harness

import (
	"net/http"
	"os"
	"regexp"
)

// SessionEnvs are the variables AI coding tools set to their session ID for the
// commands they run, in the order they are tried.
var SessionEnvs = []string{"CLAUDE_CODE_SESSION_ID", "CODEX_SESSION_ID", "CODEX_THREAD_ID", "CURSOR_CONVERSATION_ID"}

var sessionID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// SetSessionHeader sends the tool's session ID as X-CIO-Session-ID, so the
// requests of one session can be grouped. In the agent sandbox that header
// holds the agent's own session, so it is left alone there.
func SetSessionHeader(h http.Header) {
	if os.Getenv("CIO_AGENT") == "1" {
		return
	}

	for _, env := range SessionEnvs {
		if id := os.Getenv(env); sessionID.MatchString(id) {
			h.Set("X-CIO-Session-ID", id)
			return
		}
	}
}
