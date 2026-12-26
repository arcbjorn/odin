package model

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSessionIDStaysWithAConversation(t *testing.T) {
	first := Message{Role: RoleUser, Content: "how did I sleep"}
	id := SessionID([]Message{first})
	grown := SessionID([]Message{first, {Role: RoleAssistant, Content: "well"}, {Role: RoleUser, Content: "and yesterday"}})
	if id == "" || id != grown {
		t.Fatalf("the id changed while the conversation grew: %q, then %q", id, grown)
	}
	if other := SessionID([]Message{{Role: RoleUser, Content: "how did I train"}}); other == id {
		t.Fatal("two conversations have one id")
	}
	if strings.Contains(id, "sleep") || len(id) != 32 {
		t.Fatalf("the id says something about the conversation: %q", id)
	}
	if SessionID(nil) != "" {
		t.Fatal("no conversation has an id")
	}
}

func TestSessionHeaderGoesOnlyWhereItIsAskedFor(t *testing.T) {
	request := Request{Messages: []Message{{Role: RoleUser, Content: "hello"}}, MaxTokens: 10}
	for name, build := range map[string]func(url, header string) Provider{
		"chat completions": func(url, header string) Provider {
			return NewOpenAI(OpenAIConfig{Provider: "p", Model: "m", BaseURL: url, Tokens: StaticToken("k"),
				SessionHeader: header, Headers: map[string]string{"User-Agent": "odin/1.0"}})
		},
		"messages": func(url, header string) Provider {
			return NewAnthropic(AnthropicConfig{Provider: "p", Model: "m", BaseURL: url, Tokens: StaticToken("k"),
				SessionHeader: header, UserAgent: "odin/1.0"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got []http.Header
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = append(got, r.Header.Clone())
				if strings.HasSuffix(r.URL.Path, "/messages") {
					_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn"}`))
					return
				}
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}]}`))
			}))
			defer server.Close()

			with := request
			with.SessionID = "abc"
			for _, call := range []struct {
				header  string
				request Request
			}{{"x-session", with}, {"x-session", request}, {"", with}} {
				if _, err := build(server.URL, call.header).Complete(context.Background(), call.request); err != nil {
					t.Fatal(err)
				}
			}
			if got[0].Get("x-session") != "abc" || got[0].Get("User-Agent") != "odin/1.0" {
				t.Fatalf("the provider that asks got %v", got[0])
			}
			// Without the agent loop nobody set an id. The provider refuses a request without.
			if got[1].Get("x-session") == "" {
				t.Fatal("a request made without the loop has no id")
			}
			if _, sent := got[2]["X-Session"]; sent {
				t.Fatal("a provider that did not ask got the id")
			}
		})
	}
}
