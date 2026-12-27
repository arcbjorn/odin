package model

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

// How long an answer may take.
//
// A model that thinks before it answers can write for minutes, at 60 to 110 tokens a second, and that is
// fine. A provider that says nothing at all has to be given up soon, or an interactive turn hangs for as
// long. A limit on the whole request cannot tell the two apart. So answers are asked for as a stream, and
// what is limited is the silence.
const defaultSilence = 120 * time.Second

// maxAnswerBytes bounds what is read of one answer. A stream repeats a few hundred bytes for every token.
const maxAnswerBytes = 64 << 20

// answer is a response whose body is still coming.
type answer struct {
	*http.Response
	silence time.Duration
	timer   *time.Timer
	ctx     context.Context
	cancel  context.CancelCauseFunc
}

var errSilent = errors.New("silent")

// ask sends a request like doTokenRequest, and gives up when nothing has come for the length of silence.
func ask(ctx context.Context, client *http.Client, silence time.Duration, source TokenSource,
	build func(ctx context.Context, token string) (*http.Request, error)) (*answer, error) {

	ctx, cancel := context.WithCancelCause(ctx)
	a := &answer{silence: silence, ctx: ctx, cancel: cancel}
	a.timer = time.AfterFunc(silence, func() { cancel(errSilent) })
	response, err := doTokenRequest(ctx, client, source, func(token string) (*http.Request, error) { return build(ctx, token) })
	if err != nil {
		err = a.reason(err)
		a.close()
		return nil, err
	}
	a.Response = response
	return a, nil
}

func (a *answer) close() {
	a.timer.Stop()
	if a.Response != nil {
		a.Body.Close()
	}
	a.cancel(nil)
}

// reason says that it was the silence, where that is why something failed.
func (a *answer) reason(err error) error {
	if errors.Is(context.Cause(a.ctx), errSilent) {
		return fmt.Errorf("nothing came for %s", a.silence)
	}
	return err
}

// streamed says whether payload came as a stream. Not every provider, or proxy before it, names the type.
func (a *answer) streamed(payload []byte) bool {
	kind, _, _ := mime.ParseMediaType(a.Header.Get("Content-Type"))
	payload = bytes.TrimLeft(payload, " \r\n")
	return kind == "text/event-stream" || bytes.HasPrefix(payload, []byte("data:")) ||
		bytes.HasPrefix(payload, []byte("event:")) || bytes.HasPrefix(payload, []byte(":"))
}

// read returns the body up to its end, or up to the event that last says is the last one: some providers
// keep the connection open after it, and others cut it. In a stream every event ends the silence. A comment
// does not: some providers send one every few seconds to a request that waits in a queue.
//
// With an error comes what was read until then, which can still be a whole answer.
func (a *answer) read(last func(event []byte) bool) ([]byte, error) {
	var payload []byte
	for lines := bufio.NewReaderSize(io.LimitReader(a.Body, maxAnswerBytes), 64<<10); ; {
		line, err := lines.ReadBytes('\n')
		payload = append(payload, line...)
		if event, is := bytes.CutPrefix(line, []byte("data:")); is {
			a.timer.Reset(a.silence)
			if last(bytes.TrimSpace(event)) {
				return payload, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return payload, nil
		}
		if err != nil {
			return payload, a.reason(err)
		}
	}
}

// chatDone is the last event of a streamed chat completion.
func chatDone(event []byte) bool { return bytes.Equal(event, []byte("[DONE]")) }

// oaiChunk is one event of a streamed chat completion.
type oaiChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			ReasoningContent json.RawMessage              `json:"reasoning_content"`
			Reasoning        json.RawMessage              `json:"reasoning"`
			ReasoningDetails []map[string]json.RawMessage `json:"reasoning_details"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *oaiUsage `json:"usage"`
	Error *oaiError `json:"error"`
}

// projectChatStream puts the events of a stream together to the answer that would have come in one piece.
func projectChatStream(payload []byte) (*oaiResponse, error) {
	var content, reasoningContent, reasoning strings.Builder
	var calls []oaiToolCall
	var details []map[string]json.RawMessage
	places := map[int]int{} // the index of a call in the stream, and its place in calls
	out, choice, done := &oaiResponse{}, oaiChoice{}, false

	for _, line := range bytes.Split(payload, []byte("\n")) {
		data, is := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if data = bytes.TrimSpace(data); !is || len(data) == 0 {
			continue
		}
		if chatDone(data) {
			done = true
			continue
		}
		var chunk oaiChunk
		if err := json.Unmarshal(data, &chunk); err != nil {
			return nil, fmt.Errorf("invalid json in the stream: %s", truncate(string(data), 200))
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return nil, fmt.Errorf("the stream failed: %s", truncate(chunk.Error.Message, 300))
		}
		if chunk.Usage != nil {
			out.Usage = *chunk.Usage
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		piece := chunk.Choices[0]
		content.WriteString(piece.Delta.Content)
		addText(&reasoningContent, piece.Delta.ReasoningContent)
		addText(&reasoning, piece.Delta.Reasoning)
		details = addDetails(details, piece.Delta.ReasoningDetails)
		for _, part := range piece.Delta.ToolCalls {
			// Without an index, an id begins a call, and what has none belongs to the last one.
			index := len(calls) - 1
			if part.Index != nil {
				index = *part.Index
			} else if part.ID != "" || index < 0 {
				index = len(calls)
			}
			place, known := places[index]
			if !known {
				place = len(calls)
				places[index], calls = place, append(calls, oaiToolCall{Type: "function"})
			}
			call := &calls[place]
			if part.ID != "" {
				call.ID = part.ID
			}
			if part.Function.Name != "" {
				call.Function.Name = part.Function.Name
			}
			call.Function.Arguments += part.Function.Arguments
		}
		if piece.FinishReason != "" {
			choice.FinishReason, done = piece.FinishReason, true
		}
	}
	if !done {
		// Half an answer must not pass for a whole one.
		return nil, errors.New("the stream ended before the answer did")
	}
	choice.Message = oaiAnswer{Content: content.String(), ToolCalls: calls, ReasoningContent: asJSON(reasoningContent.String()), Reasoning: asJSON(reasoning.String())}
	if len(details) > 0 {
		if raw, err := json.Marshal(details); err == nil {
			choice.Message.ReasoningDetails = raw
		}
	}
	out.Choices = []oaiChoice{choice}
	return out, nil
}

func addText(to *strings.Builder, raw json.RawMessage) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		to.WriteString(text)
	}
}

func asJSON(text string) json.RawMessage {
	if text == "" {
		return nil
	}
	raw, _ := json.Marshal(text)
	return raw
}

// addDetails joins the pieces of one detail, which have the same index. They are sent back with the next
// request, one for every token would be many times the size of the text.
func addDetails(details, more []map[string]json.RawMessage) []map[string]json.RawMessage {
	for _, piece := range more {
		var into map[string]json.RawMessage
		for _, known := range details {
			if string(known["index"]) == string(piece["index"]) && string(known["type"]) == string(piece["type"]) {
				into = known
			}
		}
		if into == nil {
			details = append(details, piece)
			continue
		}
		for name, value := range piece {
			var before, after string
			joins := name == "text" || name == "summary" || name == "data"
			switch {
			case string(value) == "null":
			case joins && json.Unmarshal(into[name], &before) == nil && json.Unmarshal(value, &after) == nil:
				into[name] = asJSON(before + after)
			default:
				into[name] = value
			}
		}
	}
	return details
}
