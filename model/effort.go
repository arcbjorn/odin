package model

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
)

// effortState decides the reasoning hint a transport actually sends.
//
// Three inputs, in order: a provider that has switched the hint off entirely
// (drop_effort), the provider's own configured level, and the profile-wide
// default carried on the request. The per-provider level exists because one
// value cannot fit a chain whose members are different model families — and
// because /model can now move a conversation onto a model the profile default
// was never chosen for.
//
// rejected is the safety net for exactly that case. A model that answers a
// reasoning hint with HTTP 400 would otherwise refuse every turn, and a provider
// that works would never be used. So the call is repeated without the hint, and
// when that helps, the hint stays off for this transport.
type effortState struct {
	provider string
	// configured is the per-provider level from config.toml. Empty defers to
	// the profile-wide default on the request.
	configured string
	// disabled is drop_effort: never send a hint, do not probe for one.
	disabled bool
	log      *slog.Logger

	rejected atomic.Bool
}

func newEffortState(provider, configured string, disabled bool, log *slog.Logger) effortState {
	if log == nil {
		log = slog.Default()
	}
	return effortState{provider: provider, configured: configured, disabled: disabled, log: log}
}

// resolve returns the level to send, given the request's default.
func (e *effortState) resolve(requested string) string {
	if e.disabled || e.rejected.Load() {
		return ""
	}
	if e.configured != "" {
		return e.configured
	}
	return requested
}

// run makes the call with the hint, and once more without it if the model refuses the hint.
func (e *effortState) run(requested string, call func(effort string) (*Response, error)) (*Response, error) {
	effort := e.resolve(requested)
	resp, err := call(effort)
	if err == nil || effort == "" || !effortRejected(err) {
		return resp, err
	}
	resp, without := call("")
	if without != nil {
		// The hint was not the reason, or not the only one. Dropping it for good would make every
		// later answer worse, and nobody would know why.
		return nil, without
	}
	if !e.rejected.Swap(true) {
		e.log.Warn("model rejected the reasoning effort hint; dropping it for this provider",
			"provider", e.provider, "error", err)
	}
	return resp, nil
}

// effortRejected reports whether a failure is a provider refusing the
// reasoning hint rather than a genuinely malformed request. Only a 400
// qualifies: any other status is either retryable elsewhere or unrelated.
func effortRejected(err error) bool {
	var perr *Error
	if !errors.As(err, &perr) || perr.Status != http.StatusBadRequest {
		return false
	}
	msg := strings.ToLower(perr.Message)
	if strings.Contains(msg, "reasoning_content") {
		return false // a part of the history that some providers want back
	}
	for _, marker := range []string{"reasoning_effort", "reasoning effort", "effort", "thinking", "reasoning"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}
