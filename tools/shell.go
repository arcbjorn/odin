package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/arcbjorn/odin/agent"
	"github.com/arcbjorn/odin/model"
)

// Shell runs shell commands for an ops profile (the maintenance agent).
//
// It is a deliberately thin primitive: `sh -c <command>`, a timeout, and an
// output cap. It contains no allowlist and no command parsing on purpose. The
// security boundary is what the process runs in: an unprivileged user in a
// container with a network policy and read-only credentials. Encoding "safe
// commands" in application logic is brittle and gives a false sense of safety.
//
// It follows that this toolset must only ever be enabled for a profile that is
// confined like that. Enabling it for one with write access would hand the
// model that access.
//
// What a command reads can have been written by a stranger, as in the log of a
// web server, and talk the model into something. So Odin's own credentials are
// kept from it: see Hide and ShieldProcess.
type Shell struct {
	timeout    time.Duration
	maxTimeout time.Duration
	maxOutput  int
	hide       map[string]bool
}

// ShellConfig configures the shell toolset.
type ShellConfig struct {
	// Timeout is the default per-command wall clock. A command may request
	// less or more up to MaxTimeout.
	Timeout time.Duration
	// MaxTimeout caps what a single command may request.
	MaxTimeout time.Duration
	// MaxOutput caps combined stdout+stderr in bytes; longer output is
	// truncated so a chatty command cannot blow the context window.
	MaxOutput int
	// Hide names environment variables that commands do not get: the credentials
	// Odin itself works with.
	Hide []string
}

// NewShell builds the shell toolset with sane defaults.
func NewShell(cfg ShellConfig) *Shell {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 60 * time.Second
	}
	if cfg.MaxTimeout <= 0 {
		cfg.MaxTimeout = 180 * time.Second
	}
	if cfg.MaxOutput <= 0 {
		cfg.MaxOutput = 96 << 10
	}
	hide := make(map[string]bool, len(cfg.Hide))
	for _, name := range cfg.Hide {
		hide[name] = true
	}
	return &Shell{timeout: cfg.Timeout, maxTimeout: cfg.MaxTimeout, maxOutput: cfg.MaxOutput, hide: hide}
}

// Tool returns the single shell tool.
func (s *Shell) Tool() agent.Tool {
	return agent.Tool{
		Def: model.Tool{
			Name: "shell",
			Description: "Run a shell command for inspection and return combined stdout+stderr. " +
				"The skills say what can be asked with it and how. " +
				"Investigate and report; do not attempt to change state.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "The command line, run via `sh -c`.",
					},
					"timeout_seconds": map[string]any{
						"type":        "integer",
						"description": "Optional wall-clock limit, default 60, max 180.",
					},
				},
				"required": []string{"command"},
			},
		},
		Handle: s.handle,
	}
}

type shellInput struct {
	Command string `json:"command"`
	Timeout int    `json:"timeout_seconds,omitempty"`
}

func (s *Shell) handle(ctx context.Context, raw json.RawMessage) (string, error) {
	var in shellInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid input: %w", err)
	}
	cmdline := strings.TrimSpace(in.Command)
	if cmdline == "" {
		return "", fmt.Errorf("command is required")
	}

	timeout := s.timeout
	if in.Timeout > 0 {
		timeout = time.Duration(in.Timeout) * time.Second
		if timeout > s.maxTimeout {
			timeout = s.maxTimeout
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "sh", "-c", cmdline)
	cmd.Env = s.environment()
	// A group of its own, so that what the shell started ends with it. Killing the
	// shell alone leaves the rest of a pipeline running.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	// Without this, a command whose child keeps the output pipe open (a
	// backgrounded process) leaves Wait blocked after the shell has ended.
	// WaitDelay forces the pipes closed shortly after.
	cmd.WaitDelay = 2 * time.Second
	// Only the end is kept while the command writes. All of it could be more than
	// there is memory.
	out := &tail{max: s.maxOutput}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // whatever it left in the background
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}

	body := out.String()

	// A timeout is worth naming: the model should know the command was killed
	// rather than that it produced empty output.
	if runCtx.Err() == context.DeadlineExceeded {
		return withStatus(body, fmt.Sprintf("timed out after %s", timeout)), nil
	}
	// A non-zero exit is information, not a tool failure — grep with no match,
	// a pod that does not exist, an RBAC denial. Hand it back for the model to
	// read rather than tripping the repeated-failure guardrail.
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return withStatus(body, fmt.Sprintf("exit status %d", exit.ExitCode())), nil
		}
		return "", fmt.Errorf("run command: %w", err)
	}
	if body == "" {
		return "(no output)", nil
	}
	return body, nil
}

func withStatus(body, status string) string {
	if body == "" {
		return "[" + status + "]"
	}
	return body + "\n[" + status + "]"
}

// environment is Odin's own without what is hidden.
func (s *Shell) environment() []string {
	var env []string
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); !s.hide[name] {
			env = append(env, entry)
		}
	}
	return env
}

// tail keeps the end of what is written to it: for logs and long listings the end (latest
// events, the error) is usually what matters more than the head.
type tail struct {
	max  int
	kept []byte
	cut  bool
}

func (t *tail) Write(p []byte) (int, error) {
	t.kept = append(t.kept, p...)
	if len(t.kept) > 2*t.max { // not at every write
		t.trim()
	}
	return len(p), nil
}

func (t *tail) trim() {
	if over := len(t.kept) - t.max; over > 0 {
		t.kept, t.cut = append(t.kept[:0], t.kept[over:]...), true
	}
}

func (t *tail) String() string {
	t.kept = bytes.TrimRight(t.kept, "\n")
	t.trim()
	text := string(t.kept)
	if !t.cut {
		return text
	}
	if nl := strings.IndexByte(text, '\n'); nl >= 0 && nl < len(text)-1 {
		text = text[nl+1:]
	}
	return "[output truncated to last " + fmt.Sprint(t.max) + " bytes]\n" + text
}
