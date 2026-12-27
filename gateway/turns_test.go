package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arcbjorn/odin/model"
	"github.com/arcbjorn/odin/transcript"
)

// heldAgent answers when it is told to, and ends when its context does, as the real one.
type heldAgent struct {
	mu      sync.Mutex
	asked   []string
	begun   chan string
	release chan struct{}
	steps   []model.Message // what it did before it ended without an answer
}

func newHeldAgent() *heldAgent {
	return &heldAgent{begun: make(chan string, 20), release: make(chan struct{}, 20)}
}

func (h *heldAgent) Run(ctx context.Context, history []model.Message) (string, []model.Message, error) {
	last := history[len(history)-1].Content
	h.mu.Lock()
	h.asked = append(h.asked, last)
	steps := h.steps
	h.mu.Unlock()
	h.begun <- last
	done := append([]model.Message(nil), history...)
	select {
	case <-h.release:
		reply := "answer to " + last
		return reply, append(done, model.Message{Role: model.RoleAssistant, Content: reply}), nil
	case <-ctx.Done():
		return "", append(done, steps...), fmt.Errorf("turn 2: %w", ctx.Err())
	}
}

func (h *heldAgent) all() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.asked...)
}

// respond takes a message and waits for the answer.
func (t *Telegram) respond(_ context.Context, chatID int64, text string) {
	t.take(chatID, input{text: text})
	t.running.Wait()
}

func says(id int64, text string) update {
	u := makeUpdate(id, 7, 7, text)
	u.Message.MessageID = id
	return u
}

func expectSent(t *testing.T, fake *fakeTelegram, want ...string) {
	t.Helper()
	waitUntil(t, fmt.Sprintf("%q", want), func() bool { return len(fake.messages()) >= len(want) })
	got := fake.messages()
	for i := range want {
		if i >= len(got) || !strings.HasPrefix(got[i], want[i]) {
			t.Fatalf("sent %q, want %q", got, want)
		}
	}
}

// Each message had a goroutine of its own, and they raced: of a long paste, which Telegram splits, the
// second half was answered first in every third round.
func TestMessagesAreAnsweredInOrder(t *testing.T) {
	for range 50 {
		agent := &fakeAgent{reply: "ok"}
		g, fake := newGateway(t, agent, []int64{7})
		for i := range int64(4) {
			g.handle(context.Background(), says(i+1, fmt.Sprint("part ", i)))
		}
		waitUntil(t, "all answers", func() bool { return len(fake.messages()) == 4 })
		agent.mu.Lock()
		for i, call := range agent.calls {
			if got := call[len(call)-1].Content; got != fmt.Sprint("part ", i) {
				t.Fatalf("turn %d got %q", i, got)
			}
		}
		agent.mu.Unlock()
	}
}

// A turn without an end kept everything waiting, the command that should help included.
func TestANewConversationDoesNotWait(t *testing.T) {
	agent := newHeldAgent()
	g, fake := newGateway(t, agent, []int64{7})
	g.transcript = openTranscript(t)
	ctx := context.Background()

	g.handle(ctx, says(1, "log my dinner"))
	<-agent.begun
	g.handle(ctx, says(2, "and my lunch"))
	g.handle(ctx, says(3, "/new"))
	expectSent(t, fake, "Context cleared. What you sent before is still being worked on")

	// What comes now belongs to the new conversation, and does not wait for the old one.
	g.handle(ctx, says(4, "a new topic"))
	if got := <-agent.begun; got != "a new topic" {
		t.Fatalf("it works on %q", got)
	}
	// Nothing that was sent before is lost.
	for range 4 {
		agent.release <- struct{}{}
	}
	waitUntil(t, "all answers", func() bool { return len(fake.messages()) == 4 })
	if got := strings.Join(fake.messages(), "|"); !strings.Contains(got, "answer to log my dinner") || !strings.Contains(got, "answer to and my lunch") {
		t.Errorf("%q", got)
	}
	if h := g.session(7).snapshot(); len(h) != 2 || h[0].Content != "a new topic" {
		t.Errorf("the new conversation is %+v", h)
	}
}

func TestStopEndsATurnAndSaysWhatWasDone(t *testing.T) {
	agent := newHeldAgent()
	agent.steps = []model.Message{
		{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "a", Name: "exec", Input: json.RawMessage(`{"sql":"INSERT INTO meals"}`)}, {ID: "b", Name: "query", Input: json.RawMessage(`{}`)}}},
		{Role: model.RoleTool, ToolCallID: "a", Name: "exec", Content: "OK: 1 row(s) affected."},
		{Role: model.RoleTool, ToolCallID: "b", Name: "query", Content: "Error: no such column"},
	}
	g, fake := newGateway(t, agent, []int64{7})
	ctx := context.Background()

	g.handle(ctx, says(1, "/stop"))
	expectSent(t, fake, "Nothing is running.")

	g.handle(ctx, says(2, "log my dinner"))
	<-agent.begun
	g.handle(ctx, says(3, "/stop"))
	expectSent(t, fake, "Nothing is running.", "Stopped.")
	if got := fake.messages()[1]; !strings.HasSuffix(got, "Done before that, and not lost: exec.") {
		t.Errorf("%q", got)
	}

	// The agent knows it too, or it would log the dinner twice.
	h := g.session(7).snapshot()
	if len(h) != 2 || h[0].Content != "log my dinner" || !strings.Contains(h[1].Content, "- exec {\"sql\":\"INSERT INTO meals\"}: OK: 1 row(s) affected.") || strings.Contains(h[1].Content, "no such column") {
		t.Errorf("%+v", h)
	}
}

func TestATurnHasALimit(t *testing.T) {
	agent := newHeldAgent()
	g, fake := newGateway(t, agent, []int64{7})
	g.turnLimit = 30 * time.Millisecond
	g.respond(context.Background(), 7, "think for ever")
	if got := fake.messages(); len(got) != 1 || !strings.HasPrefix(got[0], "Stopped, because there was no answer after") {
		t.Errorf("%q", got)
	}
}

func TestAnEmptyAnswerIsNotSilence(t *testing.T) {
	g, fake := newGateway(t, &fakeAgent{reply: " \n"}, []int64{7})
	g.respond(context.Background(), 7, "hello")
	if got := fake.messages(); len(got) != 1 || !strings.Contains(got[0], "the model gave no answer") {
		t.Errorf("%q", got)
	}
}

// run starts a gateway on a transcript, as a process does, and returns what stops it and waits.
func run(t *testing.T, agent Agent, store *transcript.Store, grace time.Duration, outboxPath string) (*Telegram, *fakeTelegram, func()) {
	t.Helper()
	g, fake := newGateway(t, agent, []int64{7})
	g.transcript, g.grace = store, grace
	if outboxPath != "" {
		g.outbox = newOutbox(outboxPath, quiet())
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = g.Run(ctx) }()
	stop := sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(stop)
	waitUntil(t, "the first poll", func() bool { return fake.pollCalls() > 0 })
	return g, fake, stop
}

// A restart in the middle of an answer lost the question: nobody answered it, and nobody said so.
func TestARestartAnswersWhatWasOpen(t *testing.T) {
	store := openTranscript(t)
	ctx := context.Background()

	first := newHeldAgent()
	g, fake, stop := run(t, first, store, 20*time.Millisecond, "")
	g.handle(ctx, says(1, "remember the bike"))
	<-first.begun
	first.release <- struct{}{}
	expectSent(t, fake, "answer to remember the bike")
	g.handle(ctx, says(2, "log my dinner"))
	<-first.begun
	g.handle(ctx, says(3, "and my lunch"))
	stop()
	if got := fake.messages(); len(got) != 1 {
		t.Fatalf("its end is no failure to report: %q", got)
	}

	second := newHeldAgent()
	g, fake, stop = run(t, second, store, 20*time.Millisecond, "")
	if got := <-second.begun; !strings.HasPrefix(got, "log my dinner\n\n[system: you were restarted") {
		t.Fatalf("it works on %q", got)
	}
	second.release <- struct{}{}
	if got := <-second.begun; got != "and my lunch" { // that one had not begun
		t.Fatalf("it works on %q", got)
	}
	second.release <- struct{}{}
	expectSent(t, fake, "answer to log my dinner", "answer to and my lunch")
	if h := g.session(7).snapshot(); len(h) != 6 || h[0].Content != "remember the bike" {
		t.Errorf("%+v", h)
	}
	// Telegram sends a message again that was not confirmed.
	g.handle(ctx, says(3, "and my lunch"))
	g.handle(ctx, says(4, "something new"))
	if got := <-second.begun; got != "something new" {
		t.Fatalf("it answers twice: %q", got)
	}
	second.release <- struct{}{}
	expectSent(t, fake, "answer to log", "answer to and", "answer to something new")
	stop()

	third := newHeldAgent()
	_, fake, stop = run(t, third, store, 0, "")
	time.Sleep(50 * time.Millisecond)
	stop()
	if got := third.all(); len(got) != 0 || len(fake.messages()) != 0 {
		t.Errorf("all is answered, and it works on %q and says %q", got, fake.messages())
	}
}

// "Look before you write" is a request to a model. What had run is known, so it is told exactly that.
func TestWhatWasDoneIsKnownAfterARestart(t *testing.T) {
	store := openTranscript(t)
	first := newHeldAgent()
	first.steps = []model.Message{
		{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "a", Name: "exec", Input: json.RawMessage(`{"sql":"INSERT INTO meals"}`)}}},
		{Role: model.RoleTool, ToolCallID: "a", Name: "exec", Content: "OK: 1 row(s) affected."},
	}
	g, _, stop := run(t, first, store, 0, "")
	g.handle(context.Background(), says(1, "log my dinner"))
	<-first.begun
	g.handle(context.Background(), says(2, "and my lunch"))
	stop()

	second := newHeldAgent()
	_, _, stop = run(t, second, store, 0, "")
	defer stop()
	if got := <-second.begun; !strings.HasPrefix(got, "log my dinner\n") || !strings.Contains(got, `- exec {"sql":"INSERT INTO meals"}: OK: 1 row(s) affected.`) {
		t.Errorf("%q", got)
	}
	second.release <- struct{}{}
	if got := <-second.begun; got != "and my lunch" {
		t.Errorf("%q", got)
	}
}

// An answer was matched to the oldest open message. One that came out of turn made the next start do the
// wrong thing again and forget the right one.
func TestAnAnswerBelongsToItsMessage(t *testing.T) {
	ctx := context.Background()
	t.Run("a new conversation overtakes", func(t *testing.T) {
		store, first := openTranscript(t), newHeldAgent()
		g, fake, stop := run(t, first, store, 0, "")
		g.handle(ctx, says(1, "log my dinner"))
		<-first.begun
		g.handle(ctx, says(2, "/new"))
		expectSent(t, fake, "Context cleared.")
		g.handle(ctx, says(3, "a new topic"))
		<-first.begun
		first.release <- struct{}{}
		waitUntil(t, "an answer", func() bool { return len(fake.messages()) == 2 })
		answered := strings.TrimPrefix(fake.messages()[1], "answer to ") // both wait for the same signal
		stop()

		open := map[string]string{"log my dinner": "a new topic", "a new topic": "log my dinner"}[answered]
		second := newHeldAgent()
		_, fake, stop = run(t, second, store, time.Second, "")
		if got := <-second.begun; !strings.HasPrefix(got, open) {
			t.Errorf("answered was %q, and it works on %q", answered, got)
		}
		second.release <- struct{}{}
		expectSent(t, fake, "answer to "+open)
		stop()

		g, fake, stop = run(t, &fakeAgent{reply: "ok"}, store, time.Second, "")
		defer stop()
		if h := g.session(7).snapshot(); len(h) != 2 || !strings.HasPrefix(h[0].Content, "a new topic") {
			t.Errorf("the conversation before the reset is back: %+v", h)
		}
		if got := fake.messages(); len(got) > 0 {
			t.Errorf("%q", got)
		}
	})
	t.Run("a voice note behind it", func(t *testing.T) {
		store, first := openTranscript(t), newHeldAgent()
		g, _, stop := run(t, first, store, 0, "")
		g.handle(ctx, says(1, "log my dinner"))
		<-first.begun
		var voice update
		if err := json.Unmarshal([]byte(`{"message":{"message_id":2,"from":{"id":7},"chat":{"id":7},"voice":{"file_id":"abc","duration":3}}}`), &voice); err != nil {
			t.Fatal(err)
		}
		g.handle(ctx, voice)
		stop()

		second := newHeldAgent()
		_, fake, stop := run(t, second, store, time.Second, "")
		if got := <-second.begun; !strings.HasPrefix(got, "log my dinner") {
			t.Errorf("it works on %q", got)
		}
		second.release <- struct{}{}
		waitUntil(t, "both", func() bool { return len(fake.messages()) == 2 })
		stop()
		if got := strings.Join(fake.messages(), "|"); !strings.Contains(got, "answer to log my dinner") || !strings.Contains(got, "I was stopped before I heard this") {
			t.Errorf("%q", got)
		}
	})
	t.Run("the first answer waits in the outbox", func(t *testing.T) {
		store, path := openTranscript(t), filepath.Join(t.TempDir(), "outbox.json")
		first := newHeldAgent()
		g, fake, stop := run(t, first, store, 0, path)
		fake.setFailSends(true, 0)
		g.handle(ctx, says(1, "log my dinner"))
		<-first.begun
		g.handle(ctx, says(2, "and my lunch"))
		first.release <- struct{}{}
		<-first.begun
		stop()

		second := newHeldAgent()
		g2, fake, stop := run(t, second, store, time.Second, path)
		if got := <-second.begun; !strings.HasPrefix(got, "and my lunch") {
			t.Errorf("it works on %q", got)
		}
		if h := g2.session(7).snapshot(); len(h) != 2 || h[0].Content != "log my dinner" || !strings.HasPrefix(h[1].Content, "(answered") {
			t.Errorf("%+v", h)
		}
		second.release <- struct{}{}
		waitUntil(t, "both", func() bool { return len(fake.messages()) == 2 })
		stop()
		if got := second.all(); len(got) != 1 {
			t.Errorf("it worked on %q", got)
		}
	})
	t.Run("a button twice", func(t *testing.T) {
		store := openTranscript(t)
		tap := update{UpdateID: 40}
		if err := json.Unmarshal([]byte(`{"callback_query":{"id":"x","from":{"id":7},"message":{"message_id":9,"chat":{"id":7}},"data":"v:2"}}`), &tap); err != nil {
			t.Fatal(err)
		}
		first := &fakeAgent{reply: "noted"}
		g, fake, stop := run(t, first, store, time.Second, "")
		g.handle(ctx, tap)
		expectSent(t, fake, "noted")
		stop()
		again := &fakeAgent{reply: "noted"}
		g, _, stop = run(t, again, store, time.Second, "")
		g.handle(ctx, tap) // not confirmed before the end
		stop()
		if again.callCount() != 0 {
			t.Error("it counts twice")
		}
	})
}

// Telegram hangs just while the process stops. The work is done, so the answer waits, and not the question.
func TestAnAnswerThatCannotGoOutIsKept(t *testing.T) {
	store, path := openTranscript(t), filepath.Join(t.TempDir(), "outbox.json")
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "Message") || strings.HasSuffix(r.URL.Path, "/getUpdates") {
			select {
			case <-hang:
			case <-r.Context().Done():
			}
			return
		}
		io.WriteString(w, `{"ok":true,"result":[]}`)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(hang) })
	g := newRawGateway(t, srv)
	g.allowed, g.agent, g.transcript, g.outbox, g.grace = map[int64]bool{7: true}, &fakeAgent{reply: "logged"}, store, newOutbox(path, quiet()), 50*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = g.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	g.handle(ctx, says(1, "log my dinner"))
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	if open, err := store.Waiting(context.Background(), 7, time.Now().Add(-time.Hour)); err != nil || len(open) != 0 || g.outbox.pending() != 1 {
		t.Errorf("%d wait to be sent, %+v to be answered, %v", g.outbox.pending(), open, err)
	}
}

// Telegram keeps for a day what was not confirmed. The conversation is only rebuilt from the last hours.
func TestAMessageIsKnownForADay(t *testing.T) {
	store := openTranscript(t)
	_ = store.Record(context.Background(), transcript.Entry{At: time.Now().Add(-9 * time.Hour), ChatID: 7, Role: transcript.RoleUser, Source: transcript.SourceChat, Text: "log my dinner", MessageID: 1})
	agent := &fakeAgent{reply: "logged"}
	g, _, stop := run(t, agent, store, time.Second, "")
	g.handle(context.Background(), says(1, "log my dinner"))
	stop()
	if agent.callCount() != 0 {
		t.Error("it is logged twice")
	}
}

// After /new, the answer that takes too long is one of the conversation before.
func TestStopReachesTheConversationBefore(t *testing.T) {
	agent := newHeldAgent()
	g, fake := newGateway(t, agent, []int64{7})
	ctx := context.Background()
	g.handle(ctx, says(1, "think for ever"))
	<-agent.begun
	g.handle(ctx, says(2, "/new"))
	expectSent(t, fake, "Context cleared.")
	g.handle(ctx, says(3, "/stop"))
	expectSent(t, fake, "Context cleared.", "Stopped.")
}

// It may be the message that ends the process, by using all of its memory say.
func TestAMessageIsTakenUpOnce(t *testing.T) {
	store := openTranscript(t)
	for start := range 4 {
		agent := newHeldAgent()
		agent.steps = []model.Message{{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "a", Name: "exec", Input: json.RawMessage(`{}`)}}},
			{Role: model.RoleTool, ToolCallID: "a", Name: "exec", Content: "OK"}}
		g, fake, stop := run(t, agent, store, 0, "")
		switch start {
		case 0:
			g.handle(context.Background(), says(1, "the deadly one"))
			<-agent.begun
		case 1:
			<-agent.begun
		case 2:
			expectSent(t, fake, "I was stopped twice while I worked on this, so I left it: “the deadly one”. Parts of it may be done.")
			// He sends it again, and the agent has to know.
			if h := g.session(7).snapshot(); len(h) != 2 || h[0].Content != "the deadly one" || strings.Count(h[1].Content, "- exec {}: OK") != 2 {
				t.Errorf("%+v", h)
			}
		case 3:
			time.Sleep(50 * time.Millisecond)
			if got := fake.messages(); len(got) > 0 {
				t.Errorf("it says so again: %q", got)
			}
		}
		stop()
		if start > 1 && len(agent.all()) > 0 {
			t.Errorf("start %d works on it", start)
		}
	}
}

func TestAnOldMessageIsNotAnsweredOutOfNowhere(t *testing.T) {
	store := openTranscript(t)
	_ = store.Record(context.Background(), transcript.Entry{At: time.Now().Add(-9 * time.Hour), ChatID: 7, Role: transcript.RoleUser, Source: transcript.SourceChat, Text: "is it raining?", MessageID: 1, Waits: true})
	agent := newHeldAgent()
	_, fake, _ := run(t, agent, store, 0, "")
	expectSent(t, fake, "I was stopped before I answered this: “is it raining?”. Send it again if it still matters.")
	if len(agent.all()) > 0 {
		t.Error("it answers")
	}
}

func TestAnAnswerInTheOutboxIsAnAnswer(t *testing.T) {
	store, path := openTranscript(t), filepath.Join(t.TempDir(), "outbox.json")
	agent := &fakeAgent{reply: "logged"}
	g, fake, stop := run(t, agent, store, time.Second, path)
	fake.setFailSends(true, 0)
	g.handle(context.Background(), says(1, "log my dinner"))
	waitUntil(t, "the outbox", func() bool { return g.outbox.pending() == 1 })
	stop()

	again := &fakeAgent{reply: "logged twice"}
	_, fake, stop = run(t, again, store, time.Second, path)
	expectSent(t, fake, "logged")
	stop()
	if again.callCount() != 0 {
		t.Error("it did the work again")
	}
}

// He cleared a confused conversation, a deploy followed, and it was back.
func TestARestartKeepsAReset(t *testing.T) {
	store := openTranscript(t)
	agent := &fakeAgent{reply: "ok"}
	g, fake, stop := run(t, agent, store, time.Second, "")
	ctx := context.Background()
	for i, text := range []string{"the old topic", "/model", "/new", "the new topic"} {
		g.handle(ctx, says(int64(i+1), text))
		waitUntil(t, text, func() bool { return len(fake.messages()) == i+1 })
	}
	stop()

	g, _, stop = run(t, &fakeAgent{reply: "ok"}, store, time.Second, "")
	var h []model.Message
	waitUntil(t, "the conversation", func() bool { h = g.session(7).snapshot(); return len(h) > 0 })
	stop()
	if len(h) != 2 || h[0].Content != "the new topic" || h[1].Content != "ok" {
		t.Errorf("%+v", h)
	}
}

// An answer that is nearly done gets the time.
func TestStoppingWaitsForAnAnswer(t *testing.T) {
	agent := newHeldAgent()
	g, fake, stop := run(t, agent, openTranscript(t), 5*time.Second, "")
	g.handle(context.Background(), says(1, "a question"))
	<-agent.begun
	time.AfterFunc(100*time.Millisecond, func() { agent.release <- struct{}{} })
	begin := time.Now()
	stop()
	if got := fake.messages(); len(got) != 1 || got[0] != "answer to a question" || time.Since(begin) > 3*time.Second {
		t.Errorf("after %s: %q", time.Since(begin), got)
	}
}

// "Finished 10 minutes ago" is about the time it was written, not the time its turn comes.
func TestAMessageThatWaitedHasItsTime(t *testing.T) {
	agent := &fakeAgent{reply: "ok"}
	g, _ := newGateway(t, agent, []int64{7})
	g.loc = time.UTC
	at := time.Now().Add(-10 * time.Minute)
	g.take(7, input{text: "finished 10 minutes ago", at: at})
	g.take(7, input{text: "now", at: time.Now()})
	g.running.Wait()
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if got := agent.calls[0][0].Content; got != at.UTC().Format("[local time: Mon 2006-01-02 15:04 -07:00]")+"\nfinished 10 minutes ago" {
		t.Errorf("%q", got)
	}
	if got := agent.calls[1][2].Content; got != "now" {
		t.Errorf("the agent loop does that: %q", got)
	}
}

func TestPicturesAreNotIgnored(t *testing.T) {
	agent := &fakeAgent{reply: "logged"}
	g, fake := newGateway(t, agent, []int64{7})
	g.transcript = openTranscript(t)
	send := func(from int64, message string) {
		var u update
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"message":{"message_id":%d,"from":{"id":%d},"chat":{"id":%d},%s}}`, len(message), from, from, message)), &u); err != nil {
			t.Fatal(err)
		}
		g.handle(context.Background(), u)
	}
	send(7, `"photo":[{"file_id":"x"}],"caption":"log this lunch, 700 kcal"`)
	expectSent(t, fake, "logged")
	agent.mu.Lock()
	if got := agent.calls[0][0].Content; got != "[sent with a picture or file that you cannot see]\nlog this lunch, 700 kcal" {
		t.Errorf("%q", got)
	}
	agent.mu.Unlock()

	send(7, `"document":{"file_id":"x"}`)
	expectSent(t, fake, "logged", "I can only read text")
	// An album comes as one message for every picture, and one answer is enough.
	send(7, `"media_group_id":"a","photo":[{"file_id":"1"}]`)
	send(7, `"media_group_id":"a","photo":[{"file_id":"22"}]`)
	send(7, `"sticker":{"file_id":"x"}`)
	send(9, `"photo":[{"file_id":"x"}],"caption":"from a stranger"`)
	time.Sleep(100 * time.Millisecond)
	if got := fake.messages(); len(got) != 3 || agent.callCount() != 1 {
		t.Errorf("%q after %d turns", got, agent.callCount())
	}
}

// Of a rate limit only the log knew, and a confirmation that got lost sent the answer twice.
func TestSendingTellsFailuresApart(t *testing.T) {
	type answer struct {
		status int
		body   string
	}
	fine := answer{200, `{"ok":true,"result":{"message_id":1}}`}
	for name, test := range map[string]struct {
		answers []answer
		want    string // the methods that were called
		queued  int
	}{
		"a rate limit":          {[]answer{{429, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":1}}`}, fine}, "rich rich", 0},
		"a long one":            {[]answer{{429, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":600}}`}}, "rich", 1},
		"an outage":             {[]answer{{502, `<html>Bad Gateway</html>`}, {502, `<html>`}}, "rich rich rich plain plain plain", 1},
		"only as rich text":     {[]answer{{500, `{"ok":false,"error_code":500}`}, {500, `{"ok":false,"error_code":500}`}, {500, `{"ok":false,"error_code":500}`}, fine}, "rich rich rich plain", 0},
		"a short one":           {[]answer{{500, `{"ok":false,"error_code":500,"description":"Internal"}`}, fine}, "rich rich", 0},
		"it cannot be rendered": {[]answer{{400, `{"ok":false,"error_code":400,"description":"Bad Request: can't parse"}`}, fine}, "rich plain", 0},
		// Whether it arrived is not known. Asking again at once would double most of them.
		"the confirmation is lost": {[]answer{{0, ""}}, "rich", 1},
	} {
		var mu sync.Mutex
		var called []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "Message") {
				io.WriteString(w, `{"ok":true,"result":[]}`)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			called = append(called, map[bool]string{true: "rich", false: "plain"}[strings.HasSuffix(r.URL.Path, "/sendRichMessage")])
			next := test.answers[min(len(called), len(test.answers))-1]
			if next.status == 0 {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(next.status)
			io.WriteString(w, next.body)
		}))
		g := newRawGateway(t, srv)
		g.reply(1, 0, "the answer")
		srv.Close() // and with it every handler
		if got := strings.Join(called, " "); got != test.want || g.outbox.pending() != test.queued {
			t.Errorf("%s: called %q, %d queued", name, got, g.outbox.pending())
		}
	}
}

// The grace is for what is nearly done. A message that still waits would only begin to be interrupted.
func TestNothingNewBeginsWhileStopping(t *testing.T) {
	store := openTranscript(t)
	agent := newHeldAgent()
	g, fake, stop := run(t, agent, store, 5*time.Second, "")
	g.handle(context.Background(), says(1, "a question"))
	<-agent.begun
	g.handle(context.Background(), says(2, "another one"))
	time.AfterFunc(50*time.Millisecond, func() { agent.release <- struct{}{} })
	stop()
	if got := agent.all(); len(got) != 1 || len(fake.messages()) != 1 {
		t.Errorf("it began %q", got)
	}
	next := newHeldAgent()
	_, _, stop = run(t, next, store, 0, "")
	defer stop()
	if got := <-next.begun; !strings.HasPrefix(got, "another one") {
		t.Errorf("%q", got)
	}
}

// Odin asks "shall I book the 9:40?" after a long turn, and must still know it when he says yes.
func TestAConversationDoesNotExpireWhileItIsWorkedOn(t *testing.T) {
	agent := newHeldAgent()
	g, fake := newGateway(t, agent, []int64{7})
	g.sessionTTL = 40 * time.Millisecond
	g.handle(context.Background(), says(1, "find me a train"))
	<-agent.begun
	time.Sleep(60 * time.Millisecond)
	g.sweepExpired()
	agent.release <- struct{}{}
	expectSent(t, fake, "answer to find me a train")
	g.mu.Lock()
	sess := g.sessions[7]
	g.mu.Unlock()
	if sess == nil || len(sess.snapshot()) != 2 {
		t.Error("the conversation is gone")
	}
}
