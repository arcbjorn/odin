package model

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Chain tries providers in order until one succeeds.
//
// It always restarts from the primary so recovered providers are retried.
//
// A provider that failed is asked last for a cooldown, so a known-dead primary
// doesn't burn a timeout on every single turn. It is still asked when nobody else
// answers: a short outage that all of them share must not silence the agent for as
// long as the cooldown.
//
// When all of them fail and that may pass, as while a gateway in front of them
// restarts, the round is repeated after a pause. The conversation is kept, so
// nothing that a tool already did is done again.
type Chain struct {
	providers []Provider
	log       *slog.Logger
	cooldown  time.Duration
	pauses    []time.Duration // before each further round

	mu     sync.Mutex
	health map[string]time.Time // provider name -> asked last until
}

// ChainConfig configures a fallback chain.
type ChainConfig struct {
	Providers []Provider
	Logger    *slog.Logger
	// Cooldown is how long to ask a provider last after a retryable failure.
	// Defaults to 5 minutes.
	Cooldown time.Duration
}

// NewChain builds a fallback chain. Order matters: providers[0] is the primary.
func NewChain(cfg ChainConfig) (*Chain, error) {
	if len(cfg.Providers) == 0 {
		return nil, errors.New("chain needs at least one provider")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	cooldown := cfg.Cooldown
	if cooldown == 0 {
		cooldown = 5 * time.Minute
	}
	return &Chain{
		providers: cfg.Providers,
		log:       log,
		cooldown:  cooldown,
		pauses:    []time.Duration{5 * time.Second, 20 * time.Second},
		health:    make(map[string]time.Time),
	}, nil
}

func (c *Chain) Name() string {
	names := make([]string, len(c.providers))
	for i, p := range c.providers {
		names[i] = p.Name()
	}
	return strings.Join(names, " -> ")
}

// Providers returns the configured providers in fallback order.
func (c *Chain) Providers() []Provider {
	return append([]Provider(nil), c.providers...)
}

// patience is how old a request may be for another round. One that failed after minutes
// has made somebody wait long enough.
const patience = 45 * time.Second

// Complete tries each provider in order, starting from the primary every call.
func (c *Chain) Complete(ctx context.Context, req Request) (*Response, error) {
	begin := time.Now()
	for round := 0; ; round++ {
		resp, passing, err := c.round(ctx, req)
		if err == nil || !passing || round == len(c.pauses) || ctx.Err() != nil || time.Since(begin) > patience {
			return resp, err
		}
		c.log.Warn("no provider answered, trying again", "in", c.pauses[round])
		select {
		case <-time.After(c.pauses[round]):
		case <-ctx.Done():
			return nil, err
		}
	}
}

// round asks every provider once. passing says that one of the failures may be over soon.
func (c *Chain) round(ctx context.Context, req Request) (resp *Response, passing bool, err error) {
	var ready, cooling []int
	for i, p := range c.providers {
		if c.cooling(p.Name()) {
			cooling = append(cooling, i)
		} else {
			ready = append(ready, i)
		}
	}

	var errs []error
	for _, i := range append(ready, cooling...) {
		p := c.providers[i]
		resp, err := p.Complete(ctx, req)
		if err == nil {
			if i > 0 {
				// Surface when work is served by a fallback.
				c.log.Warn("served by fallback provider", "provider", p.Name(), "primary", c.providers[0].Name())
			}
			c.markHealthy(p.Name())
			return resp, false, nil
		}

		errs = append(errs, err)

		// The caller gave up (timeout, shutdown). Don't burn the rest of the
		// chain on a context that's already dead.
		if ctx.Err() != nil {
			return nil, false, fmt.Errorf("context ended during %s: %w", p.Name(), ctx.Err())
		}

		var failed *Error
		if errors.As(err, &failed) && !failed.Retryable() {
			// Often enough it is not the request: a model name that was retired, a
			// history that only this provider refuses. The provider is fine for the
			// next conversation, so it does not cool down.
			c.log.Error("provider refused the request, trying next",
				"provider", p.Name(), "status", failed.Status, "message", failed.Message)
			continue
		}
		passing = passing || failed == nil || failed.passing()
		c.markUnhealthy(p.Name())
		c.log.Warn("provider failed, trying next", "provider", p.Name(), "error", err)
	}

	if len(errs) == 1 {
		return nil, passing, errs[0]
	}
	return nil, passing, fmt.Errorf("all %d providers failed: %w", len(c.providers), errors.Join(errs...))
}

func (c *Chain) cooling(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.health[name]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(c.health, name)
		return false
	}
	return true
}

func (c *Chain) markUnhealthy(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.health[name] = time.Now().Add(c.cooldown)
}

func (c *Chain) markHealthy(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.health, name)
}

// Status reports provider cooldowns for `odin status`.
func (c *Chain) Status() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]string, len(c.providers))
	now := time.Now()
	for _, p := range c.providers {
		if until, ok := c.health[p.Name()]; ok && now.Before(until) {
			out[p.Name()] = fmt.Sprintf("cooldown %s", until.Sub(now).Round(time.Second))
			continue
		}
		out[p.Name()] = "ok"
	}
	return out
}
