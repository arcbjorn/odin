package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/arcbjorn/odin/model"
	"github.com/arcbjorn/odin/transcript"
)

// archivePrompt is the silent turn run on a conversation before it is
// dropped. OpenClaw runs one before compaction ("memory flush"); Hermes nudges
// periodically. The point is the same: a preference stated in passing on
// Tuesday must not be gone by Wednesday because the session timed out.
const archivePrompt = "[system: this conversation is being archived. If it contains anything not yet " +
	"written down that should be — a standing preference or routine fact for your notes file, " +
	"a training session, weigh-in, idea, or decision for the tracker — write it now with your " +
	"tools, in his words, dated. Do not write what is already stored, and do not invent. When " +
	"done, or if there is nothing to write, reply with exactly NO_REPLY.]"

// archiveTimeout bounds the archival turn. It runs unattended; a hung
// provider must not keep the process from stopping.
const archiveTimeout = 3 * time.Minute

// maxRestoredMessages caps how much of a chat is rebuilt after a restart.
const maxRestoredMessages = 60

// record appends to the transcript when one is configured. Failures are
// logged, never surfaced: the transcript is a record of the conversation,
// not a gate on it. It happened, so it is recorded also when ctx has ended.
func (t *Telegram) record(ctx context.Context, e transcript.Entry) {
	if t.transcript == nil {
		return
	}
	e.At = time.Now()
	if err := t.transcript.Record(context.WithoutCancel(ctx), e); err != nil {
		t.log.Warn("transcript record failed", "chat_id", e.ChatID, "error", err)
	}
}

// note writes down what happened to a message of the user.
func (t *Telegram) note(chatID, messageID int64, what string, write func(*transcript.Store, context.Context, int64, int64) error) {
	if t.transcript == nil || messageID == 0 {
		return
	}
	if err := write(t.transcript, context.WithoutCancel(t.work), chatID, messageID); err != nil {
		t.log.Warn("transcript update failed", "chat_id", chatID, "what", what, "error", err)
	}
}

const (
	// maxResumeAge is how old a message that waits may be to be answered after a restart. An answer
	// that comes hours later, out of nowhere, is worse than the question whether it still matters.
	maxResumeAge = time.Hour

	// maxWaitingAge is how old one may be to be asked about. Telegram also keeps for so long what was
	// not confirmed, and sends it again.
	maxWaitingAge = 24 * time.Hour

	// maxAttempts bounds the turns for one message. It may be the message that ends the process, by
	// using all of its memory say.
	maxAttempts = 2
)

// restoreSessions rebuilds each allowed chat's conversation from the
// transcript after a restart, so a redeploy in the middle of an exchange does
// not answer the next message with no memory of the last one. Only chat-shaped
// messages are replayed; job deliveries were never part of the conversation.
//
// Messages that were not answered, because the restart came first, are answered now.
func (t *Telegram) restoreSessions(ctx context.Context) {
	if t.transcript == nil {
		return
	}
	now := time.Now()
	for chatID := range t.allowed {
		entries, err := t.transcript.Recent(ctx, chatID, now.Add(-t.sessionTTL), maxRestoredMessages,
			transcript.SourceChat, transcript.SourceButton, transcript.SourceVoice, transcript.SourceCommand)
		if err != nil {
			t.log.Warn("session restore failed", "chat_id", chatID, "error", err)
			continue
		}
		waiting, err := t.transcript.Waiting(ctx, chatID, now.Add(-maxWaitingAge))
		if err != nil {
			t.log.Warn("cannot tell which messages wait for an answer", "chat_id", chatID, "error", err)
		}
		received, err := t.transcript.Received(ctx, chatID, now.Add(-maxWaitingAge))
		if err != nil {
			t.log.Warn("cannot tell which messages are known", "chat_id", chatID, "error", err)
		}
		for _, id := range received {
			t.known[chatMessage{chatID, id}] = true
		}
		if talk := conversation(entries); len(talk) > 0 {
			history := make([]model.Message, 0, len(talk))
			for _, e := range talk {
				history = append(history, model.Message{Role: roleOf(e), Content: spoken(e)})
			}
			sess := &session{history: history, lastSeen: talk[len(talk)-1].At, startedAt: talk[0].At}
			t.mu.Lock()
			t.sessions[chatID] = sess
			t.mu.Unlock()
			t.log.Info("session restored from transcript", "chat_id", chatID, "messages", len(history))
		}
		for _, e := range waiting {
			t.resume(chatID, e)
		}
	}
}

// conversation returns what was said since the last reset, each message with its answer after it. They are
// recorded as they came: the second of two that came together stands before the answer to the first.
func conversation(entries []transcript.Entry) (talk []transcript.Entry) {
	answered := map[int64]bool{}
	for _, e := range entries {
		if e.Role == transcript.RoleAssistant && e.MessageID != 0 {
			answered[e.MessageID] = true
		}
	}
	questions := map[int64]transcript.Entry{}
	for _, e := range entries {
		switch {
		case e.Role == transcript.RoleUser && isCommand(e.Text):
			if name := strings.Fields(e.Text)[0]; name == "/new" || name == "/start" {
				talk = nil
				clear(questions)
			}
		case e.Source == transcript.SourceCommand || e.Waits:
		case e.Role == transcript.RoleUser && answered[e.MessageID]:
			questions[e.MessageID] = e
		case e.Role == transcript.RoleAssistant && e.MessageID != 0:
			// Without its question it is the answer to something from before the reset.
			if question, ok := questions[e.MessageID]; ok {
				if question.Steps != "" {
					e.Text += "\n\n" + question.Steps
				}
				talk = append(talk, question, e)
			}
		case e.Role == transcript.RoleUser && e.Attempts > 0:
			// It is in the outbox. Without a word it would look like something still to do.
			talk = append(talk, e, transcript.Entry{At: e.At, Role: transcript.RoleAssistant, Text: "(answered, and the answer is still on its way)"})
		default:
			talk = append(talk, e)
		}
	}
	// A history must not end on the user's turn: replaying a message as
	// answered-by-nothing would confuse the next turn.
	for len(talk) > 0 && talk[len(talk)-1].Role == transcript.RoleUser {
		talk = talk[:len(talk)-1]
	}
	return talk
}

// resume takes up a message that was being worked on, or was waiting, when the process ended.
func (t *Telegram) resume(chatID int64, e transcript.Entry) {
	giveUp := func(why string) {
		t.log.Warn("giving up on a message", "chat_id", chatID, "attempts", e.Attempts, "at", e.At)
		notice := fmt.Sprintf(why, "“"+clip(e.Text)+"”")
		if e.Attempts > 0 {
			notice += " Parts of it may be done."
		}
		// He may send it again, and then the agent has to know what was done.
		sess := t.session(chatID)
		sess.commit(append(sess.snapshot(), model.Message{Role: model.RoleUser, Content: spoken(e)},
			model.Message{Role: model.RoleAssistant, Content: strings.TrimSpace(notice + "\n\n" + e.Steps)}), time.Now())
		t.spawn(func() { t.reply(chatID, e.MessageID, notice) })
	}
	switch {
	case e.Attempts >= maxAttempts:
		giveUp("I was stopped twice while I worked on this, so I left it: %s.")
	case time.Since(e.At) > maxResumeAge:
		giveUp("I was stopped before I answered this: %s. Send it again if it still matters.")
	case e.Source == transcript.SourceVoice && e.Text == unheard:
		giveUp("I was stopped before I heard this: %s. Send it again.")
	default:
		t.log.Info("taking up a message that was not answered", "chat_id", chatID, "attempts", e.Attempts)
		text := spoken(e)
		if e.Attempts > 0 {
			text += "\n\n[system: you were restarted while you worked on this message. Some of it may be done already, so look before you write anything.]"
			if e.Steps != "" {
				text += "\n" + e.Steps
			}
		}
		t.take(chatID, input{id: e.MessageID, at: e.At, text: text})
	}
}

func roleOf(e transcript.Entry) string {
	if e.Role == transcript.RoleAssistant {
		return model.RoleAssistant
	}
	return model.RoleUser
}

// spoken is an entry as the agent reads it.
func spoken(e transcript.Entry) string {
	if e.Source == transcript.SourceVoice {
		return "[voice note, machine-transcribed] " + e.Text
	}
	return e.Text
}

// sweepExpired archives and drops conversations idle past the TTL. Called on
// the poll beat, so the archival turn runs within a minute of expiry.
func (t *Telegram) sweepExpired() {
	now := time.Now()
	var expired []struct {
		chatID int64
		sess   *session
	}
	t.mu.Lock()
	for chatID, sess := range t.sessions {
		if sess.idleSince(now) >= t.sessionTTL {
			expired = append(expired, struct {
				chatID int64
				sess   *session
			}{chatID, sess})
			delete(t.sessions, chatID)
		}
	}
	t.mu.Unlock()
	for _, e := range expired {
		t.log.Info("session expired, archiving", "chat_id", e.chatID)
		t.enqueue(e.sess, func() { t.archive(e.chatID, e.sess) })
	}
}

// archive runs the archival turn on a dropped conversation. Nothing it says
// is sent; the value is in the tool calls it makes on the way. It runs in the
// queue of the conversation, so whatever is still being answered comes first.
func (t *Telegram) archive(chatID int64, sess *session) {
	history := sess.snapshot()
	spoke := false
	for _, m := range history {
		if m.Role == model.RoleUser {
			spoke = true
			break
		}
	}
	if !spoke {
		return
	}

	ctx, cancel := context.WithTimeout(t.work, archiveTimeout)
	defer cancel()
	turn := append(history, model.Message{Role: model.RoleUser, Content: archivePrompt})
	reply, _, err := t.agent.Run(ctx, turn)
	if err != nil {
		t.log.Warn("archival turn failed", "chat_id", chatID, "error", err)
		return
	}
	if strings.TrimSpace(reply) != "" && !strings.Contains(reply, "NO_REPLY") {
		// Worth keeping: the model said something instead of the sentinel,
		// which is either a note it could not store or a prompt to fix.
		t.record(ctx, transcript.Entry{ChatID: chatID, Role: transcript.RoleAssistant, Source: transcript.SourceFlush, Text: reply})
	}
	t.log.Info("conversation archived", "chat_id", chatID, "messages", len(history))
}

// downloadFile fetches a Telegram file by id: getFile for the path, then the
// file endpoint for the bytes. Capped so a stray large upload cannot exhaust
// memory.
func (t *Telegram) downloadFile(ctx context.Context, fileID string) ([]byte, error) {
	raw, err := t.call(ctx, "getFile", url.Values{"file_id": {fileID}})
	if err != nil {
		return nil, err
	}
	var f struct {
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal(raw, &f); err != nil || f.FilePath == "" {
		return nil, fmt.Errorf("getFile: no file_path in response")
	}
	// Files live under /file/bot<token>/<path>, beside the method endpoint.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.baseURL+"/file/bot"+t.token+"/"+f.FilePath, nil)
	if err != nil {
		return nil, fmt.Errorf("file download: %w", withoutURL(err))
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("file download: %w", withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("file download: http %d", resp.StatusCode)
	}
	const maxVoiceBytes = 20 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxVoiceBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxVoiceBytes {
		return nil, fmt.Errorf("file download: over %d bytes", maxVoiceBytes)
	}
	return data, nil
}
