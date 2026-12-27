package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/arcbjorn/odin/model"
)

// Defaults for Config. Stopping with a clear blocker is safer than looping.
const (
	DefaultMaxTurns = 20
	// DefaultMaxTokens counts what a model thinks as well. With 4096, one that thought for long had
	// nothing left to answer with.
	DefaultMaxTokens = 16000

	// defaultExactFailureLimit blocks a repeatedly failing call.
	defaultExactFailureLimit = 3

	// defaultToolFailureLimit halts the turn after this many failures of any
	// kind from one tool, catching a model that varies its arguments slightly
	// each time and so never trips the exact-repeat check.
	defaultToolFailureLimit = 8
)

// ErrGuardrail is returned when the loop stops because a tool call kept
// failing. The turn is abandoned and the blocker reported, rather than burning
// the remaining turns.
var ErrGuardrail = errors.New("tool loop guardrail tripped")

// Config configures a Loop.
type Config struct {
	Provider model.Provider
	Tools    *Registry
	Logger   *slog.Logger

	// System is the stable prompt prefix (SOUL + skills). Kept byte-identical
	// across turns so the provider's prompt cache hits.
	System string
	// SystemFunc, when set, supplies the system prompt for each Run in place
	// of System, so a prompt assembled from files can follow the files.
	SystemFunc func() string

	// Clock reports the current time in the profile's timezone. When set, Run
	// stamps the incoming message with it — see stampLocalTime. Nil leaves the
	// history untouched, which is what a loop built without a profile gets.
	Clock func() time.Time

	MaxTurns  int
	MaxTokens int
	Effort    string

	// ExactFailureLimit and ToolFailureLimit override the guardrail defaults.
	ExactFailureLimit int
	ToolFailureLimit  int
}

// Loop runs the tool-use conversation.
type Loop struct {
	cfg Config
	log *slog.Logger
}

// New builds a Loop, applying defaults.
func New(cfg Config) (*Loop, error) {
	if cfg.Provider == nil {
		return nil, errors.New("loop needs a provider")
	}
	if cfg.Tools == nil {
		cfg.Tools = NewRegistry()
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = DefaultMaxTurns
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = DefaultMaxTokens
	}
	if cfg.ExactFailureLimit <= 0 {
		cfg.ExactFailureLimit = defaultExactFailureLimit
	}
	if cfg.ToolFailureLimit <= 0 {
		cfg.ToolFailureLimit = defaultToolFailureLimit
	}
	return &Loop{cfg: cfg, log: cfg.Logger}, nil
}

// WithMaxTurns returns a copy of the loop with a different turn budget. The
// provider, tools, and guardrail limits are shared; only the budget changes.
// Non-positive n returns the loop itself.
func (l *Loop) WithMaxTurns(n int) *Loop {
	if n <= 0 {
		return l
	}
	cfg := l.cfg
	cfg.MaxTurns = n
	return &Loop{cfg: cfg, log: l.log}
}

// Result is the outcome of one Run.
type Result struct {
	Text string
	// Messages is the conversation with everything that Run added. After an error it ends with the last
	// step that is complete, so that what the tools did until then is not forgotten.
	Messages  []model.Message
	Turns     int
	Usage     model.Usage
	RateLimit *model.RateLimit
	ToolCalls int
	// CutOff says that the model reached its token limit before the answer was complete. Text says so too.
	CutOff bool

	// Provider and Model record who actually served the final turn — the
	// fallback chain may have moved off the primary mid-conversation.
	Provider string
	Model    string
}

// Run drives the conversation until the model stops calling tools, the turn
// budget is exhausted, or a guardrail trips.
func (l *Loop) Run(ctx context.Context, history []model.Message) (*Result, error) {
	messages := append([]model.Message(nil), history...)
	if l.cfg.Clock != nil {
		stampLocalTime(messages, l.cfg.Clock())
	}
	defs := l.cfg.Tools.Defs()
	guard := newGuardrail(l.cfg.ExactFailureLimit, l.cfg.ToolFailureLimit)
	// Resolved once per run: every turn of one conversation sees one prompt.
	system := l.cfg.System
	if l.cfg.SystemFunc != nil {
		if s := l.cfg.SystemFunc(); s != "" {
			system = s
		}
	}

	// After the time stamp, which stays on the first message from here on.
	session := model.SessionID(messages)
	result := &Result{}

	for turn := 1; turn <= l.cfg.MaxTurns; turn++ {
		result.Turns = turn

		resp, err := l.cfg.Provider.Complete(ctx, model.Request{
			System:    system,
			Messages:  messages,
			Tools:     defs,
			MaxTokens: l.cfg.MaxTokens,
			Effort:    l.cfg.Effort,
			SessionID: session,
		})
		if err != nil {
			result.Messages = messages
			return result, fmt.Errorf("turn %d: %w", turn, err)
		}

		result.Usage.Input += resp.Usage.Input
		result.Usage.Output += resp.Usage.Output
		result.Usage.Cached += resp.Usage.Cached
		result.RateLimit = resp.RateLimit
		result.Provider = resp.Provider
		result.Model = resp.Model

		messages = append(messages, model.Message{
			Role:          model.RoleAssistant,
			Content:       resp.Text,
			ToolCalls:     sound(resp.ToolCalls),
			ProviderState: resp.ProviderState,
		})
		halfWritten := resp.StopReason == model.StopLength && len(resp.ToolCalls) > 0
		if halfWritten {
			l.log.Warn("response hit max_tokens in a tool call", "turn", turn, "max_tokens", l.cfg.MaxTokens)
		}

		if len(resp.ToolCalls) == 0 {
			result.Text = resp.Text
			if resp.StopReason == model.StopLength {
				// Truncated mid-thought. Surface it rather than passing off a
				// half-written answer as complete, or an empty one as nothing to say.
				l.log.Warn("response hit max_tokens", "turn", turn, "max_tokens", l.cfg.MaxTokens, "empty", strings.TrimSpace(resp.Text) == "")
				result.CutOff, result.Text = true, cutOff(resp.Text, l.cfg.MaxTokens)
				if strings.TrimSpace(resp.Text) == "" {
					// Some providers refuse a history with an empty answer in it.
					messages[len(messages)-1].Content = result.Text
				}
			}
			result.Messages = messages
			return result, nil
		}

		for i, call := range resp.ToolCalls {
			result.ToolCalls++

			if blocked, reason := guard.check(call); blocked {
				l.log.Error("guardrail blocked repeated failing tool call",
					"tool", call.Name, "reason", reason, "turn", turn)
				result.Text = fmt.Sprintf("Stopped: %s. Last error from %s: %s",
					reason, call.Name, guard.lastError(call.Name))
				// Every call needs its result, or no provider takes this history again.
				for _, left := range resp.ToolCalls[i:] {
					messages = append(messages, model.Message{
						Role: model.RoleTool, Content: "Error: not run, " + reason, ToolCallID: left.ID, Name: left.Name,
					})
				}
				result.Messages = messages
				return result, fmt.Errorf("%w: %s", ErrGuardrail, reason)
			}

			var output string
			var err error
			switch {
			case halfWritten:
				// The last one ends somewhere in the middle, and could still be something that runs.
				err = fmt.Errorf("not run: the answer reached its limit of %d tokens within the calls. Do it in smaller steps", l.cfg.MaxTokens)
			case len(call.Input) > 0 && !json.Valid(call.Input):
				err = errors.New("not run: the input is not valid JSON")
			default:
				output, err = l.invoke(ctx, call)
			}
			if err != nil {
				guard.recordFailure(call, err)
				l.log.Warn("tool call failed", "tool", call.Name, "turn", turn, "error", err)
				// Feed the error back so the model can correct itself. The
				// guardrail bounds how many times that can go wrong.
				output = "Error: " + err.Error()
			} else {
				guard.recordSuccess(call)
				if strings.TrimSpace(output) == "" {
					// Some providers refuse a result with nothing in it.
					output = "(empty)"
				}
			}

			messages = append(messages, model.Message{
				Role:       model.RoleTool,
				Content:    output,
				ToolCallID: call.ID,
				Name:       call.Name,
			})
		}
	}

	result.Messages = messages
	result.Text = "Stopped: reached the maximum number of turns without finishing."
	return result, fmt.Errorf("exceeded max turns (%d)", l.cfg.MaxTurns)
}

// sound returns the calls as they go into the history. Input that is no JSON would make the whole
// history unusable for some providers.
func sound(calls []model.ToolCall) []model.ToolCall {
	kept := append([]model.ToolCall(nil), calls...)
	for i := range kept {
		if !json.Valid(kept[i].Input) {
			kept[i].Input = json.RawMessage(`{}`)
		}
	}
	return kept
}

// cutOff says to whoever reads an answer that the rest of it is missing.
func cutOff(text string, limit int) string {
	if strings.TrimSpace(text) == "" {
		return fmt.Sprintf("No answer: the model used all %d tokens it may write while it was still thinking.", limit)
	}
	return strings.TrimRight(text, " \n") + fmt.Sprintf("\n\n(Cut off here: the answer reached its limit of %d tokens.)", limit)
}

// localTimeMarker opens the stamp stampLocalTime writes, so the model can tell
// the runtime's clock from the user's own words — and so a message that already
// carries one is never stamped twice.
const localTimeMarker = "[local time: "

// localTimeLayout renders the stamp: weekday, date, wall clock, offset. The
// weekday and offset are not decoration — a weekly review needs the first, and
// the second is what makes the time unambiguous when the profile travels.
const localTimeLayout = "Mon 2006-01-02 15:04 -07:00"

// stampLocalTime prefixes the trailing user message with the local wall-clock
// time at which this turn started.
//
// The model has no clock of its own, and without one a whole class of ordinary
// requests is unanswerable: "finished 10 minutes ago" cannot be turned into a
// start and end time, an event cannot be judged to fall after the profile's
// after-hours boundary, and a session that began before midnight cannot be
// filed under the day it actually started. The only honest move left is to ask
// the user what time it is, which is a poor thing to ask someone holding a
// phone that displays it.
//
// The stamp goes on the message and never in the system prompt. System is held
// byte-identical across turns so the provider's prompt cache hits; a clock
// there would miss that cache on every single call and re-bill the entire
// prefix. Appending to the newest message leaves the cached prefix intact.
//
// The stamp is committed to history along with the message, so each turn keeps
// the time it actually happened rather than being rewritten to "now" on replay
// — which both preserves the cache and lets the model reason about when
// something earlier in the conversation was said.
func stampLocalTime(messages []model.Message, now time.Time) {
	if len(messages) == 0 {
		return
	}
	// Only the trailing message is new. Earlier ones were stamped when they
	// were the trailing message and must keep the time they carry.
	last := &messages[len(messages)-1]
	if last.Role == model.RoleUser {
		last.Content = StampTime(last.Content, now)
	}
}

// StampTime puts the time at which something was said before it, unless it has one. For a message that
// waited before its turn, whoever received it knows the time, and Run only knows when the turn began.
func StampTime(text string, at time.Time) string {
	if strings.HasPrefix(text, localTimeMarker) {
		return text
	}
	return localTimeMarker + at.Format(localTimeLayout) + "]\n" + text
}

// invoke runs one tool, converting a panic in a handler into an error so one
// bad tool cannot take down the gateway.
func (l *Loop) invoke(ctx context.Context, call model.ToolCall) (output string, err error) {
	tool, ok := l.cfg.Tools.Lookup(call.Name)
	if !ok {
		// Name the available tools: a model that hallucinated a tool can
		// usually recover from this on the next turn.
		return "", fmt.Errorf("unknown tool %q; available: %v", call.Name, l.cfg.Tools.Names())
	}

	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("tool %q panicked: %v", call.Name, r)
		}
	}()

	return tool.Handle(ctx, call.Input)
}

// guardrail is the tool-loop circuit breaker.
type guardrail struct {
	exactLimit int
	toolLimit  int

	exactFailures map[string]int    // hash(name+input) -> consecutive failures
	toolFailures  map[string]int    // tool name -> total failures
	lastErrors    map[string]string // tool name -> most recent error text
}

func newGuardrail(exactLimit, toolLimit int) *guardrail {
	return &guardrail{
		exactLimit:    exactLimit,
		toolLimit:     toolLimit,
		exactFailures: make(map[string]int),
		toolFailures:  make(map[string]int),
		lastErrors:    make(map[string]string),
	}
}

// check reports whether this call should be blocked before running.
func (g *guardrail) check(call model.ToolCall) (bool, string) {
	if n := g.exactFailures[callKey(call)]; n >= g.exactLimit {
		return true, fmt.Sprintf("the same %s call failed %d times", call.Name, n)
	}
	if n := g.toolFailures[call.Name]; n >= g.toolLimit {
		return true, fmt.Sprintf("%s failed %d times", call.Name, n)
	}
	return false, ""
}

func (g *guardrail) recordFailure(call model.ToolCall, err error) {
	g.exactFailures[callKey(call)]++
	g.toolFailures[call.Name]++
	g.lastErrors[call.Name] = err.Error()
}

// recordSuccess clears the exact-repeat counter for this call. The per-tool
// counter is intentionally not cleared: a tool that fails intermittently
// across a long turn should still eventually halt.
func (g *guardrail) recordSuccess(call model.ToolCall) {
	delete(g.exactFailures, callKey(call))
}

func (g *guardrail) lastError(name string) string {
	if e, ok := g.lastErrors[name]; ok {
		return e
	}
	return "(none recorded)"
}

// callKey identifies a (name, input) pair. Inputs can be large, so hash rather
// than retaining every argument string for the life of the turn.
func callKey(call model.ToolCall) string {
	h := sha256.New()
	h.Write([]byte(call.Name))
	h.Write([]byte{0})
	h.Write(normalizeJSON(call.Input))
	return hex.EncodeToString(h.Sum(nil))
}

// normalizeJSON re-marshals so semantically identical inputs that differ only
// in key order or whitespace hash the same. Falls back to raw bytes if the
// input is not valid JSON.
func normalizeJSON(raw json.RawMessage) []byte {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	out, err := json.Marshal(v) // Go sorts map keys on marshal
	if err != nil {
		return raw
	}
	return out
}
