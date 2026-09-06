package profile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseGitTable(t *testing.T) {
	cfg, err := parseConfig(`
toolsets = ["db", "git"]
timezone = "UTC"

[git]
api_env = "AGENTIC_GIT_API"
token_env = "AGENTIC_GIT_TOKEN"
`)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if cfg.Git.APIEnv != "AGENTIC_GIT_API" || cfg.Git.TokenEnv != "AGENTIC_GIT_TOKEN" {
		t.Fatalf("git config = %+v", cfg.Git)
	}
	if _, err := parseConfig("[git]\ntoken = \"never\"\n"); err == nil || !strings.Contains(err.Error(), "[git]") {
		t.Fatalf("unknown key should be rejected, got %v", err)
	}
}

func TestGitToolsetRequiresTable(t *testing.T) {
	root := writeProfile(t, "g", `
toolsets = ["git"]
[[providers]]
kind = "openai"
name = "p"
model = "m"
base_url = "https://example.com/v1"
api_key_env = "P_KEY"
`, "You are a test.", false, false)
	if _, err := Load(root, "g"); err == nil || !strings.Contains(err.Error(), "[git]") {
		t.Fatalf("expected a [git] table error, got %v", err)
	}
}

// A notes/ system file is the agent's own: it may be absent at start, and it
// takes effect as soon as it is written, without a restart.
func TestNotesSystemFileIsOptionalAndLive(t *testing.T) {
	root := writeProfile(t, "n", `
toolsets = ["web"]
system_files = ["SOUL.md", "notes/coach.md"]
[[providers]]
kind = "openai"
name = "p"
model = "m"
base_url = "https://example.com/v1"
api_key_env = "P_KEY"
`, "You are a coach.", false, false)
	p, err := Load(root, "n")
	if err != nil {
		t.Fatalf("Load without notes file: %v", err)
	}
	if strings.Contains(p.System, "coach.md") || p.System != "You are a coach." {
		t.Fatalf("system should be the soul alone, got %q", p.System)
	}

	notes := filepath.Join(p.Dir, "notes", "coach.md")
	if err := os.MkdirAll(filepath.Dir(notes), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notes, []byte("- cardio runs 22:00 to 00:20\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	system, refreshed, err := p.CurrentSystem()
	if err != nil || !refreshed {
		t.Fatalf("expected a refresh after the notes file appeared, got refreshed=%v err=%v", refreshed, err)
	}
	if !strings.HasSuffix(system, "- cardio runs 22:00 to 00:20") {
		t.Fatalf("notes not composed into the prompt:\n%s", system)
	}
	if _, refreshed, _ := p.CurrentSystem(); refreshed {
		t.Fatal("unchanged files should not refresh")
	}

	if err := os.WriteFile(notes, []byte("- cardio runs 22:00 to 00:20\n- swims Mon-Fri at 14:00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	system, refreshed, err = p.CurrentSystem()
	if err != nil || !refreshed || !strings.Contains(system, "swims Mon-Fri") {
		t.Fatalf("edit not picked up: refreshed=%v err=%v\n%s", refreshed, err, system)
	}

	// Emptying the notes file is fine; emptying SOUL.md keeps the last good prompt.
	if err := os.WriteFile(notes, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if system, _, err := p.CurrentSystem(); err != nil || system != "You are a coach." {
		t.Fatalf("empty notes should drop out silently, got err=%v system=%q", err, system)
	}
	if err := os.WriteFile(filepath.Join(p.Dir, "SOUL.md"), []byte("   "), 0o600); err != nil {
		t.Fatal(err)
	}
	if system, _, err := p.CurrentSystem(); err == nil || system != "You are a coach." {
		t.Fatalf("an empty SOUL.md must keep the last prompt and report, got err=%v system=%q", err, system)
	}
}
