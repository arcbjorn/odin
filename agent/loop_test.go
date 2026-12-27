package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/odin/model"
)

// scriptedProvider replays a fixed sequence of responses, then repeats the
// last one forever — which is what a model stuck in a loop actually does.
type scriptedProvider struct {
	responses []*model.Response
	requests  []model.Request
	calls     int
}

func (s *scriptedProvider) Name() string { return "scripted" }

func (s *scriptedProvider) Complete(_ context.Context, req model.Request) (*model.Response, error) {
	s.calls++
	s.requests = append(s.requests, req)
	if s.calls <= len(s.responses) {
		return s.responses[s.calls-1], nil
	}
	return s.responses[len(s.responses)-1], nil
}

func textResponse(text string) *model.Response {
	return &model.Response{Text: text, StopReason: model.StopEndTurn}
}

func toolResponse(id, name, input string) *model.Response {
	return &model.Response{
		StopReason: model.StopToolUse,
		ToolCalls:  []model.ToolCall{{ID: id, Name: name, Input: json.RawMessage(input)}},
	}
}

func quietLoop(t *testing.T, cfg Config) *Loop {
	t.Helper()
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	l, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return l
}

func echoTool(name string, fn Handler) Tool {
	return Tool{
		Def: model.Tool{
			Name:        name,
			Description: "test tool",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"q": map[string]any{"type": "string"}},
				"required":   []string{"q"},
			},
		},
		Handle: fn,
	}
}

func userMsg(text string) []model.Message {
	return []model.Message{{Role: model.RoleUser, Content: text}}
}

func TestLoopReturnsPlainAnswer(t *testing.T) {
	p := &scriptedProvider{responses: []*model.Response{textResponse("task saved")}}
	l := quietLoop(t, Config{Provider: p, Tools: NewRegistry()})

	res, err := l.Run(context.Background(), userMsg("save my task"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Text != "task saved" {
		t.Fatalf("got %q", res.Text)
	}
	if res.Turns != 1 {
		t.Fatalf("expected 1 turn, got %d", res.Turns)
	}
}

func TestLoopExecutesToolAndContinues(t *testing.T) {
	reg := NewRegistry()
	var gotInput string
	reg.MustRegister(echoTool("sqlite", func(_ context.Context, in json.RawMessage) (string, error) {
		gotInput = string(in)
		return "1 row", nil
	}))

	p := &scriptedProvider{responses: []*model.Response{
		toolResponse("c1", "sqlite", `{"q":"select 1"}`),
		textResponse("done"),
	}}
	l := quietLoop(t, Config{Provider: p, Tools: reg})

	res, err := l.Run(context.Background(), userMsg("query"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if gotInput != `{"q":"select 1"}` {
		t.Fatalf("handler got %q", gotInput)
	}
	if res.Text != "done" || res.ToolCalls != 1 {
		t.Fatalf("text=%q toolCalls=%d", res.Text, res.ToolCalls)
	}
	// user + assistant(tool_use) + tool result + assistant(final)
	if len(res.Messages) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(res.Messages))
	}
}

func TestLoopPreservesProviderState(t *testing.T) {
	reg := NewRegistry()
	reg.MustRegister(echoTool("sqlite", func(context.Context, json.RawMessage) (string, error) {
		return "1 row", nil
	}))
	state := &model.ProviderState{Provider: "codex", Kind: "responses_output", Data: json.RawMessage(`[{"type":"reasoning"}]`)}
	first := toolResponse("c1", "sqlite", `{"q":"select 1"}`)
	first.ProviderState = state
	p := &scriptedProvider{responses: []*model.Response{first, textResponse("done")}}
	l := quietLoop(t, Config{Provider: p, Tools: reg})

	if _, err := l.Run(context.Background(), userMsg("query")); err != nil {
		t.Fatal(err)
	}
	if len(p.requests) != 2 || len(p.requests[1].Messages) < 2 {
		t.Fatalf("requests = %#v", p.requests)
	}
	if got := p.requests[1].Messages[1].ProviderState; got != state {
		t.Fatalf("provider state = %#v, want %#v", got, state)
	}
}

// A model that repeats the same malformed call must hit the exact limit.
func TestGuardrailStopsRepeatedIdenticalFailure(t *testing.T) {
	reg := NewRegistry()
	attempts := 0
	reg.MustRegister(echoTool("cronjob", func(context.Context, json.RawMessage) (string, error) {
		attempts++
		return "", errors.New("missing required field: schedule")
	}))

	// Model repeats the identical malformed call forever.
	p := &scriptedProvider{responses: []*model.Response{
		toolResponse("c1", "cronjob", `{"action":"create"}`),
	}}
	l := quietLoop(t, Config{Provider: p, Tools: reg, MaxTurns: 200, ExactFailureLimit: 3})

	res, err := l.Run(context.Background(), userMsg("remind me"))
	if !errors.Is(err, ErrGuardrail) {
		t.Fatalf("expected ErrGuardrail, got %v", err)
	}
	if attempts != 3 {
		t.Fatalf("expected 3 attempts before block, got %d", attempts)
	}
	if res.Turns > 5 {
		t.Fatalf("guardrail let the loop run %d turns", res.Turns)
	}
	// The user must be told what blocked, not handed silence.
	if res.Text == "" {
		t.Fatal("expected a blocker message in Result.Text")
	}
}

// A model that varies its arguments slightly each time never trips the
// exact-repeat check, so the per-tool limit has to catch it.
func TestGuardrailStopsVaryingFailures(t *testing.T) {
	reg := NewRegistry()
	reg.MustRegister(echoTool("sqlite", func(context.Context, json.RawMessage) (string, error) {
		return "", errors.New("syntax error")
	}))

	responses := make([]*model.Response, 0, 30)
	for i := 0; i < 30; i++ {
		responses = append(responses, toolResponse(
			"c", "sqlite", `{"q":"select `+string(rune('a'+i))+`"}`))
	}
	p := &scriptedProvider{responses: responses}
	l := quietLoop(t, Config{Provider: p, Tools: reg, MaxTurns: 200, ToolFailureLimit: 8})

	res, err := l.Run(context.Background(), userMsg("query"))
	if !errors.Is(err, ErrGuardrail) {
		t.Fatalf("expected ErrGuardrail, got %v", err)
	}
	if res.ToolCalls > 10 {
		t.Fatalf("expected halt near the limit, got %d tool calls", res.ToolCalls)
	}
}

// A tool that fails once then succeeds must not be penalized — transient
// errors are normal and the counter has to reset.
func TestGuardrailResetsAfterSuccess(t *testing.T) {
	reg := NewRegistry()
	calls := 0
	reg.MustRegister(echoTool("web", func(context.Context, json.RawMessage) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("timeout")
		}
		return "ok", nil
	}))

	p := &scriptedProvider{responses: []*model.Response{
		toolResponse("c1", "web", `{"q":"x"}`),
		toolResponse("c2", "web", `{"q":"x"}`),
		textResponse("fetched"),
	}}
	l := quietLoop(t, Config{Provider: p, Tools: reg})

	res, err := l.Run(context.Background(), userMsg("fetch"))
	if err != nil {
		t.Fatalf("transient failure should not trip the guardrail: %v", err)
	}
	if res.Text != "fetched" {
		t.Fatalf("got %q", res.Text)
	}
}

// Key order and whitespace must not defeat the exact-repeat check.
func TestGuardrailNormalizesJSONKeyOrder(t *testing.T) {
	reg := NewRegistry()
	reg.MustRegister(echoTool("t", func(context.Context, json.RawMessage) (string, error) {
		return "", errors.New("nope")
	}))

	p := &scriptedProvider{responses: []*model.Response{
		toolResponse("c1", "t", `{"a":1,"q":"x"}`),
		toolResponse("c2", "t", `{"q":"x","a":1}`),
		toolResponse("c3", "t", `{ "a" : 1 , "q" : "x" }`),
		toolResponse("c4", "t", `{"a":1,"q":"x"}`),
	}}
	l := quietLoop(t, Config{Provider: p, Tools: reg, MaxTurns: 50, ExactFailureLimit: 3})

	if _, err := l.Run(context.Background(), userMsg("go")); !errors.Is(err, ErrGuardrail) {
		t.Fatalf("reordered keys should hash identically: %v", err)
	}
}

func TestUnknownToolIsRecoverable(t *testing.T) {
	reg := NewRegistry()
	reg.MustRegister(echoTool("sqlite", func(context.Context, json.RawMessage) (string, error) {
		return "ok", nil
	}))

	p := &scriptedProvider{responses: []*model.Response{
		toolResponse("c1", "hallucinated", `{}`),
		textResponse("recovered"),
	}}
	l := quietLoop(t, Config{Provider: p, Tools: reg})

	res, err := l.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("unknown tool should be recoverable: %v", err)
	}
	if res.Text != "recovered" {
		t.Fatalf("got %q", res.Text)
	}
}

func TestPanicInHandlerBecomesError(t *testing.T) {
	reg := NewRegistry()
	reg.MustRegister(echoTool("bad", func(context.Context, json.RawMessage) (string, error) {
		panic("boom")
	}))

	p := &scriptedProvider{responses: []*model.Response{
		toolResponse("c1", "bad", `{}`),
		textResponse("survived"),
	}}
	l := quietLoop(t, Config{Provider: p, Tools: reg})

	res, err := l.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("panic should not escape the loop: %v", err)
	}
	if res.Text != "survived" {
		t.Fatalf("got %q", res.Text)
	}
}

func TestMaxTurnsBounded(t *testing.T) {
	reg := NewRegistry()
	n := 0
	// Succeeds every time, so no guardrail fires — only MaxTurns can stop it.
	reg.MustRegister(echoTool("t", func(context.Context, json.RawMessage) (string, error) {
		n++
		return "ok", nil
	}))

	responses := make([]*model.Response, 0, 40)
	for i := 0; i < 40; i++ {
		responses = append(responses, toolResponse("c", "t", `{"q":"`+string(rune('a'+i%26))+`"}`))
	}
	p := &scriptedProvider{responses: responses}
	l := quietLoop(t, Config{Provider: p, Tools: reg, MaxTurns: 5})

	res, err := l.Run(context.Background(), userMsg("go"))
	if err == nil {
		t.Fatal("expected max-turns error")
	}
	if res.Turns != 5 {
		t.Fatalf("expected 5 turns, got %d", res.Turns)
	}
}

// The tool list renders at the front of the prompt; unstable ordering silently
// breaks the prompt cache on every request.
func TestDefsAreSortedForCacheStability(t *testing.T) {
	reg := NewRegistry()
	for _, name := range []string{"web", "sqlite", "file", "skills"} {
		reg.MustRegister(echoTool(name, func(context.Context, json.RawMessage) (string, error) {
			return "", nil
		}))
	}
	for i := 0; i < 5; i++ {
		defs := reg.Defs()
		want := []string{"file", "skills", "sqlite", "web"}
		for j, d := range defs {
			if d.Name != want[j] {
				t.Fatalf("run %d: defs[%d]=%q, want %q", i, j, d.Name, want[j])
			}
		}
	}
}

// Oversized schemas are the root cause of the 162-call incident: required
// fields buried under verbose trailing optionals.
func TestRegistryRejectsOversizedSchema(t *testing.T) {
	reg := NewRegistry()
	props := map[string]any{}
	for i := 0; i < 15; i++ {
		props[string(rune('a'+i))] = map[string]any{"type": "string"}
	}
	err := reg.Register(Tool{
		Def: model.Tool{
			Name:   "cronjob",
			Schema: map[string]any{"type": "object", "properties": props},
		},
		Handle: func(context.Context, json.RawMessage) (string, error) { return "", nil },
	})
	if err == nil {
		t.Fatal("expected a 15-property tool schema to be rejected")
	}
}

func TestRegistryRejectsDuplicates(t *testing.T) {
	reg := NewRegistry()
	tool := echoTool("t", func(context.Context, json.RawMessage) (string, error) { return "", nil })
	if err := reg.Register(tool); err != nil {
		t.Fatalf("first register: %v", err)
	}
	if err := reg.Register(tool); err == nil {
		t.Fatal("expected duplicate registration to fail")
	}
}

func TestUsageAccumulatesAcrossTurns(t *testing.T) {
	reg := NewRegistry()
	reg.MustRegister(echoTool("t", func(context.Context, json.RawMessage) (string, error) {
		return "ok", nil
	}))

	withUsage := func(r *model.Response, in, out, cached int) *model.Response {
		r.Usage = model.Usage{Input: in, Output: out, Cached: cached}
		return r
	}
	p := &scriptedProvider{responses: []*model.Response{
		withUsage(toolResponse("c1", "t", `{"q":"x"}`), 100, 20, 0),
		withUsage(textResponse("done"), 150, 30, 90),
	}}
	p.responses[1].RateLimit = &model.RateLimit{Provider: "fake", RequestsMin: model.RateLimitBucket{Limit: 100, Remaining: 75}}
	l := quietLoop(t, Config{Provider: p, Tools: reg})

	res, err := l.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Usage.Input != 250 || res.Usage.Output != 50 || res.Usage.Cached != 90 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	if res.RateLimit == nil || res.RateLimit.RequestsMin.Remaining != 75 {
		t.Fatalf("rate limit = %+v", res.RateLimit)
	}
}

// fixedClock is a profile-local clock frozen at a known wall-clock time.
func fixedClock(t *testing.T, stamp string) func() time.Time {
	t.Helper()
	// UTC-3: the host runs on UTC and the user does not, which is the whole
	// reason the stamp exists.
	loc := time.FixedZone("", -3*60*60)
	at, err := time.ParseInLocation("2006-01-02 15:04", stamp, loc)
	if err != nil {
		t.Fatalf("parse %q: %v", stamp, err)
	}
	return func() time.Time { return at }
}

// Without a clock the model cannot resolve "finished 10 minutes ago" into a
// start and an end, and its only honest move is to ask the user what time it
// is — while they are holding a phone that displays it.
func TestClockStampsTheIncomingMessage(t *testing.T) {
	p := &scriptedProvider{responses: []*model.Response{textResponse("logged")}}
	l := quietLoop(t, Config{
		Provider: p,
		Tools:    NewRegistry(),
		Clock:    fixedClock(t, "2026-08-04 01:10"),
	})

	if _, err := l.Run(context.Background(), userMsg("65 min cardio, finished 10 min ago")); err != nil {
		t.Fatalf("Run: %v", err)
	}

	sent := p.requests[0].Messages[0].Content
	if !strings.HasPrefix(sent, "[local time: Tue 2026-08-04 01:10 -03:00]\n") {
		t.Fatalf("message not stamped with the local clock:\n%s", sent)
	}
	if !strings.HasSuffix(sent, "65 min cardio, finished 10 min ago") {
		t.Fatalf("stamp did not preserve the user's words:\n%s", sent)
	}
}

// The stamp is committed to history with the message. Rewriting an old turn to
// "now" would both break the prompt cache and destroy the record of when the
// user actually said something.
func TestClockDoesNotRestampEarlierTurns(t *testing.T) {
	p := &scriptedProvider{responses: []*model.Response{textResponse("ok")}}
	l := quietLoop(t, Config{
		Provider: p,
		Tools:    NewRegistry(),
		Clock:    fixedClock(t, "2026-08-04 01:10"),
	})

	history := []model.Message{
		{Role: model.RoleUser, Content: "[local time: Mon 2026-08-03 22:40 -03:00]\nswam 2k"},
		{Role: model.RoleAssistant, Content: "Logged."},
		{Role: model.RoleUser, Content: "and 65 min cardio"},
	}
	if _, err := l.Run(context.Background(), history); err != nil {
		t.Fatalf("Run: %v", err)
	}

	sent := p.requests[0].Messages
	if sent[0].Content != history[0].Content {
		t.Fatalf("earlier turn was rewritten:\n%s", sent[0].Content)
	}
	if !strings.HasPrefix(sent[2].Content, "[local time: Tue 2026-08-04 01:10") {
		t.Fatalf("newest turn not stamped:\n%s", sent[2].Content)
	}
}

// A second Run over the same committed history must not stack stamps, and the
// caller's slice is never mutated behind its back.
func TestClockStampsOnlyOnceAndLeavesCallerHistoryAlone(t *testing.T) {
	p := &scriptedProvider{responses: []*model.Response{textResponse("ok")}}
	l := quietLoop(t, Config{
		Provider: p,
		Tools:    NewRegistry(),
		Clock:    fixedClock(t, "2026-08-04 01:10"),
	})

	history := userMsg("65 min cardio")
	res, err := l.Run(context.Background(), history)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if history[0].Content != "65 min cardio" {
		t.Fatalf("caller history mutated: %q", history[0].Content)
	}

	if _, err := l.Run(context.Background(), res.Messages[:1]); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if got := strings.Count(p.requests[1].Messages[0].Content, "[local time: "); got != 1 {
		t.Fatalf("stamp applied %d times on replay", got)
	}
}

// A loop built without a profile has no timezone to be authoritative about, so
// it invents nothing.
func TestNoClockLeavesTheMessageUntouched(t *testing.T) {
	p := &scriptedProvider{responses: []*model.Response{textResponse("ok")}}
	l := quietLoop(t, Config{Provider: p, Tools: NewRegistry()})

	if _, err := l.Run(context.Background(), userMsg("65 min cardio")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := p.requests[0].Messages[0].Content; got != "65 min cardio" {
		t.Fatalf("message altered without a clock: %q", got)
	}
}

func TestSystemFuncIsConsultedPerRun(t *testing.T) {
	provider := &scriptedProvider{responses: []*model.Response{textResponse("ok")}}
	current := "first"
	loop := quietLoop(t, Config{
		Provider:   provider,
		System:     "static",
		SystemFunc: func() string { return current },
	})
	if _, err := loop.Run(context.Background(), []model.Message{{Role: model.RoleUser, Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	current = "second"
	if _, err := loop.Run(context.Background(), []model.Message{{Role: model.RoleUser, Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if provider.requests[0].System != "first" || provider.requests[1].System != "second" {
		t.Fatalf("system prompts seen: %q, %q", provider.requests[0].System, provider.requests[1].System)
	}
	current = ""
	if _, err := loop.Run(context.Background(), []model.Message{{Role: model.RoleUser, Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if provider.requests[2].System != "static" {
		t.Fatalf("an empty SystemFunc result should fall back to System, got %q", provider.requests[2].System)
	}
}

func TestLoopKeepsOneSessionPerConversation(t *testing.T) {
	provider := &scriptedProvider{responses: []*model.Response{
		toolResponse("1", "echo", `{}`), textResponse("done"), textResponse("again"), textResponse("other"),
	}}
	tools := NewRegistry()
	if err := tools.Register(echoTool("echo", func(context.Context, json.RawMessage) (string, error) { return "ok", nil })); err != nil {
		t.Fatal(err)
	}
	minute := 0
	loop := quietLoop(t, Config{Provider: provider, Tools: tools, Clock: func() time.Time {
		minute++
		return time.Date(2026, 1, 2, 3, minute, 0, 0, time.UTC)
	}})

	first, err := loop.Run(context.Background(), []model.Message{{Role: model.RoleUser, Content: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	next := append(first.Messages, model.Message{Role: model.RoleUser, Content: "and now"})
	if _, err := loop.Run(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if _, err := loop.Run(context.Background(), []model.Message{{Role: model.RoleUser, Content: "something else"}}); err != nil {
		t.Fatal(err)
	}

	ids := make([]string, 0, len(provider.requests))
	for _, request := range provider.requests {
		ids = append(ids, request.SessionID)
	}
	if len(ids) != 4 || ids[0] == "" || ids[0] != ids[1] || ids[0] != ids[2] {
		t.Fatalf("one conversation has several ids: %v", ids)
	}
	if ids[3] == ids[0] {
		t.Fatalf("two conversations share an id: %v", ids)
	}
}

// An answer that hit the limit says so, and an empty one leaves no empty message behind: some providers
// refuse a conversation that has one.
func TestAnAnswerThatWasCutOffSaysSo(t *testing.T) {
	for text, want := range map[string]string{
		"":        "No answer: the model used all 100 tokens it may write while it was still thinking.",
		"Half a ": "Half a\n\n(Cut off here: the answer reached its limit of 100 tokens.)",
		"\n \n":   "No answer: the model used all 100 tokens it may write while it was still thinking.",
	} {
		loop, err := New(Config{Provider: cutOffProvider(text), MaxTokens: 100})
		if err != nil {
			t.Fatal(err)
		}
		result, err := loop.Run(context.Background(), []model.Message{{Role: model.RoleUser, Content: "go"}})
		if err != nil || !result.CutOff || result.Text != want {
			t.Errorf("%q becomes %+v, %v", text, result, err)
			continue
		}
		last := result.Messages[len(result.Messages)-1]
		if strings.TrimSpace(last.Content) == "" || strings.TrimSpace(text) != "" && last.Content != text {
			t.Errorf("%q is remembered as %q", text, last.Content)
		}
	}
}

type cutOffProvider string

func (cutOffProvider) Name() string { return "cut/off" }
func (c cutOffProvider) Complete(context.Context, model.Request) (*model.Response, error) {
	return &model.Response{Text: string(c), StopReason: model.StopLength}, nil
}

// What a tool did stays done when the next request fails. A result without the messages made the agent
// forget it, and the user, who read "something went wrong", said it again.
func TestWhatWasDoneSurvivesAFailure(t *testing.T) {
	ran := 0
	tools := NewRegistry()
	tools.MustRegister(echoTool("exec", func(context.Context, json.RawMessage) (string, error) { ran++; return "OK: 1 row", nil }))
	p := &failingProvider{after: 1, first: toolResponse("a", "exec", `{"q":"x"}`)}
	res, err := quietLoop(t, Config{Provider: p, Tools: tools}).Run(context.Background(), userMsg("log my dinner"))
	if err == nil || ran != 1 {
		t.Fatalf("it ran %d times, %v", ran, err)
	}
	if len(res.Messages) != 3 || res.Messages[2].Role != model.RoleTool || res.Messages[2].Content != "OK: 1 row" {
		t.Errorf("%+v", res.Messages)
	}
}

type failingProvider struct {
	after, calls int
	first        *model.Response
}

func (*failingProvider) Name() string { return "failing" }
func (f *failingProvider) Complete(context.Context, model.Request) (*model.Response, error) {
	if f.calls++; f.calls > f.after {
		return nil, errors.New("all providers failed")
	}
	return f.first, nil
}

// At the token limit the last call is half written, and one whose input had not begun ran with none.
func TestNoCallRunsThatWasCutOff(t *testing.T) {
	ran := 0
	tools := NewRegistry()
	tools.MustRegister(echoTool("write", func(context.Context, json.RawMessage) (string, error) { ran++; return "OK", nil }))
	p := &scriptedProvider{responses: []*model.Response{
		{StopReason: model.StopLength, ToolCalls: []model.ToolCall{
			{ID: "a", Name: "write", Input: json.RawMessage(`{"q":"a long no`)}, {ID: "b", Name: "write", Input: json.RawMessage(`{}`)}}},
		textResponse("shorter now"),
	}}
	res, err := quietLoop(t, Config{Provider: p, Tools: tools, MaxTokens: 77}).Run(context.Background(), userMsg("write it down"))
	if err != nil || ran != 0 || res.Text != "shorter now" {
		t.Fatalf("it ran %d times: %+v, %v", ran, res, err)
	}
	sent := p.requests[1].Messages
	if len(sent) != 4 {
		t.Fatalf("%+v", sent)
	}
	for _, answer := range sent[2:] {
		if answer.Role != model.RoleTool || !strings.Contains(answer.Content, "limit of 77 tokens") {
			t.Errorf("%+v", answer)
		}
	}
	if _, err := json.Marshal(sent); err != nil {
		t.Errorf("no provider can be sent this history: %v", err)
	}
}

// DeepSeek refuses a request in which the result of a tool has no content.
func TestAnEmptyResultIsNamed(t *testing.T) {
	tools := NewRegistry()
	tools.MustRegister(echoTool("read_file", func(context.Context, json.RawMessage) (string, error) { return "\n", nil }))
	p := &scriptedProvider{responses: []*model.Response{toolResponse("a", "read_file", `{"q":"x"}`), textResponse("it is empty")}}
	if _, err := quietLoop(t, Config{Provider: p, Tools: tools}).Run(context.Background(), userMsg("read it")); err != nil {
		t.Fatal(err)
	}
	if got := p.requests[1].Messages[2].Content; got != "(empty)" {
		t.Errorf("%q", got)
	}
}

// After the guardrail the conversation goes on, so every call in it needs its result.
func TestTheGuardrailLeavesAWholeHistory(t *testing.T) {
	tools := NewRegistry()
	tools.MustRegister(echoTool("query", func(context.Context, json.RawMessage) (string, error) { return "", errors.New("no such column") }))
	two := &model.Response{StopReason: model.StopToolUse, ToolCalls: []model.ToolCall{
		{ID: "a", Name: "query", Input: json.RawMessage(`{"q":"x"}`)}, {ID: "b", Name: "query", Input: json.RawMessage(`{"q":"x"}`)}}}
	res, err := quietLoop(t, Config{Provider: &scriptedProvider{responses: []*model.Response{two}}, Tools: tools}).Run(context.Background(), userMsg("go"))
	if !errors.Is(err, ErrGuardrail) {
		t.Fatal(err)
	}
	calls, results := 0, 0
	for _, message := range res.Messages {
		calls += len(message.ToolCalls)
		if message.Role == model.RoleTool {
			results++
		}
	}
	if calls == 0 || calls != results {
		t.Errorf("%d calls and %d results", calls, results)
	}
}

func TestATimeIsStampedOnce(t *testing.T) {
	at := time.Date(2026, 12, 27, 9, 30, 0, 0, time.UTC)
	once := StampTime("finished 10 minutes ago", at)
	if once != "[local time: Sun 2026-12-27 09:30 +00:00]\nfinished 10 minutes ago" || StampTime(once, at.Add(time.Hour)) != once {
		t.Errorf("%q", once)
	}
}
