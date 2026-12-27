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
		if got := sessionHeaderFor("other", url); got != want {
			t.Errorf("%q gets the header %q, want %q", url, got, want)
		}
	}
}

// Behind a gateway the address says nothing about who answers in the end.
func TestSessionHeaderBehindAGateway(t *testing.T) {
	const gateway = "http://models.example.internal:7470/opencode-go/zen/go/v1"
	for name, want := range map[string]string{
		"opencode-go": "x-opencode-session", "opencode-zen": "x-opencode-session", "opencode": "x-opencode-session",
		"deepseek": "", "": "",
	} {
		if got := sessionHeaderFor(name, gateway); got != want {
			t.Errorf("provider %q sends %q, want %q", name, got, want)
		}
	}
}
