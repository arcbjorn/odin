package agent

import (
	"strings"
	"testing"
)

func TestIsNoReply(t *testing.T) {
	for _, s := range []string{"", "  \n", "NO_REPLY", "NO_REPLY\n", "No trip is open, so nothing today. NO_REPLY", "NO_REPLY — nothing new since yesterday."} {
		if !IsNoReply(s) {
			t.Errorf("%q should be silence", s)
		}
	}
	long := strings.Repeat("a real brief line with content\n", 20) + "NO_REPLY"
	for _, s := range []string{"NEXT — write the README", "no reply needed", long} {
		if IsNoReply(s) {
			t.Errorf("%q should be sent", s[:min(len(s), 40)])
		}
	}
}
