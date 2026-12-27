package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/arcbjorn/odin/transcript"
)

// message is one that goes out.
type message struct {
	ChatID int64  `json:"chat_id"`
	Text   string `json:"text"`
	// Buttons is the keyboard, nil to derive it from the text. A retry carries only what never
	// landed, which rarely still holds the numbered list, so it has to keep the original one.
	Buttons []byte `json:"buttons,omitempty"`
	// Source is what the transcript calls it.
	Source string `json:"source,omitempty"`
	// Answers is the id of the message that this is the answer to.
	Answers int64 `json:"answers,omitempty"`
}

// send delivers a message, splitting it if it exceeds Telegram's limit. tries is how often a part is
// tried that Telegram did not accept.
//
// It returns the text that never landed alongside the failure. A caller that
// must not lose the message can then queue exactly the remainder instead of
// repeating chunks the user already received.
//
// Recording happens here, at the one choke point every outbound message passes, and
// only once the whole text has landed: a partial delivery is queued and
// re-sent through this same path, where it is recorded on its own.
func (t *Telegram) send(ctx context.Context, m message, tries int) (undelivered string, err error) {
	text := strings.TrimSpace(m.Text)
	if text == "" {
		return "", nil
	}
	if m.Buttons == nil {
		// Derived from the whole reply, not the final chunk: a split could put
		// the numbered list in one message and its closing question in the
		// next, and the keyboard has to reflect every item he can see.
		m.Buttons = verdictButtons(text)
	}

	chunks := splitMessage(text, maxMessageRunes)
	for i, chunk := range chunks {
		// Attach only to the last chunk, so the keyboard sits at the bottom of
		// the conversation rather than stranded mid-brief.
		var markup []byte
		if i == len(chunks)-1 {
			markup = m.Buttons
		}
		if err := t.sendChunk(ctx, m.ChatID, chunk, markup, tries); err != nil {
			t.log.Error("send failed", "chat_id", m.ChatID, "error", err)
			return strings.Join(chunks[i:], "\n\n"), err
		}
	}
	t.record(ctx, transcript.Entry{ChatID: m.ChatID, Role: transcript.RoleAssistant, Source: m.Source, Text: text, MessageID: m.Answers})
	return "", nil
}

// deliver is send for what must not get lost: what cannot be sent now goes into the outbox.
func (t *Telegram) deliver(ctx context.Context, m message) error {
	// Derived here, before the split, so a partial failure can queue the
	// remainder together with the keyboard the whole brief earned.
	m.Buttons = verdictButtons(m.Text)
	undelivered, err := t.send(ctx, m, maxSendTries)
	if err != nil && undelivered != "" {
		m.Text = undelivered
		t.outbox.queue(outboxEntry{message: m, QueuedAt: time.Now()})
	}
	return err
}

// reply sends the answer to a message of the user. Once it is on its way, the message waits no
// longer: the work is done, and doing it again would be worse than a late answer.
func (t *Telegram) reply(chatID, answers int64, text string) {
	if t.deliver(t.work, message{ChatID: chatID, Text: text, Source: transcript.SourceChat, Answers: answers}) != nil {
		t.note(chatID, answers, "answered", (*transcript.Store).Answered)
	}
}

// sendChunk delivers one chunk via Bot API 10.1 sendRichMessage, which renders
// the model's raw Markdown natively — bold, lists, code, and the tables that
// MarkdownV2 cannot express. richMarkdown only fixes soft breaks and table
// alignment; nothing is escaped. If the endpoint is unavailable (an older
// server), it latches off and every send after uses plain text.
//
// Plain text is for what Telegram does not accept as rich text. Other failures do not say
// that: a message whose confirmation got lost would arrive twice.
//
// markup is an optional inline_keyboard payload; nil sends no keyboard.
func (t *Telegram) sendChunk(ctx context.Context, chatID int64, chunk string, markup []byte, tries int) error {
	if !t.richDisabled.Load() {
		payload, _ := json.Marshal(map[string]string{"markdown": richMarkdown(chunk)})
		params := url.Values{
			"chat_id":      {fmt.Sprint(chatID)},
			"rich_message": {string(payload)},
		}
		if len(markup) > 0 {
			params.Set("reply_markup", string(markup))
		}
		res, err := t.callPatiently(ctx, "sendRichMessage", params, tries)
		if err == nil {
			t.trackSent(chatID, res)
			return nil
		}
		var failed *apiError
		switch {
		case isRichUnavailable(err):
			t.richDisabled.Store(true)
		case !errors.As(err, &failed) || (failed.Code != http.StatusBadRequest && failed.Code < 500):
			return err
		}
		t.log.Warn("sendRichMessage failed, sending plain text", "chat_id", chatID, "error", err)
	}

	params := url.Values{
		"chat_id": {fmt.Sprint(chatID)},
		"text":    {chunk},
	}
	if len(markup) > 0 {
		params.Set("reply_markup", string(markup))
	}
	res, err := t.callPatiently(ctx, "sendMessage", params, tries)
	if err == nil {
		t.trackSent(chatID, res)
	}
	return err
}

// Bounds of callPatiently. What needs longer goes into the outbox.
const (
	maxSendTries = 3
	maxSendWait  = 45 * time.Second
)

// callPatiently is call for what must not get lost. It waits when Telegram asks for it, and tries
// again when Telegram says that it has a problem. In both cases the message was not accepted.
func (t *Telegram) callPatiently(ctx context.Context, method string, params url.Values, tries int) (json.RawMessage, error) {
	for try := 1; ; try++ {
		result, err := t.call(ctx, method, params)
		var failed *apiError
		if err == nil || try >= tries || !errors.As(err, &failed) {
			return result, err
		}
		wait := time.Duration(try) * t.sendPause
		if failed.Code == http.StatusTooManyRequests {
			wait = max(wait, failed.RetryAfter)
		} else if failed.Code < 500 {
			return result, err
		}
		if wait > maxSendWait {
			return result, err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return result, err
		}
	}
}

// isRichUnavailable reports whether the error means the sendRichMessage
// endpoint does not exist (an older Bot API), as opposed to a per-message or
// transient failure — only then is it worth latching rich off for good. "Not
// found" alone is not enough: that can be a chat.
func isRichUnavailable(err error) bool {
	var failed *apiError
	if errors.As(err, &failed) && failed.Code == http.StatusNotFound {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "no such method") || strings.Contains(s, "unknown method")
}

func (t *Telegram) sendChatAction(ctx context.Context, chatID int64, action string) {
	params := url.Values{"chat_id": {fmt.Sprint(chatID)}, "action": {action}}
	if _, err := t.call(ctx, "sendChatAction", params); err != nil {
		t.log.Debug("chat action failed", "error", err)
	}
}

// typingRefresh re-asserts the typing indicator before Telegram drops it.
//
// A chat action expires after about five seconds. One action at the start of a
// turn therefore covers only its first moments: a turn that queries the
// database, reads a skill, and then waits on the model runs for tens of
// seconds, and for almost all of that the bot looked idle.
const typingRefresh = 4 * time.Second

// holdTyping shows "typing…" until the returned stop function is called.
//
// The refresh runs in its own goroutine so the turn never waits on a chat
// action; the indicator is cosmetic and must not add real latency to the reply.
// Each action is sent only after the previous one returns, so a slow or hanging
// Telegram cannot pile up requests behind the ticker.
//
// stop cancels and then waits, so no action can land after the reply and leave
// the bot looking like it is still working on something it already answered.
func (t *Telegram) holdTyping(ctx context.Context, chatID int64) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	every := t.typingEvery
	if every <= 0 {
		every = typingRefresh
	}

	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			t.sendChatAction(ctx, chatID, "typing")
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
	}()

	return func() {
		cancel()
		<-done
	}
}

// Notify pushes an unsolicited message — how scheduled jobs reach the user.
//
// A failure is both queued and returned. Queued, because nobody is waiting on
// a 07:00 brief to notice it never arrived and ask again — the tokens are
// already spent, so the content is worth a retry. Returned, because the run
// still failed: swallowing it would record the job as successful and leave the
// watchdog with nothing to alert on, which is the exact silence it exists for.
func (t *Telegram) Notify(ctx context.Context, chatID int64, text string) error {
	return t.NotifyFrom(ctx, chatID, "job", text)
}

// NotifyFrom is Notify with the sender named for the transcript, e.g.
// "job:Morning brief", so a search can tell a brief from a chat reply.
func (t *Telegram) NotifyFrom(ctx context.Context, chatID int64, source, text string) error {
	if !t.allowed[chatID] {
		// chat_id and user_id match for direct messages; a mismatch means a
		// misconfigured job target. Never queue it: no retry fixes a message
		// addressed to someone who is not allowed to receive it.
		return fmt.Errorf("chat %d is not in the allowlist", chatID)
	}
	if err := t.deliver(ctx, message{ChatID: chatID, Text: text, Source: source}); err != nil {
		return fmt.Errorf("deliver to chat %d (queued for retry): %w", chatID, err)
	}
	return nil
}

func (t *Telegram) call(ctx context.Context, method string, params url.Values) (json.RawMessage, error) {
	endpoint := fmt.Sprintf("%s/bot%s/%s", t.baseURL, t.token, method)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint,
		strings.NewReader(params.Encode()))
	if err != nil {
		return nil, fmt.Errorf("telegram %s: %w", method, withoutURL(err))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := t.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("telegram %s: %w", method, withoutURL(err))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}

	var parsed apiResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		if resp.StatusCode != http.StatusOK { // the page of a proxy
			return nil, &apiError{Method: method, Code: resp.StatusCode, Description: http.StatusText(resp.StatusCode)}
		}
		return nil, fmt.Errorf("decode %s response: %w", method, err)
	}
	if !parsed.OK {
		code := parsed.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return nil, &apiError{Method: method, Code: code, Description: parsed.Description,
			RetryAfter: time.Duration(parsed.Parameters.RetryAfter) * time.Second}
	}
	return parsed.Result, nil
}

// apiError is a refusal by Telegram. The token appears in the URL, so it never
// says the endpoint — errors get logged.
type apiError struct {
	Method      string
	Code        int
	Description string
	RetryAfter  time.Duration
}

func (e *apiError) Error() string {
	return fmt.Sprintf("telegram %s failed: %s", e.Method, e.Description)
}

// withoutURL drops the address that net/http puts into its errors. Telegram's
// addresses carry the bot token, and errors get logged. The cause stays, so
// errors.Is still finds a cancelled context or a timeout.
func withoutURL(err error) error {
	var failed *url.Error
	if errors.As(err, &failed) {
		return failed.Err
	}
	return err
}

// splitMessage breaks text into chunks under limit runes, preferring paragraph
// then line boundaries so a split never lands mid-sentence.
func splitMessage(text string, limit int) []string {
	if len([]rune(text)) <= limit {
		return []string{text}
	}

	var chunks []string
	remaining := text

	for len([]rune(remaining)) > limit {
		runes := []rune(remaining)
		window := string(runes[:limit])

		cut := strings.LastIndex(window, "\n\n")
		if cut < limit/2 {
			cut = strings.LastIndex(window, "\n")
		}
		if cut < limit/2 {
			cut = strings.LastIndex(window, " ")
		}
		if cut <= 0 {
			cut = len(window) // no boundary; hard split
		}

		chunks = append(chunks, strings.TrimSpace(remaining[:cut]))
		remaining = strings.TrimSpace(remaining[cut:])
	}
	if remaining != "" {
		chunks = append(chunks, remaining)
	}
	return chunks
}
