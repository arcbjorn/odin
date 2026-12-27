package model

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

type fakeProvider struct {
	name  string
	err   error
	calls int
	// answersFrom is the first call that gets an answer in spite of err.
	answersFrom int
}

func (f *fakeProvider) Name() string { return f.name }

func (f *fakeProvider) Complete(context.Context, Request) (*Response, error) {
	f.calls++
	if f.err != nil && (f.answersFrom == 0 || f.calls < f.answersFrom) {
		return nil, f.err
	}
	return &Response{Text: "ok", Provider: f.name, StopReason: StopEndTurn}, nil
}

func quietChain(t *testing.T, providers ...Provider) *Chain {
	t.Helper()
	c, err := NewChain(ChainConfig{
		Providers: providers,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}
	c.pauses = nil
	return c
}

// The 2026-07-14 scenario: primary 403s "out of credits" on every turn and the
// first fallback must pick up the work immediately.
func TestChainFailsOverOnOutOfCredits(t *testing.T) {
	primary := &fakeProvider{name: "grok", err: &Error{Provider: "grok", Status: 403, Message: "out of credits"}}
	backup := &fakeProvider{name: "glm"}

	resp, err := quietChain(t, primary, backup).Complete(context.Background(), Request{})
	if err != nil {
		t.Fatalf("expected failover to succeed, got %v", err)
	}
	if resp.Provider != "glm" {
		t.Fatalf("expected glm to serve, got %q", resp.Provider)
	}
	if primary.calls != 1 || backup.calls != 1 {
		t.Fatalf("expected one call each, got primary=%d backup=%d", primary.calls, backup.calls)
	}
}

// A provider retires a model, or refuses a history that the others accept. That was the end of every
// chat and every job, with a fallback that worked.
func TestChainAsksTheNextAfterARefusal(t *testing.T) {
	for _, status := range []int{400, 404, 413, 422} {
		primary := &fakeProvider{name: "grok", err: &Error{Provider: "grok", Status: status, Message: "model not found"}}
		backup := &fakeProvider{name: "glm"}
		chain := quietChain(t, primary, backup)
		for range 2 {
			if response, err := chain.Complete(context.Background(), Request{}); err != nil || response.Provider != "glm" {
				t.Fatalf("http %d: %+v, %v", status, response, err)
			}
		}
		// What it refuses is one request. The next conversation may be fine.
		if primary.calls != 2 || chain.Status()["grok"] != "ok" {
			t.Errorf("http %d: asked %d times, and it is %q", status, primary.calls, chain.Status()["grok"])
		}
	}
}

// For five minutes after an outage nobody was asked, and the error had no reason in it.
func TestChainAsksThoseThatCoolDownWhenNobodyElseAnswers(t *testing.T) {
	a := &fakeProvider{name: "a", err: &Error{Provider: "a", Status: 503, Message: "gateway is down"}}
	b := &fakeProvider{name: "b", err: &Error{Provider: "b", Status: 429, Message: "limit reached"}}
	chain := quietChain(t, a, b)
	for range 2 {
		_, err := chain.Complete(context.Background(), Request{})
		if err == nil || !strings.Contains(err.Error(), "gateway is down") || !strings.Contains(err.Error(), "limit reached") {
			t.Fatalf("%v", err)
		}
	}
	a.err = nil
	if response, err := chain.Complete(context.Background(), Request{}); err != nil || response.Provider != "a" {
		t.Fatalf("it works again, and nobody noticed: %+v, %v", response, err)
	}
}

// A gateway that restarts is gone for seconds. The conversation waits for it.
func TestChainWaitsForAShortOutage(t *testing.T) {
	down := &Error{Provider: "a", Status: 503, Message: "connection refused"}
	for name, test := range map[string]struct {
		err        error
		calls      int
		thenAnswer bool
	}{
		"it comes back":      {err: down, calls: 2, thenAnswer: true},
		"it stays away":      {err: down, calls: 3},
		"a limit is reached": {err: &Error{Status: 429}, calls: 1},
		"a refusal":          {err: &Error{Status: 400}, calls: 1},
	} {
		provider := &fakeProvider{name: "a", err: test.err}
		if test.thenAnswer {
			provider.answersFrom = 2
		}
		chain := quietChain(t, provider)
		chain.pauses = []time.Duration{time.Millisecond, time.Millisecond}
		_, err := chain.Complete(context.Background(), Request{})
		if provider.calls != test.calls || (err == nil) != test.thenAnswer {
			t.Errorf("%s: asked %d times, %v", name, provider.calls, err)
		}
	}

	// Somebody who gives up is not held.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	chain := quietChain(t, &fakeProvider{name: "a", err: down})
	chain.pauses = []time.Duration{time.Hour}
	if _, err := chain.Complete(ctx, Request{}); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("%v", err)
	}
}

// The chain must restart from the primary each call. Sticking on a fallback is
// how a recovered primary goes unused and daily work silently stays on a
// weaker model.
func TestChainRetriesPrimaryAfterCooldown(t *testing.T) {
	primary := &fakeProvider{name: "grok", err: &Error{Provider: "grok", Status: 503, Message: "down"}}
	backup := &fakeProvider{name: "glm"}

	c := quietChain(t, primary, backup)
	c.cooldown = time.Millisecond

	ctx := context.Background()
	if _, err := c.Complete(ctx, Request{}); err != nil {
		t.Fatalf("first call: %v", err)
	}

	primary.err = nil // primary recovers
	time.Sleep(5 * time.Millisecond)

	resp, err := c.Complete(ctx, Request{})
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if resp.Provider != "grok" {
		t.Fatalf("expected primary to be retried after cooldown, got %q", resp.Provider)
	}
}

// While a provider is cooling down it must be skipped, so a known-dead primary
// doesn't burn a full timeout on every turn.
func TestChainSkipsProviderInCooldown(t *testing.T) {
	primary := &fakeProvider{name: "grok", err: &Error{Provider: "grok", Status: 429, Message: "rate limited"}}
	backup := &fakeProvider{name: "glm"}

	c := quietChain(t, primary, backup)
	c.cooldown = time.Hour

	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := c.Complete(ctx, Request{}); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if primary.calls != 1 {
		t.Fatalf("expected primary tried once then skipped, got %d calls", primary.calls)
	}
	if backup.calls != 3 {
		t.Fatalf("expected backup to serve all 3, got %d", backup.calls)
	}
	if got := c.Status()["grok"]; got == "ok" {
		t.Fatal("expected grok to report cooldown in Status()")
	}
}

func TestChainReportsAllFailures(t *testing.T) {
	a := &fakeProvider{name: "a", err: &Error{Provider: "a", Status: 500, Message: "boom"}}
	b := &fakeProvider{name: "b", err: &Error{Provider: "b", Status: 503, Message: "down"}}

	if _, err := quietChain(t, a, b).Complete(context.Background(), Request{}); err == nil {
		t.Fatal("expected error when every provider fails")
	}
}

func TestRetryableClassification(t *testing.T) {
	cases := map[int]bool{
		400: false, // our bug
		401: true,  // expired token, another provider may work
		403: true,  // out of credits / region block
		429: true,
		500: true,
		503: true,
	}
	for status, want := range cases {
		if got := (&Error{Status: status}).Retryable(); got != want {
			t.Errorf("status %d: Retryable() = %v, want %v", status, got, want)
		}
	}
}
