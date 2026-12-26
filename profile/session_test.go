package profile

import "testing"

func TestOnlyOpenCodeGetsASessionHeader(t *testing.T) {
	for url, want := range map[string]string{
		"https://opencode.ai/zen/go/v1":           "x-opencode-session",
		"https://OpenCode.ai/zen/v1":              "x-opencode-session",
		"http://opencode.ai/zen/go/v1":            "",
		"https://opencode.ai.example.com/zen/go":  "",
		"https://api.deepseek.com":                "",
		"https://api.x.ai/v1":                     "",
		"https://example.com/https://opencode.ai": "",
		"": "",
	} {
		if got := sessionHeaderFor(url); got != want {
			t.Errorf("%q gets the header %q, want %q", url, got, want)
		}
	}
}
