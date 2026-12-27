package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/odin/agent"
	"github.com/arcbjorn/odin/model"
	"github.com/arcbjorn/odin/transcript"
)

const (
	// defaultTurnLimit ends a turn that does not come to an end by itself. Until then the
	// chat shows "typing…", and everything sent after it waits.
	defaultTurnLimit = 10 * time.Minute

	// afterGrace is what turns get to return once their context has ended.
	afterGrace = 5 * time.Second

	// stampAfter is how old a message may be before it carries its own time. For a younger
	// one the time at which its turn begins says the same.
	stampAfter = time.Minute
)

// Why a turn ended before it was done.
var (
	errStopped  = errors.New("stopped by the user")
	errTooLong  = errors.New("it took too long")
	errShutdown = errors.New("the process stops")
)

// input is one message that the agent has to answer.
type input struct {
	id   int64 // as the transcript knows it, see transcript.Entry.MessageID
	text string
	at   time.Time
}

// enqueue runs work after everything else that this conversation is still busy with, in the
// order of arrival. One thing at a time: two turns at once would end up in one history.
func (t *Telegram) enqueue(sess *session, work func()) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.waiting = append(sess.waiting, work)
	if sess.working {
		return
	}
	sess.working = true
	t.spawn(func() {
		for {
			sess.mu.Lock()
			if len(sess.waiting) == 0 {
				sess.working = false
				sess.mu.Unlock()
				return
			}
			next := sess.waiting[0]
			sess.waiting = sess.waiting[1:]
			sess.mu.Unlock()
			next()
		}
	})
}

// spawn runs work beside the polling. Run waits for it before it returns.
func (t *Telegram) spawn(work func()) {
	t.running.Add(1)
	go func() {
		defer t.running.Done()
		work()
	}()
}

// drain waits for what is being worked on, and interrupts it when the grace is over. What is not
// answered then is in the transcript, where the next start finds it.
func (t *Telegram) drain() {
	t.stopping.Store(true)
	defer t.endWork(errShutdown)
	done := make(chan struct{})
	go func() { t.running.Wait(); close(done) }()
	select {
	case <-done:
		return
	case <-time.After(t.grace):
	}
	t.log.Warn("stopping while a message is worked on; the next start takes it up")
	t.endWork(errShutdown)
	select {
	case <-done:
	case <-time.After(afterGrace):
	}
}

// isCommand reports whether the gateway answers a message itself.
func isCommand(text string) bool {
	name, _, _ := strings.Cut(strings.TrimSpace(text), " ")
	switch name {
	case "/start", "/new", "/stop", "/model":
		return true
	}
	return false
}

// take gives a message to whoever answers it, and returns at once.
//
// The conversation that it belongs to is decided here and not when its turn comes: what is sent
// after /new belongs to the new one, also while the old one is still being worked on.
func (t *Telegram) take(chatID int64, in input) {
	if isCommand(in.text) {
		// Not in the queue: a command is wanted most when an answer does not come.
		answer := t.command(chatID, in.text)
		t.spawn(func() {
			defer t.holdTyping(t.work, chatID)()
			t.say(chatID, answer())
		})
		return
	}

	sess := t.session(chatID)
	// From now on, the wait for other turns included: the indicator is the only sign the user
	// gets that a follow-up was received at all.
	stopTyping := t.holdTyping(t.work, chatID)
	t.enqueue(sess, func() {
		defer stopTyping()
		t.turn(sess, chatID, in)
	})
}

// say sends what the gateway itself has to say. It is no part of the conversation.
func (t *Telegram) say(chatID int64, text string) {
	_ = t.deliver(t.work, message{ChatID: chatID, Text: text, Source: transcript.SourceCommand})
}

// command does what has to be done at once, and returns what is left: work that may take a
// while, with the answer as its result.
func (t *Telegram) command(chatID int64, text string) (answer func() string) {
	name, args, _ := strings.Cut(strings.TrimSpace(text), " ")
	switch name {
	case "/start", "/new":
		// /new is the single "clear the chat" command; /start is what Telegram
		// sends when a chat is first opened. Both delete the tracked messages
		// and reset the conversation.
		cleared, messages := t.detach(chatID)
		return func() string {
			for _, id := range messages {
				t.deleteMessage(t.work, chatID, id)
			}
			return t.contextResetReport(cleared)
		}
	case "/stop":
		stopped := t.stopTurn(chatID)
		return func() string {
			if stopped {
				return "" // the turn itself says what it had done
			}
			return "Nothing is running."
		}
	default:
		return func() string { return t.handleModel(t.work, strings.TrimSpace(args)) }
	}
}

// stopTurn ends the turn that a chat waits for, and reports whether there was one. After a /new
// that can still be one of the conversation before.
func (t *Telegram) stopTurn(chatID int64) bool {
	t.mu.Lock()
	candidates := append([]*session(nil), t.detached[chatID]...)
	if sess := t.sessions[chatID]; sess != nil {
		candidates = append(candidates, sess)
	}
	t.mu.Unlock()
	for _, sess := range slices.Backward(candidates) {
		sess.mu.Lock()
		stop := sess.stop
		sess.mu.Unlock()
		if stop != nil {
			stop(errStopped)
			return true
		}
	}
	return false
}

// turn lets the agent answer one message.
func (t *Telegram) turn(sess *session, chatID int64, in input) {
	if t.stopping.Load() {
		return // it stays unanswered in the transcript, and the next start takes it up
	}
	t.note(chatID, in.id, "begun", (*transcript.Store).Begun)
	ctx, stop := context.WithCancelCause(t.work)
	defer stop(nil)
	ctx, cancel := context.WithTimeoutCause(ctx, t.turnLimit, errTooLong)
	defer cancel()
	sess.running(stop)
	defer sess.running(nil)

	text := in.text
	if !in.at.IsZero() && time.Since(in.at) > stampAfter {
		text = agent.StampTime(text, in.at.In(t.loc))
	}
	// Work on a copy: the turn runs outside the session lock because it can
	// take tens of seconds, and holding a lock that long would block the TTL
	// check for every other chat.
	before := sess.snapshot()
	history := append(before, model.Message{Role: model.RoleUser, Content: text})

	reply, updated, err := t.agent.Run(ctx, history)
	if err == nil && strings.TrimSpace(reply) == "" {
		err = errors.New("the model gave no answer")
	}
	if err == nil {
		sess.commit(updated, time.Now())
		t.reply(chatID, in.id, reply)
		return
	}

	cause := context.Cause(ctx)
	forUser, forAgent := stepsDone(updated, len(history))
	if forAgent != "" {
		t.note(chatID, in.id, "done", func(s *transcript.Store, ctx context.Context, chatID, messageID int64) error {
			return s.Done(ctx, chatID, messageID, forAgent)
		})
	}
	if errors.Is(cause, errShutdown) {
		t.log.Warn("interrupted while a message was worked on", "chat_id", chatID)
		return
	}
	t.log.Error("agent run failed", "chat_id", chatID, "error", err, "cause", cause)
	// Report the blocker rather than going quiet. A guardrail stop or a
	// dead provider must be visible to the user, not swallowed.
	switch {
	case errors.Is(cause, errStopped):
		reply = "Stopped."
	case errors.Is(cause, errTooLong):
		reply = fmt.Sprintf("Stopped, because there was no answer after %s.", humanDuration(t.turnLimit))
	case strings.TrimSpace(reply) == "":
		reply = "Something went wrong: " + err.Error()
	}

	// What the tools did stays done, so the agent has to know it, or it does it again when it is
	// asked again. It is told in words: the exchange itself may be what the provider refuses, and
	// would then break every message after this one.
	asked := history[len(history)-1]
	if len(updated) >= len(history) {
		asked = updated[len(history)-1] // with the time it was stamped with
	}
	sess.commit(append(before, asked, model.Message{Role: model.RoleAssistant, Content: reply + forAgent}), time.Now())
	t.reply(chatID, in.id, reply+forUser)
}

// Bounds of what the agent is told about a turn that failed.
const (
	maxStepsTold = 20
	maxStepRunes = 300
)

// stepsDone describes what the tools did in the messages from the given one on: for the user the
// names, for the agent what was asked and what came of it.
func stepsDone(messages []model.Message, from int) (forUser, forAgent string) {
	if from > len(messages) {
		return "", ""
	}
	calls := map[string]model.ToolCall{}
	counts := map[string]int{}
	var names, steps []string
	for _, m := range messages[from:] {
		for _, call := range m.ToolCalls {
			calls[call.ID] = call
		}
		if m.Role != model.RoleTool || strings.HasPrefix(m.Content, "Error: ") {
			continue
		}
		if counts[m.Name] == 0 {
			names = append(names, m.Name)
		}
		counts[m.Name]++
		steps = append(steps, fmt.Sprintf("- %s %s: %s", m.Name, clip(string(calls[m.ToolCallID].Input)), clip(m.Content)))
	}
	if len(steps) == 0 {
		return "", ""
	}
	for i, name := range names {
		if counts[name] > 1 {
			names[i] = fmt.Sprintf("%s (%d times)", name, counts[name])
		}
	}
	if len(steps) > maxStepsTold {
		steps = steps[len(steps)-maxStepsTold:]
	}
	return "\n\nDone before that, and not lost: " + strings.Join(names, ", ") + ".",
		"\n\n[system: these steps had run before it ended. They are done, do not repeat them:\n" + strings.Join(steps, "\n") + "]"
}

func clip(text string) string {
	runes := []rune(strings.Join(strings.Fields(text), " "))
	if len(runes) > maxStepRunes {
		return string(runes[:maxStepRunes]) + "…"
	}
	return string(runes)
}

// running remembers how to end the turn that runs. Nil says that none does.
func (s *session) running(stop context.CancelCauseFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stop = stop
}

// busy reports whether the conversation is being worked on.
func (s *session) busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.working
}
