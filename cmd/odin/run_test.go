package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/arcbjorn/odin/agent"
	"github.com/arcbjorn/odin/model"
	"github.com/arcbjorn/odin/profile"
	"github.com/arcbjorn/odin/sched"
)

type cannedProvider struct{ response model.Response }

func (cannedProvider) Name() string { return "canned/one" }
func (c cannedProvider) Complete(context.Context, model.Request) (*model.Response, error) {
	response := c.response
	return &response, nil
}

// A job whose answer was cut off, or that failed, looked like one that had nothing to say.
func TestAJobIsNotSilentByMistake(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	of := func(response model.Response) func(context.Context) (string, error) {
		loop, err := agent.New(agent.Config{Provider: cannedProvider{response}, MaxTokens: 16000})
		if err != nil {
			t.Fatal(err)
		}
		return func(ctx context.Context) (string, error) {
			return runJob(ctx, &profile.Runtime{Loop: loop}, sched.Job{Name: "Weekly debrief", Prompt: "go"})
		}
	}
	long := errors.New("all 2 providers failed:\n" + strings.Repeat("x", 1000))
	for name, test := range map[string]struct {
		run         func(context.Context) (string, error)
		says, never string
		fails       bool
	}{
		"an answer":            {run: of(model.Response{Text: "All fine."}), says: "All fine.", never: "Weekly"},
		"nothing to say":       {run: of(model.Response{Text: "NO_REPLY"})},
		"cut off while silent": {run: of(model.Response{Text: "NO_REPLY", StopReason: model.StopLength})},
		"no answer":            {run: of(model.Response{StopReason: model.StopLength}), says: "Weekly debrief: No answer: the model used all 16000 tokens"},
		"half an answer":       {run: of(model.Response{Text: "First of", StopReason: model.StopLength}), says: "Weekly debrief: First of\n\n(Cut off here"},
		"a failure":            {run: func(context.Context) (string, error) { return "", long }, says: "Weekly debrief failed: all 2 providers failed: xxx", fails: true},
	} {
		var sent []string
		err := deliver(t.Context(), log, "Weekly debrief", test.run, func(_ context.Context, text string) error { sent = append(sent, text); return nil })
		if (err != nil) != test.fails {
			t.Errorf("%s: %v", name, err)
		}
		switch {
		case test.says == "" && len(sent) > 0:
			t.Errorf("%s: it says %q", name, sent)
		case test.says != "" && (len(sent) != 1 || !strings.HasPrefix(sent[0], test.says) || len([]rune(sent[0])) > 400):
			t.Errorf("%s: it says %q, want %q", name, sent, test.says)
		case test.never != "" && strings.Contains(sent[0], test.never):
			t.Errorf("%s: it says %q", name, sent)
		}
	}

	// The program stops, which is no failure of the job.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := deliver(ctx, log, "Weekly debrief", func(ctx context.Context) (string, error) { return "", ctx.Err() },
		func(context.Context, string) error { t.Error("it reports its own end"); return nil })
	if err == nil {
		t.Error("the run counts as a good one")
	}
	if err := deliver(t.Context(), log, "Weekly debrief", func(context.Context) (string, error) { return "", long }, nil); err == nil {
		t.Error("without a gateway a failure is lost")
	}
}
