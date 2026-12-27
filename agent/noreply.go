package agent

import "strings"

// NoReply is the sentinel a scheduled job answers with when it has nothing to
// say. A model asked to "output nothing" often narrates instead ("no trip is
// open, so no brief today"); asked for a fixed token, it produces the token.
// Both OpenClaw's heartbeat and Hermes's cron use the same device.
const NoReply = "NO_REPLY"

// noReplySlack is how much text may surround the sentinel and still count as
// silence. A model that writes "Nothing new. NO_REPLY" meant NO_REPLY; one
// that writes three paragraphs and then NO_REPLY has something to say and the
// sentinel is a mistake worth surfacing.
const noReplySlack = 300

// IsNoReply reports whether a job's output means "send nothing". No output at all does not: it is what
// a provider returns when something went wrong.
func IsNoReply(text string) bool {
	trimmed := strings.TrimSpace(text)
	if !strings.Contains(trimmed, NoReply) {
		return false
	}
	rest := strings.TrimSpace(strings.ReplaceAll(trimmed, NoReply, ""))
	return len(rest) <= noReplySlack
}
