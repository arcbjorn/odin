package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// OpenAI is the /v1/chat/completions transport. It covers every provider Odin
// uses except Anthropic: xAI (api.x.ai/v1), DeepSeek, GLM, Kimi, opencode-go.
// Adding one of those is a config entry, not code.
type OpenAI struct {
	provider string
	model    string
	baseURL  string
	tokens   TokenSource
	http     *http.Client
	silence  time.Duration
	headers  map[string]string
	// sessionHeader is the header a provider wants the conversation's id in, if any.
	sessionHeader string

	// effort resolves the reasoning hint and latches it off if the model
	// rejects it. xAI returns HTTP 400 on grok-4, grok-4-fast, grok-3, and
	// grok-code-fast even though those models do reason; grok-4.5 accepts
	// low|medium|high.
	effort effortState
}

// OpenAIConfig configures an OpenAI-compatible provider.
type OpenAIConfig struct {
	Provider   string
	Model      string
	BaseURL    string
	Tokens     TokenSource
	DropEffort bool
	// Effort overrides the profile-wide reasoning level for this provider.
	Effort  string
	Headers map[string]string
	// SessionHeader names the header for Request.SessionID. Empty sends none.
	SessionHeader string
	// Timeout is how long the provider may be silent, see defaultSilence.
	Timeout time.Duration
	Logger  *slog.Logger
}

// NewOpenAI builds an OpenAI-compatible provider.
func NewOpenAI(cfg OpenAIConfig) *OpenAI {
	silence := cfg.Timeout
	if silence == 0 {
		// Fail fast so a stalled provider drops to the next fallback instead of
		// hanging the turn. A dead primary combined with a long timeout and
		// retries once left interactive turns stuck for minutes.
		silence = defaultSilence
	}
	headers := make(map[string]string, len(cfg.Headers))
	for name, value := range cfg.Headers {
		headers[name] = value
	}
	return &OpenAI{
		provider: cfg.Provider,
		model:    cfg.Model,
		baseURL:  strings.TrimRight(cfg.BaseURL, "/"),
		tokens:   cfg.Tokens,
		effort:   newEffortState(cfg.Provider, cfg.Effort, cfg.DropEffort, cfg.Logger),
		headers:  headers,
		http:     &http.Client{},
		silence:  silence,

		sessionHeader: cfg.SessionHeader,
	}
}

func (o *OpenAI) Name() string { return o.provider + "/" + o.model }

type oaiMessage struct {
	Role             string          `json:"role"`
	Content          string          `json:"content,omitempty"`
	ToolCalls        []oaiToolCall   `json:"tool_calls,omitempty"`
	ToolCallID       string          `json:"tool_call_id,omitempty"`
	Name             string          `json:"name,omitempty"`
	ReasoningContent json.RawMessage `json:"reasoning_content,omitempty"`
	ReasoningDetails json.RawMessage `json:"reasoning_details,omitempty"`
	Reasoning        json.RawMessage `json:"reasoning,omitempty"`
}

type oaiToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name string `json:"name"`
		// Arguments is a JSON *string* on the wire, not an object — the one
		// shape difference from Anthropic that actually bites.
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaiRequest struct {
	Model           string       `json:"model"`
	Messages        []oaiMessage `json:"messages"`
	MaxTokens       int          `json:"max_tokens,omitempty"`
	Tools           []oaiTool    `json:"tools,omitempty"`
	ReasoningEffort string       `json:"reasoning_effort,omitempty"`
	Stream          bool         `json:"stream"`
	// StreamOptions asks for the usage, which a stream does not have by itself.
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

type oaiTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type oaiResponse struct {
	Choices []oaiChoice `json:"choices"`
	Usage   oaiUsage    `json:"usage"`
	Error   *oaiError   `json:"error"`
}

type oaiChoice struct {
	Message      oaiAnswer `json:"message"`
	FinishReason string    `json:"finish_reason"`
}

type oaiAnswer struct {
	Content          string          `json:"content"`
	ToolCalls        []oaiToolCall   `json:"tool_calls"`
	ReasoningContent json.RawMessage `json:"reasoning_content"`
	ReasoningDetails json.RawMessage `json:"reasoning_details"`
	Reasoning        json.RawMessage `json:"reasoning"`
}

type oaiUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type oaiError struct {
	Message string `json:"message"`
}

// Complete runs one inference call, retrying once without the reasoning hint
// if the model turns out to reject it.
func (o *OpenAI) Complete(ctx context.Context, req Request) (*Response, error) {
	return o.effort.run(req.Effort, func(effort string) (*Response, error) { return o.complete(ctx, req, effort) })
}

func (o *OpenAI) complete(ctx context.Context, req Request, effort string) (*Response, error) {
	body := oaiRequest{
		Model:     o.model,
		MaxTokens: req.MaxTokens,
		Messages:  make([]oaiMessage, 0, len(req.Messages)+1),
		Stream:    true,
	}
	body.StreamOptions.IncludeUsage = true
	body.ReasoningEffort = effort

	// System goes first and stays byte-identical across turns so the provider's
	// prompt cache can hit on it. Volatile data belongs in the last user turn.
	if req.System != "" {
		body.Messages = append(body.Messages, oaiMessage{Role: RoleSystem, Content: req.System})
	}
	for _, m := range req.Messages {
		om := oaiMessage{
			Role:       m.Role,
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		if m.ProviderState != nil && m.ProviderState.Provider == o.provider && m.ProviderState.Kind == "chat_reasoning" {
			var state struct {
				ReasoningContent json.RawMessage `json:"reasoning_content"`
				ReasoningDetails json.RawMessage `json:"reasoning_details"`
				Reasoning        json.RawMessage `json:"reasoning"`
			}
			if json.Unmarshal(m.ProviderState.Data, &state) == nil {
				om.ReasoningContent = state.ReasoningContent
				om.ReasoningDetails = state.ReasoningDetails
				om.Reasoning = state.Reasoning
			}
		}
		for _, tc := range m.ToolCalls {
			var c oaiToolCall
			c.ID = tc.ID
			c.Type = "function"
			c.Function.Name = tc.Name
			c.Function.Arguments = string(tc.Input)
			om.ToolCalls = append(om.ToolCalls, c)
		}
		if len(om.ToolCalls) > 0 && len(om.ReasoningContent) == 0 && wantsReasoning(o.model) {
			om.ReasoningContent = json.RawMessage(`""`)
		}
		body.Messages = append(body.Messages, om)
	}
	for _, t := range req.Tools {
		var ot oaiTool
		ot.Type = "function"
		ot.Function.Name = t.Name
		ot.Function.Description = t.Description
		ot.Function.Parameters = t.Schema
		body.Tools = append(body.Tools, ot)
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	session := sessionOf(req)

	resp, err := ask(ctx, o.http, o.silence, o.tokens, func(ctx context.Context, token string) (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/chat/completions", bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer "+token)
		for name, value := range o.headers {
			httpReq.Header.Set(name, value)
		}
		if o.sessionHeader != "" {
			httpReq.Header.Set(o.sessionHeader, session)
		}
		return httpReq, nil
	})
	if err != nil {
		var credentialErr *credentialError
		if errors.As(err, &credentialErr) {
			return nil, &Error{Provider: o.provider, Status: 401, Message: err.Error()}
		}
		// Transport failure (timeout, DNS, refused). Status 0 is not in the
		// Retryable set above, so mark it 503: a different provider may work.
		return nil, &Error{Provider: o.provider, Status: 503, Message: err.Error()}
	}
	defer resp.close()

	payload, broken := resp.read(chatDone)

	// A refusal comes in one piece, and so does the answer of a provider that does not stream.
	var parsed oaiResponse
	if resp.streamed(payload) && resp.StatusCode == http.StatusOK {
		all, err := projectChatStream(payload)
		if err != nil && broken != nil {
			return nil, &Error{Provider: o.provider, Status: 503, Message: broken.Error()}
		}
		if err != nil {
			return nil, &Error{Provider: o.provider, Status: 502, Message: err.Error()}
		}
		parsed = *all
	} else if broken != nil {
		return nil, &Error{Provider: o.provider, Status: 503, Message: broken.Error()}
	} else if err := json.Unmarshal(payload, &parsed); err != nil {
		return nil, unreadable(o.provider, resp.StatusCode, payload)
	}

	if resp.StatusCode != http.StatusOK {
		msg := truncate(string(payload), 300)
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		return nil, &Error{Provider: o.provider, Status: resp.StatusCode, Message: msg}
	}
	if len(parsed.Choices) == 0 {
		return nil, &Error{Provider: o.provider, Status: 502, Message: "no choices in response"}
	}

	choice := parsed.Choices[0]
	stop, err := mapFinishReason(choice.FinishReason)
	if err != nil {
		return nil, &Error{Provider: o.provider, Status: 502, Message: err.Error()}
	}
	out := &Response{
		Text:       choice.Message.Content,
		StopReason: stop,
		Model:      o.model,
		Provider:   o.provider,
		RateLimit:  parseRateLimitHeaders(resp.Header, o.provider),
		Usage: Usage{
			Input:  parsed.Usage.PromptTokens,
			Output: parsed.Usage.CompletionTokens,
			Cached: parsed.Usage.PromptTokensDetails.CachedTokens,
		},
	}
	reasoningState, err := json.Marshal(struct {
		ReasoningContent json.RawMessage `json:"reasoning_content,omitempty"`
		ReasoningDetails json.RawMessage `json:"reasoning_details,omitempty"`
		Reasoning        json.RawMessage `json:"reasoning,omitempty"`
	}{
		ReasoningContent: choice.Message.ReasoningContent,
		ReasoningDetails: choice.Message.ReasoningDetails,
		Reasoning:        choice.Message.Reasoning,
	})
	if err == nil && string(reasoningState) != "{}" {
		out.ProviderState = &ProviderState{Provider: o.provider, Kind: "chat_reasoning", Data: reasoningState}
	}
	for _, tc := range choice.Message.ToolCalls {
		args := tc.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		out.ToolCalls = append(out.ToolCalls, ToolCall{
			ID:    tc.ID,
			Name:  tc.Function.Name,
			Input: json.RawMessage(args),
		})
	}
	// Some providers return tool calls with finish_reason "stop". Trust the
	// presence of calls over the label, or the agent loop would end early. Not
	// over the token limit: then the last call is half written.
	if len(out.ToolCalls) > 0 && out.StopReason != StopLength {
		out.StopReason = StopToolUse
	}
	return whole(out)
}

// wantsReasoning reports whether the model refuses a history in which a message with a
// tool call does not say what was thought before it. Such a message comes from another
// model, which had taken over for a while, or from one that thought nothing. An empty
// text is enough (tried with deepseek-v4-pro on 2026-12-27).
func wantsReasoning(model string) bool {
	return strings.Contains(strings.ToLower(model), "deepseek")
}

// unreadable is an answer that is no JSON. With a status of success it is still a failure of
// the provider, or of a proxy before it.
func unreadable(provider string, status int, payload []byte) *Error {
	if status == http.StatusOK {
		status = http.StatusBadGateway
	}
	return &Error{Provider: provider, Status: status, Message: "invalid json: " + truncate(string(payload), 200)}
}

// mapFinishReason returns an error for the reasons with which a provider says that it gave up,
// so that half an answer does not pass for a whole one.
func mapFinishReason(r string) (string, error) {
	switch r {
	case "tool_calls", "function_call":
		return StopToolUse, nil
	case "length":
		return StopLength, nil
	case "insufficient_system_resource", "network_error", "error", "content_filter", "sensitive":
		return "", fmt.Errorf("the provider broke the answer off: %s", r)
	default:
		return StopEndTurn, nil
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
