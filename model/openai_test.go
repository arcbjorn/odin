package model

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestOpenAIReplaysReasoningContent(t *testing.T) {
	provider := NewOpenAI(OpenAIConfig{
		Provider: "opencode-go", Model: "kimi-k3", BaseURL: "https://opencode.test/v1",
		Tokens: StaticToken("token"),
	})
	call := 0
	provider.http = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		call++
		var body struct {
			Messages []map[string]json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if call == 2 {
			found := false
			for _, message := range body.Messages {
				if got, ok := message["reasoning_content"]; ok && string(got) == `"opaque thinking"` {
					found = true
				}
			}
			if !found {
				t.Fatalf("reasoning_content was not replayed: %#v", body.Messages)
			}
			return jsonResponse(http.StatusOK, `{"choices":[{"message":{"content":"done"},"finish_reason":"stop"}]}`), nil
		}
		return jsonResponse(http.StatusOK, `{
			"choices":[{"message":{"content":"","reasoning_content":"opaque thinking","tool_calls":[{"id":"c1","type":"function","function":{"name":"query","arguments":"{}"}}]},"finish_reason":"tool_calls"}]
		}`), nil
	})}

	first, err := provider.Complete(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: "go"}}, Effort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.ProviderState == nil || !strings.Contains(string(first.ProviderState.Data), "opaque thinking") {
		t.Fatalf("provider state = %#v", first.ProviderState)
	}
	_, err = provider.Complete(context.Background(), Request{
		Messages: []Message{
			{Role: RoleUser, Content: "go"},
			{Role: RoleAssistant, ToolCalls: first.ToolCalls, ProviderState: first.ProviderState},
			{Role: RoleTool, ToolCallID: "c1", Content: "ok"},
		},
		Effort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOpenAISendsConfiguredHeaders(t *testing.T) {
	provider := NewOpenAI(OpenAIConfig{
		Provider: "grok", Model: "grok-build", BaseURL: "https://grok.test/v1",
		Tokens: StaticToken("token"), DropEffort: true,
		Headers: map[string]string{
			"X-XAI-Token-Auth":      "xai-grok-cli",
			"x-grok-model-override": "grok-build",
		},
	})
	provider.http = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("X-XAI-Token-Auth") != "xai-grok-cli" || req.Header.Get("x-grok-model-override") != "grok-build" {
			t.Fatalf("headers = %#v", req.Header)
		}
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if _, exists := body["reasoning_effort"]; exists {
			t.Fatalf("Grok Build request included reasoning_effort: %#v", body)
		}
		return jsonResponse(http.StatusOK, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`), nil
	})}

	response, err := provider.Complete(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: "hello"}}, Effort: "high",
	})
	if err != nil || response.Text != "ok" {
		t.Fatalf("response=%+v err=%v", response, err)
	}
}

// Each of these passed as a good answer: a chat stayed silent, and a job had "nothing to say".
func TestAnAnswerWithNothingInItIsAFailure(t *testing.T) {
	for name, body := range map[string]string{
		"nothing":            `{"choices":[{"message":{"content":""},"finish_reason":"stop"}]}`,
		"only blanks":        `{"choices":[{"message":{"content":" \n"},"finish_reason":"stop"}]}`,
		"only thoughts":      `{"choices":[{"message":{"content":"","reasoning_content":"hm"},"finish_reason":"stop"}]}`,
		"it ran out":         `{"choices":[{"message":{"content":"First of"},"finish_reason":"insufficient_system_resource"}]}`,
		"it was filtered":    `{"choices":[{"message":{"content":""},"finish_reason":"content_filter"}]}`,
		"a page of a proxy":  `<html>sign in</html>`,
		"nothing whatsoever": ``,
	} {
		provider := NewOpenAI(OpenAIConfig{Provider: "p", Model: "m", BaseURL: "https://p.test", Tokens: StaticToken("t")})
		provider.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, body), nil
		})}
		response, err := provider.Complete(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "go"}}})
		var failed *Error
		if !errors.As(err, &failed) || !failed.Retryable() {
			t.Errorf("%s: %+v, %v", name, response, err)
		}
	}
}

// At the token limit an empty answer has a reason, and half a call must not look like a whole one.
func TestTheTokenLimitIsKept(t *testing.T) {
	for name, body := range map[string]string{
		"no answer":   `{"choices":[{"message":{"content":""},"finish_reason":"length"}]}`,
		"half a call": `{"choices":[{"message":{"tool_calls":[{"id":"a","function":{"name":"exec","arguments":"{\"sql\":\"INS"}}]},"finish_reason":"length"}]}`,
	} {
		provider := NewOpenAI(OpenAIConfig{Provider: "p", Model: "m", BaseURL: "https://p.test", Tokens: StaticToken("t")})
		provider.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, body), nil
		})}
		response, err := provider.Complete(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "go"}}})
		if err != nil || response.StopReason != StopLength {
			t.Errorf("%s: %+v, %v", name, response, err)
		}
	}
}

// DeepSeek refuses a history in which a message with a tool call has no reasoning_content. Another model,
// which had taken over for some turns, does not write one.
func TestDeepSeekGetsAReasoningForEveryCall(t *testing.T) {
	history := []Message{
		{Role: RoleUser, Content: "go"},
		{Role: RoleAssistant, Content: "Let me look.", ToolCalls: []ToolCall{{ID: "a", Name: "query", Input: json.RawMessage(`{}`)}},
			ProviderState: &ProviderState{Provider: "other", Kind: "chat_reasoning", Data: json.RawMessage(`{"reasoning_content":"secret of another"}`)}},
		{Role: RoleTool, ToolCallID: "a", Content: "1"},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "b", Name: "query", Input: json.RawMessage(`{}`)}},
			ProviderState: &ProviderState{Provider: "p", Kind: "chat_reasoning", Data: json.RawMessage(`{"reasoning_content":"its own"}`)}},
		{Role: RoleTool, ToolCallID: "b", Content: "2"},
		{Role: RoleAssistant, Content: "Two."},
	}
	for model, want := range map[string][]string{"deepseek-v4-pro": {`""`, `"its own"`, ""}, "glm-5.4": {"", `"its own"`, ""}} {
		var got []string
		provider := NewOpenAI(OpenAIConfig{Provider: "p", Model: model, BaseURL: "https://p.test", Tokens: StaticToken("t")})
		provider.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body struct {
				Messages []struct {
					Role             string          `json:"role"`
					ReasoningContent json.RawMessage `json:"reasoning_content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			for _, message := range body.Messages {
				if message.Role == RoleAssistant {
					got = append(got, string(message.ReasoningContent))
				}
			}
			return jsonResponse(http.StatusOK, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`), nil
		})}
		if _, err := provider.Complete(context.Background(), Request{Messages: history}); err != nil {
			t.Fatal(err)
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s gets %q, want %q", model, got, want)
		}
	}
}
