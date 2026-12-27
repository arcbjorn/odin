package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// events is what a provider sends, one piece after the other.
func events(t *testing.T, pause time.Duration, pieces ...string) (*httptest.Server, *map[string]any) {
	t.Helper()
	asked := &map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(asked)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		for _, piece := range pieces {
			fmt.Fprintf(w, "%s\n\n", piece)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(pause):
			}
		}
	}))
	t.Cleanup(server.Close)
	return server, asked
}

func streamed(t *testing.T, silence time.Duration, server *httptest.Server) (*Response, error) {
	t.Helper()
	provider := NewOpenAI(OpenAIConfig{Provider: "p", Model: "m", BaseURL: server.URL, Tokens: StaticToken("t"), Timeout: silence})
	return provider.Complete(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "go"}}, MaxTokens: 16000})
}

const (
	thinks = `data: {"choices":[{"index":0,"finish_reason":null,"delta":{"role":"assistant","content":null,"reasoning_content":"17"}}]}`
	more   = `data: {"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":" times"}}]}`
	says   = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"39"}}]}`
	ends   = `data: {"choices":[{"index":0,"finish_reason":"stop","delta":{"role":"assistant","content":"1"}}],"usage":{"prompt_tokens":27,"completion_tokens":36,"prompt_tokens_details":{"cached_tokens":5}}}`
	done   = `data: [DONE]`
)

// As GLM and DeepSeek send it: first what they think, then what they say, and the usage at the end.
func TestAStreamBecomesOneAnswer(t *testing.T) {
	server, asked := events(t, 0, thinks, more, says, ends, done)
	response, err := streamed(t, 0, server)
	if err != nil {
		t.Fatal(err)
	}
	if response.Text != "391" || response.StopReason != StopEndTurn || response.Usage != (Usage{Input: 27, Output: 36, Cached: 5}) {
		t.Errorf("%+v", response)
	}
	if response.ProviderState == nil || !strings.Contains(string(response.ProviderState.Data), `"reasoning_content":"17 times"`) {
		t.Errorf("what it thought is lost: %+v", response.ProviderState)
	}
	options, _ := (*asked)["stream_options"].(map[string]any)
	if (*asked)["stream"] != true || options["include_usage"] != true {
		t.Errorf("it asks for %v", *asked)
	}
}

func TestToolCallsInAStream(t *testing.T) {
	call := func(text string) string {
		return `data: {"choices":[{"delta":{"tool_calls":[` + text + `]}}]}`
	}
	end := `data: {"choices":[{"finish_reason":"tool_calls","delta":{}}]}`
	for name, pieces := range map[string][]string{
		"with an index": {
			call(`{"index":0,"id":"a","type":"function","function":{"name":"query","arguments":"{\"q\""}}`),
			call(`{"index":1,"id":"b","type":"function","function":{"name":"shell","arguments":""}}`),
			call(`{"index":0,"type":"function","function":{"arguments":":1}"}}`), end},
		"one after the other": {
			call(`{"id":"a","function":{"name":"query","arguments":"{\"q\""}}`), call(`{"function":{"arguments":":1}"}}`),
			call(`{"id":"b","function":{"name":"shell"}}`), end},
	} {
		server, _ := events(t, 0, pieces...)
		response, err := streamed(t, 0, server)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		calls := response.ToolCalls
		if len(calls) != 2 || response.StopReason != StopToolUse || calls[0].ID != "a" || calls[0].Name != "query" || string(calls[0].Input) != `{"q":1}` ||
			calls[1].ID != "b" || calls[1].Name != "shell" || string(calls[1].Input) != "{}" {
			t.Errorf("%s: %+v", name, calls)
		}
	}
}

// What a provider wants back with the next request comes in as many pieces as there are tokens.
func TestDetailsOfThinkingAreJoined(t *testing.T) {
	detail := func(text string) string {
		return `data: {"choices":[{"delta":{"reasoning_details":[` + text + `]}}]}`
	}
	server, _ := events(t, 0, detail(`{"type":"reasoning.text","index":0,"text":"a","signature":null}`), detail(`{"type":"reasoning.text","index":0,"text":"b","signature":"s"}`),
		detail(`{"type":"reasoning.encrypted","index":1,"data":"x"}`), ends)
	response, err := streamed(t, 0, server)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Details []map[string]any `json:"reasoning_details"`
	}
	if err := json.Unmarshal(response.ProviderState.Data, &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Details) != 2 || state.Details[0]["text"] != "ab" || state.Details[0]["signature"] != "s" || state.Details[1]["data"] != "x" {
		t.Errorf("%v", state.Details)
	}
}

// Half an answer is none, and the next provider can still give a whole one.
func TestABrokenStreamIsAFailure(t *testing.T) {
	for name, pieces := range map[string][]string{
		"it ends early":  {thinks, says},
		"nothing at all": {},
		"no json":        {says, `data: {"choices":[`, done},
		"an error":       {says, `data: {"error":{"message":"overloaded"}}`, done},
	} {
		server, _ := events(t, 0, pieces...)
		response, err := streamed(t, 0, server)
		var failure *Error
		if !errors.As(err, &failure) || !failure.Retryable() {
			t.Errorf("%s: %+v, %v", name, response, err)
		}
	}
}

// A long answer is fine, silence is not. A comment is silence too: providers send them to those who wait.
func TestOnlySilenceEndsAnAnswer(t *testing.T) {
	const silence = 300 * time.Millisecond
	long := make([]string, 12)
	for i := range long {
		long[i] = says
	}
	server, _ := events(t, silence/5, append(long, ends)...)
	begin := time.Now()
	if response, err := streamed(t, silence, server); err != nil || len(response.Text) != 25 {
		t.Errorf("%+v, %v", response, err)
	}
	if took := time.Since(begin); took < 2*silence {
		t.Fatalf("it took %s, which proves nothing", took)
	}

	waits := make([]string, 200)
	for i := range waits {
		waits[i] = ": keep-alive"
	}
	for name, pieces := range map[string][]string{"from the beginning": waits, "in the middle": append([]string{thinks}, waits...)} {
		server, _ := events(t, silence/10, pieces...)
		begin := time.Now()
		_, err := streamed(t, silence, server)
		var failure *Error
		if !errors.As(err, &failure) || !failure.Retryable() || !strings.Contains(failure.Message, "nothing came for") {
			t.Errorf("%s: %v", name, err)
		}
		if took := time.Since(begin); took > 5*silence {
			t.Errorf("%s: it took %s to notice", name, took)
		}
	}

	// Nor does one that never answers at all hold up a turn.
	mute := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(mute.Close)
	begin = time.Now()
	if _, err := streamed(t, silence, mute); err == nil || !strings.Contains(err.Error(), "nothing came for") || time.Since(begin) > 5*silence {
		t.Errorf("after %s: %v", time.Since(begin), err)
	}
}

// An answer that has ended is a whole one, whatever happens to the connection after it.
func TestWhatComesAfterTheEndDoesNotMatter(t *testing.T) {
	stays := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}
	breaks := func(w http.ResponseWriter, _ *http.Request) { panic(http.ErrAbortHandler) }
	for name, test := range map[string]struct {
		kind, body string
		then       func(http.ResponseWriter, *http.Request)
		fails      bool
	}{
		"the connection stays open": {"text/event-stream", ends + "\n\n" + done + "\n\n", stays, false},
		"it breaks after the end":   {"text/event-stream", ends + "\n\n" + done + "\n\n", breaks, false},
		"it breaks before [DONE]":   {"text/event-stream", ends + "\n\n", breaks, false},
		"it breaks in the middle":   {"text/event-stream", says + "\n\n", breaks, true},
		"a stream without a type":   {"", ends + "\n\n" + done + "\n\n", nil, false},
		"a stream called json":      {"application/json", ": wait\n\n" + ends + "\n\n" + done + "\n\n", nil, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header()["Content-Type"] = []string{test.kind}
			fmt.Fprint(w, test.body)
			w.(http.Flusher).Flush()
			if test.then != nil {
				test.then(w, r)
			}
		}))
		t.Cleanup(server.Close)
		begin := time.Now()
		response, err := streamed(t, 2*time.Second, server)
		if (err != nil) != test.fails || (err == nil && response.Text != "1") {
			t.Errorf("%s: %+v, %v", name, response, err)
		}
		if took := time.Since(begin); took > time.Second {
			t.Errorf("%s: it took %s", name, took)
		}
	}
}
