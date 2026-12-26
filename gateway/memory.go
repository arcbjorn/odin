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
// provider must not hold the session lock into the next conversation.
const archiveTimeout = 3 * time.Minute

// maxRestoredMessages caps how much of a chat is rebuilt after a restart.
const maxRestoredMessages = 60

// record appends to the transcript when one is configured. Failures are
// logged, never surfaced: the transcript is a record of the conversation,
// not a gate on it.
func (t *Telegram) record(ctx context.Context, chatID int64, role, source, text string, messageID int64) {
	if t.transcript == nil {
		return
	}
	err := t.transcript.Record(ctx, transcript.Entry{
		At: time.Now(), ChatID: chatID, Role: role, Source: source, Text: text, MessageID: messageID,
	})
	if err != nil {
		t.log.Warn("transcript record failed", "chat_id", chatID, "error", err)
	}
}

// restoreSessions rebuilds each allowed chat's conversation from the
// transcript after a restart, so a redeploy in the middle of an exchange does
// not answer the next message with no memory of the last one. Only chat-shaped
// messages are replayed; job deliveries were never part of the conversation.
func (t *Telegram) restoreSessions(ctx context.Context) {
	if t.transcript == nil {
		return
	}
	now := time.Now()
	for chatID := range t.allowed {
		entries, err := t.transcript.Recent(ctx, chatID, now.Add(-t.sessionTTL), maxRestoredMessages,
			transcript.SourceChat, transcript.SourceButton, transcript.SourceVoice)
		if err != nil {
			t.log.Warn("session restore failed", "chat_id", chatID, "error", err)
			continue
		}
		if len(entries) == 0 {
			continue
		}
		history := make([]model.Message, 0, len(entries))
		for _, e := range entries {
			role := model.RoleUser
			if e.Role == transcript.RoleAssistant {
				role = model.RoleAssistant
			}
			content := e.Text
			if e.Source == transcript.SourceVoice {
				content = "[voice note, machine-transcribed] " + content
			}
			history = append(history, model.Message{Role: role, Content: content})
		}
		// A history must not end on the user's turn: that message was never
		// answered (the restart interrupted it), and replaying it as
		// answered-by-nothing would confuse the next turn.
		if history[len(history)-1].Role == model.RoleUser {
			history = history[:len(history)-1]
		}
		if len(history) == 0 {
			continue
		}
		sess := &session{history: history, lastSeen: entries[len(entries)-1].At, startedAt: entries[0].At}
		t.mu.Lock()
		t.sessions[chatID] = sess
		t.mu.Unlock()
		t.log.Info("session restored from transcript", "chat_id", chatID, "messages", len(history))
	}
}

// sweepExpired archives and drops conversations idle past the TTL. Called on
// the poll beat, so the archival turn runs within a minute of expiry.
func (t *Telegram) sweepExpired(ctx context.Context) {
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
		go t.archive(ctx, e.chatID, e.sess)
	}
}

// archive runs the archival turn on a dropped conversation. Nothing it says
// is sent; the value is in the tool calls it makes on the way.
func (t *Telegram) archive(ctx context.Context, chatID int64, sess *session) {
	if sess == nil {
		return
	}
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
	// Under the session's turn lock, so a turn still finishing commits first.
	sess.busy.Lock()
	defer sess.busy.Unlock()
	history = sess.snapshot()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), archiveTimeout)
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
		t.record(ctx, chatID, transcript.RoleAssistant, transcript.SourceFlush, reply, 0)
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
