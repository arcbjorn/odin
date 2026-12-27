package tools

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func runShell(t *testing.T, s *Shell, in shellInput) string {
	t.Helper()
	raw, _ := json.Marshal(in)
	out, err := s.handle(context.Background(), raw)
	if err != nil {
		t.Fatalf("handle(%q): %v", in.Command, err)
	}
	return out
}

func TestShellCapturesStdout(t *testing.T) {
	s := NewShell(ShellConfig{})
	if got := runShell(t, s, shellInput{Command: "echo hello"}); got != "hello" {
		t.Fatalf("got %q, want %q", got, "hello")
	}
}

func TestShellCapturesStderrAndExitStatus(t *testing.T) {
	s := NewShell(ShellConfig{})
	// A non-zero exit is a normal result, not a Go error.
	got := runShell(t, s, shellInput{Command: "echo oops >&2; exit 3"})
	if !strings.Contains(got, "oops") {
		t.Fatalf("stderr not captured: %q", got)
	}
	if !strings.Contains(got, "exit status 3") {
		t.Fatalf("exit status not reported: %q", got)
	}
}

func TestShellEmptyCommandErrors(t *testing.T) {
	s := NewShell(ShellConfig{})
	if _, err := s.handle(context.Background(), json.RawMessage(`{"command":"  "}`)); err == nil {
		t.Fatal("empty command should error")
	}
}

func TestShellTimeout(t *testing.T) {
	s := NewShell(ShellConfig{})
	got := runShell(t, s, shellInput{Command: "sleep 5", Timeout: 1})
	if !strings.Contains(got, "timed out") {
		t.Fatalf("expected timeout note, got %q", got)
	}
}

func TestShellTimeoutCappedAtMax(t *testing.T) {
	s := NewShell(ShellConfig{MaxTimeout: 2 * time.Second})
	start := time.Now()
	// Requests 60s but MaxTimeout is 2s, so it must be killed near 2s.
	runShell(t, s, shellInput{Command: "sleep 30", Timeout: 60})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("timeout not capped: ran %s", elapsed)
	}
}

func TestShellTruncatesToTail(t *testing.T) {
	s := NewShell(ShellConfig{MaxOutput: 64})
	got := runShell(t, s, shellInput{Command: "seq 1 1000"})
	if !strings.Contains(got, "truncated") {
		t.Fatalf("expected truncation marker: %q", got)
	}
	// The tail (latest lines) must survive, the head must not.
	if !strings.Contains(got, "1000") {
		t.Fatalf("tail lost: %q", got)
	}
	if strings.Contains(got, "\n1\n") {
		t.Fatalf("head should be dropped: %q", got)
	}
}

func TestShellToolSchemaSmall(t *testing.T) {
	def := NewShell(ShellConfig{}).Tool().Def
	if def.Name != "shell" {
		t.Fatalf("tool name = %q", def.Name)
	}
	props, _ := def.Schema["properties"].(map[string]any)
	if len(props) > 6 {
		t.Fatalf("schema too wide: %d props", len(props))
	}
}

// All of the output was kept until the command ended, which can be more than there is memory.
func TestShellKeepsOnlyTheEndInMemory(t *testing.T) {
	out := &tail{max: 1000}
	line := []byte(strings.Repeat("x", 99) + "\n")
	for range 100_000 {
		if n, err := out.Write(line); n != len(line) || err != nil {
			t.Fatal(n, err)
		}
		if cap(out.kept) > 5000 {
			t.Fatalf("it holds %d bytes", cap(out.kept))
		}
	}
	if got := out.String(); !strings.HasPrefix(got, "[output truncated to last 1000 bytes]\n") || len(got) > 1050 {
		t.Errorf("%d bytes: %.60q", len(got), got)
	}
	short := &tail{max: 10}
	short.Write([]byte("0123456789\n"))
	if got := short.String(); got != "0123456789" {
		t.Errorf("nothing had to go: %q", got)
	}
}

// Killing the shell alone left the rest of a pipeline running, and what it had put into the background.
func TestShellEndsWhatItStarted(t *testing.T) {
	dir, s := t.TempDir(), NewShell(ShellConfig{})
	begin := time.Now()
	for name, test := range map[string]struct {
		command string
		timeout int
		want    string
	}{
		"pipeline": {"(sleep 3; touch " + dir + "/pipeline) | cat", 1, "[timed out after 1s]"},
		// It keeps the output open, for which there are two seconds.
		"background": {"(sleep 3; touch " + dir + "/background) & echo done", 0, "done"},
		"detached":   {"(sleep 3; touch " + dir + "/detached) >/dev/null 2>&1 & echo done", 0, "done"},
	} {
		started := time.Now()
		if got := runShell(t, s, shellInput{Command: test.command, Timeout: test.timeout}); got != test.want {
			t.Errorf("%s: %q", name, got)
		}
		if took := time.Since(started); took > 2900*time.Millisecond {
			t.Errorf("%s: it took %s", name, took)
		}
	}
	time.Sleep(time.Until(begin.Add(6500 * time.Millisecond)))
	left, err := os.ReadDir(dir)
	if err != nil || len(left) > 0 {
		t.Errorf("these went on: %v, %v", left, err)
	}
}

// A log can carry the words of a stranger, and what a command prints goes to the model.
func TestShellDoesNotShowCredentials(t *testing.T) {
	t.Setenv("ODIN_TEST_TOKEN", "own-secret")
	t.Setenv("ODIN_TEST_DSN", "for-commands")
	s := NewShell(ShellConfig{Hide: []string{"ODIN_TEST_TOKEN"}})
	if got := runShell(t, s, shellInput{Command: "env"}); strings.Contains(got, "own-secret") || !strings.Contains(got, "ODIN_TEST_DSN=for-commands") || !strings.Contains(got, "PATH=") {
		t.Errorf("%q", got)
	}
	if runtime.GOOS != "linux" || os.Getuid() == 0 {
		t.Skip("root may read every process")
	}
	command := shellInput{Command: "tr '\\0' '\\n' < /proc/$PPID/environ"}
	if err := ShieldProcess(); err != nil {
		t.Fatal(err)
	}
	if got := runShell(t, s, command); !strings.Contains(got, "denied") {
		t.Errorf("/proc shows it: %.200q", got)
	}
}
