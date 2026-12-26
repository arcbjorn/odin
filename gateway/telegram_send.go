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

// send delivers a reply, splitting it if it exceeds Telegram's limit.
//
// It returns the text that never landed alongside the failure. A caller that
// must not lose the message can then queue exactly the remainder instead of
// repeating chunks the user already received.
func (t *Telegram) send(ctx context.Context, chatID int64, text string) (undelivered string, err error) {
	return t.sendAs(ctx, chatID, text, nil, transcript.SourceChat)
}

// sendWithButtons is send with the keyboard supplied rather than derived.
//
// A retry of a partial send carries only the chunks that never landed, and that
// remainder usually no longer holds the numbered list — re-deriving from it
// would yield nil and the brief would arrive with no keyboard at all. So the
// caller that already knows the original keyboard passes it back in. buttons
// nil means "derive from text", which is every first attempt.
func (t *Telegram) sendWithButtons(ctx context.Context, chatID int64, text string, buttons []byte) (undelivered string, err error) {
	return t.sendAs(ctx, chatID, text, buttons, transcript.SourceOutbox)
}

// sendAs is sendWithButtons with the transcript source named. Recording
// happens here, at the one choke point every outbound message passes, and
// only once the whole text has landed: a partial delivery is queued and
// re-sent through this same path, where it is recorded on its own.
func (t *Telegram) sendAs(ctx context.Context, chatID int64, text string, buttons []byte, source string) (undelivered string, err error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", nil
	}
	defer func() {
		if err == nil {
			t.record(ctx, chatID, transcript.RoleAssistant, source, text, 0)
		}
	}()

	if buttons == nil {
		// Derived from the whole reply, not the final chunk: a split could put
		// the numbered list in one message and its closing question in the
		// next, and the keyboard has to reflect every item he can see.
		buttons = verdictButtons(text)
	}

	chunks := splitMessage(text, maxMessageRunes)
	for i, chunk := range chunks {
		// Attach only to the last chunk, so the keyboard sits at the bottom of
		// the conversation rather than stranded mid-brief.
		var markup []byte
		if i == len(chunks)-1 {
			markup = buttons
		}
		if err := t.sendChunk(ctx, chatID, chunk, markup); err != nil {
			t.log.Error("send failed", "chat_id", chatID, "error", err)
			return strings.Join(chunks[i:], "\n\n"), err
		}
	}
	return "", nil
}

// reply sends an answer to an interactive turn. The failure is already logged
// inside send and there is nothing further to do with it: the user is present
// and will ask again, so queueing a chat reply for later would deliver an
// answer to a question they have moved on from.
func (t *Telegram) reply(ctx context.Context, chatID int64, text string) {
	_, _ = t.send(ctx, chatID, text)
}

// sendChunk delivers one chunk via Bot API 10.1 sendRichMessage, which renders
// the model's raw Markdown natively — bold, lists, code, and the tables that
// MarkdownV2 cannot express. richMarkdown only fixes soft breaks and table
// alignment; nothing is escaped. If the endpoint is unavailable (an older
// server), it latches off and every send after uses plain text.
// markup is an optional inline_keyboard payload; nil sends no keyboard.
func (t *Telegram) sendChunk(ctx context.Context, chatID int64, chunk string, markup []byte) error {
	if !t.richDisabled.Load() {
		payload, _ := json.Marshal(map[string]string{"markdown": richMarkdown(chunk)})
		params := url.Values{
			"chat_id":      {fmt.Sprint(chatID)},
			"rich_message": {string(payload)},
		}
		if len(markup) > 0 {
			params.Set("reply_markup", string(markup))
		}
		res, err := t.call(ctx, "sendRichMessage", params)
		if err == nil {
			t.trackSent(chatID, res)
			return nil
		}
		if isRichUnavailable(err) {
			t.richDisabled.Store(true)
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
	res, err := t.call(ctx, "sendMessage", params)
	if err == nil {
		t.trackSent(chatID, res)
	}
	return err
}

// isRichUnavailable reports whether the error means the sendRichMessage
// endpoint does not exist (an older Bot API), as opposed to a per-message or
// transient failure — only then is it worth latching rich off for good.
func isRichUnavailable(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "not found") ||
		strings.Contains(s, "no such method") ||
		strings.Contains(s, "unknown method")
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
	// Derived here, before the split, so a partial failure can queue the
	// remainder together with the keyboard the whole brief earned. The tail on
	// its own rarely still holds the numbered list.
	buttons := verdictButtons(text)

	undelivered, err := t.sendAs(ctx, chatID, text, buttons, source)
	if err == nil {
		return nil
	}
	if undelivered != "" {
		t.outbox.queueWithButtons(chatID, undelivered, buttons, time.Now())
	}
	return fmt.Errorf("deliver to chat %d (queued for retry): %w", chatID, err)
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
		return nil, fmt.Errorf("decode %s response: %w", method, err)
	}
	if !parsed.OK {
		// The token appears in the URL, so never echo the endpoint in an
		// error — these get logged.
		return nil, fmt.Errorf("telegram %s failed: %s", method, parsed.Description)
	}
	return parsed.Result, nil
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
