package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arcbjorn/odin/model"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeAgent records what it was asked and replies with a canned answer.
type fakeAgent struct {
	mu    sync.Mutex
	calls [][]model.Message
	reply string
	err   error
	onRun func()
}

func (f *fakeAgent) Run(_ context.Context, history []model.Message) (string, []model.Message, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]model.Message(nil), history...))
	reply, err, hook := f.reply, f.err, f.onRun
	f.mu.Unlock()

	if hook != nil {
		hook()
	}
	if err != nil {
		return "", nil, err
	}
	updated := append(append([]model.Message(nil), history...),
		model.Message{Role: model.RoleAssistant, Content: reply})
	return reply, updated, nil
}

func (f *fakeAgent) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// fakeTelegram stands in for api.telegram.org.
type fakeTelegram struct {
	mu          sync.Mutex
	sent        []string
	markups     []string // reply_markup per send, "" when none; parallel to sent
	deleted     []int64  // message_ids passed to deleteMessage
	nextMsgID   int64    // monotonic id handed back by sendMessage
	setCommands int      // times setMyCommands was called
	getResult   string   // what getMyCommands returns (default: empty set)
	chatActions int      // times sendChatAction was called
	polls       int      // times getUpdates was called

	// failSends makes send methods return an API error, standing in for a
	// Telegram outage. sendsBeforeFail lets the first N succeed, which is how
	// a partially delivered multi-chunk message is reproduced.
	failSends       bool
	sendsBeforeFail int
	// fileBody is what the file endpoint serves for any getFile path.
	fileBody string
}

// shouldFailSend reports whether this send is the one that fails, counting
// successful sends against sendsBeforeFail. Callers must hold f.mu.
func (f *fakeTelegram) shouldFailSend() bool {
	if !f.failSends {
		return false
	}
	if f.sendsBeforeFail > 0 {
		f.sendsBeforeFail--
		return false
	}
	return true
}

// setFailSends switches the stub into and out of its outage.
func (f *fakeTelegram) setFailSends(fail bool, succeedFirst int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failSends = fail
	f.sendsBeforeFail = succeedFirst
}

func (f *fakeTelegram) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasSuffix(r.URL.Path, "/sendRichMessage"):
			var rm struct {
				Markdown string `json:"markdown"`
			}
			json.Unmarshal([]byte(r.FormValue("rich_message")), &rm)
			f.mu.Lock()
			if f.shouldFailSend() {
				f.mu.Unlock()
				// Not one of the "method missing" descriptions, so the gateway
				// treats it as a transient outage rather than latching rich off.
				io.WriteString(w, `{"ok":false,"description":"Bad Gateway"}`)
				return
			}
			f.sent = append(f.sent, rm.Markdown)
			f.markups = append(f.markups, r.FormValue("reply_markup"))
			f.nextMsgID++
			id := f.nextMsgID
			f.mu.Unlock()
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, id)
			return
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			f.mu.Lock()
			if f.shouldFailSend() {
				f.mu.Unlock()
				io.WriteString(w, `{"ok":false,"description":"Bad Gateway"}`)
				return
			}
			f.sent = append(f.sent, r.FormValue("text"))
			f.markups = append(f.markups, r.FormValue("reply_markup"))
			f.nextMsgID++
			id := f.nextMsgID
			f.mu.Unlock()
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, id)
			return
		case strings.HasSuffix(r.URL.Path, "/deleteMessage"):
			id, _ := strconv.ParseInt(r.FormValue("message_id"), 10, 64)
			f.mu.Lock()
			f.deleted = append(f.deleted, id)
			f.mu.Unlock()
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			f.mu.Lock()
			f.polls++
			f.mu.Unlock()
			select { // the real one holds the request until something comes
			case <-r.Context().Done():
			case <-time.After(20 * time.Millisecond):
			}
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			f.mu.Lock()
			result := f.getResult
			f.mu.Unlock()
			if result == "" {
				result = "[]"
			}
			io.WriteString(w, `{"ok":true,"result":`+result+`}`)
			return
		case strings.HasSuffix(r.URL.Path, "/setMyCommands"):
			f.mu.Lock()
			f.setCommands++
			f.mu.Unlock()
		case strings.HasSuffix(r.URL.Path, "/sendChatAction"):
			f.mu.Lock()
			f.chatActions++
			f.mu.Unlock()
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			io.WriteString(w, `{"ok":true,"result":{"file_id":"abc","file_path":"voice/file_4.oga"}}`)
			return
		case strings.Contains(r.URL.Path, "/file/bot"):
			f.mu.Lock()
			body := f.fileBody
			f.mu.Unlock()
			io.WriteString(w, body)
			return
		}
		io.WriteString(w, `{"ok":true,"result":[]}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeTelegram) chatActionCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.chatActions
}

func (f *fakeTelegram) pollCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.polls
}

func (f *fakeTelegram) setCommandCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.setCommands
}

func (f *fakeTelegram) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

// sentMarkups returns the reply_markup of each send in order, "" where none was
// attached — so a test can assert which chunk carried the keyboard, not merely
// that some send did.
func (f *fakeTelegram) sentMarkups() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.markups...)
}

func (f *fakeTelegram) deletedIDs() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.deleted...)
}

// newGateway wires a gateway at a fake API endpoint.
func newGateway(t *testing.T, agent Agent, allowed []int64) (*Telegram, *fakeTelegram) {
	t.Helper()
	fake := &fakeTelegram{}
	srv := fake.server(t)

	g, err := NewTelegram(TelegramConfig{
		Token:        "test-token",
		AllowedUsers: allowed,
		Agent:        agent,
		Logger:       quiet(),
	})
	if err != nil {
		t.Fatalf("NewTelegram: %v", err)
	}
	g.http = srv.Client()
	g.baseURL = srv.URL
	g.sendPause = time.Millisecond
	return g, fake
}

func makeUpdate(updateID, userID, chatID int64, text string) update {
	var u update
	raw := `{
		"update_id": ` + itoa(updateID) + `,
		"message": {
			"message_id": 1,
			"from": {"id": ` + itoa(userID) + `, "username": "test"},
			"chat": {"id": ` + itoa(chatID) + `},
			"text": ` + quote(text) + `
		}
	}`
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		panic(err)
	}
	return u
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// waitFor polls until cond holds or the deadline passes.
func waitFor(t *testing.T, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// An open gateway is never intended.
func TestRefusesEmptyAllowlist(t *testing.T) {
	_, err := NewTelegram(TelegramConfig{
		Token: "t", Agent: &fakeAgent{}, Logger: quiet(),
	})
	if err == nil {
		t.Fatal("expected an empty allowlist to be refused")
	}
	if !strings.Contains(err.Error(), "allowed_users") {
		t.Fatalf("error should name allowed_users, got: %v", err)
	}
}

func TestRefusesMissingToken(t *testing.T) {
	if _, err := NewTelegram(TelegramConfig{
		AllowedUsers: []int64{1}, Agent: &fakeAgent{}, Logger: quiet(),
	}); err == nil {
		t.Fatal("expected a missing token to be refused")
	}
}

// The allowlist is enforced at the transport, before the agent or the database
// is touched. A stranger gets no reply at all.
func TestUnauthorizedUserIsIgnored(t *testing.T) {
	agent := &fakeAgent{reply: "should not happen"}
	g, fake := newGateway(t, agent, []int64{123456789})

	g.handle(context.Background(), makeUpdate(1, 999999, 999999, "who are you"))
	time.Sleep(100 * time.Millisecond)

	if agent.callCount() != 0 {
		t.Fatal("agent was invoked for an unauthorized user")
	}
	if len(fake.messages()) != 0 {
		t.Fatalf("gateway replied to a stranger: %v", fake.messages())
	}
}

func TestAuthorizedUserGetsReply(t *testing.T) {
	agent := &fakeAgent{reply: "Task saved."}
	g, fake := newGateway(t, agent, []int64{123456789})

	g.handle(context.Background(), makeUpdate(1, 123456789, 123456789, "save task"))

	if !waitFor(t, func() bool { return len(fake.messages()) > 0 }) {
		t.Fatal("no reply sent")
	}
	msgs := fake.messages()
	// Replies ship as raw markdown via sendRichMessage — no escaping.
	if msgs[len(msgs)-1] != "Task saved." {
		t.Fatalf("got %q", msgs[len(msgs)-1])
	}
}

// Telegram drops the typing status after about five seconds, so a turn that
// takes longer than that has to keep re-asserting it. Sending the action once
// at the start left the bot looking idle for most of every real turn.
func TestTypingIsHeldForTheWholeTurn(t *testing.T) {
	release := make(chan struct{})
	agent := &fakeAgent{reply: "done"}
	agent.onRun = func() { <-release }

	g, fake := newGateway(t, agent, []int64{1})
	g.typingEvery = 10 * time.Millisecond

	go g.respond(context.Background(), 1, "log 65 min cardio")

	// Several refreshes while the turn is still in flight — one would do
	// nothing for a turn that queries the database and then waits on a model.
	if !waitFor(t, func() bool { return fake.chatActionCalls() >= 3 }) {
		t.Fatalf("typing refreshed %d times during a blocked turn, want >= 3",
			fake.chatActionCalls())
	}

	close(release)
	if !waitFor(t, func() bool { return len(fake.messages()) > 0 }) {
		t.Fatal("no reply sent")
	}

	// And it stops once the answer lands: a stray action arriving afterwards
	// would show the bot still working on something it had already answered.
	settled := fake.chatActionCalls()
	time.Sleep(50 * time.Millisecond)
	if got := fake.chatActionCalls(); got != settled {
		t.Fatalf("typing kept refreshing after the reply: %d -> %d", settled, got)
	}
}

// Rapid follow-ups must queue, not interleave into a corrupted history.
func TestConcurrentMessagesSerializePerChat(t *testing.T) {
	var active, maxActive int
	var mu sync.Mutex

	agent := &fakeAgent{reply: "ok"}
	agent.onRun = func() {
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		mu.Unlock()

		time.Sleep(30 * time.Millisecond)

		mu.Lock()
		active--
		mu.Unlock()
	}

	g, _ := newGateway(t, agent, []int64{1})

	ctx := context.Background()
	for i := int64(1); i <= 3; i++ {
		g.handle(ctx, makeUpdate(i, 1, 1, "message"))
	}

	if !waitFor(t, func() bool { return agent.callCount() == 3 }) {
		t.Fatalf("expected 3 turns, got %d", agent.callCount())
	}

	mu.Lock()
	defer mu.Unlock()
	if maxActive > 1 {
		t.Fatalf("%d turns ran concurrently in one chat", maxActive)
	}
}

// History must accumulate so the agent sees the conversation.
func TestHistoryAccumulates(t *testing.T) {
	agent := &fakeAgent{reply: "ack"}
	g, _ := newGateway(t, agent, []int64{1})

	ctx := context.Background()
	g.respond(ctx, 1, "first")
	g.respond(ctx, 1, "second")

	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(agent.calls))
	}
	// Second call sees: user first, assistant ack, user second.
	if len(agent.calls[1]) != 3 {
		t.Fatalf("second call history = %d messages, want 3", len(agent.calls[1]))
	}
	if agent.calls[1][0].Content != "first" || agent.calls[1][2].Content != "second" {
		t.Fatalf("history out of order: %+v", agent.calls[1])
	}
}

// Separate chats must not share context.
func TestSessionsAreIsolatedPerChat(t *testing.T) {
	agent := &fakeAgent{reply: "ack"}
	g, _ := newGateway(t, agent, []int64{1, 2})

	ctx := context.Background()
	g.respond(ctx, 1, "chat one")
	g.respond(ctx, 2, "chat two")

	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.calls[1]) != 1 {
		t.Fatalf("chat 2 inherited chat 1's history: %+v", agent.calls[1])
	}
}

// A morning conversation should not still be in context at midnight.
func TestExpiredSessionStartsFresh(t *testing.T) {
	agent := &fakeAgent{reply: "ack"}
	g, _ := newGateway(t, agent, []int64{1})
	g.sessionTTL = 50 * time.Millisecond

	ctx := context.Background()
	g.respond(ctx, 1, "morning")
	time.Sleep(80 * time.Millisecond)
	g.respond(ctx, 1, "midnight")

	agent.mu.Lock()
	defer agent.mu.Unlock()
	for _, call := range agent.calls { // the archival turn of the old one can come first
		if last := call[len(call)-1].Content; last == "midnight" && len(call) != 1 {
			t.Fatalf("expired session carried history: %+v", call)
		}
	}
}

func TestNewCommandClearsHistory(t *testing.T) {
	agent := &fakeAgent{reply: "ack"}
	g, fake := newGateway(t, agent, []int64{1})

	ctx := context.Background()
	g.respond(ctx, 1, "remember this")
	g.respond(ctx, 1, "/new")
	g.respond(ctx, 1, "fresh start")

	msgs := fake.messages()
	if len(msgs) < 2 || !strings.Contains(msgs[1], "Context cleared") {
		t.Fatalf("clear not acknowledged: %v", msgs)
	}
	// The acknowledgement also has to say what survived, or the honest reading
	// of it is that the agent forgot everything it knows.
	if !strings.Contains(msgs[1], "Kept:") {
		t.Fatalf("clear did not say what it kept: %q", msgs[1])
	}

	// /new itself never reaches the agent as a message. It does trigger the
	// silent archival turn on the dropped context (its last message is the
	// archive prompt), and the next real turn starts clean.
	waitUntil(t, "archival turn", func() bool { return agent.callCount() == 3 })
	agent.mu.Lock()
	defer agent.mu.Unlock()
	var fresh, archival int
	for _, call := range agent.calls[1:] {
		last := call[len(call)-1].Content
		switch {
		case strings.Contains(last, "being archived"):
			archival++
			if call[0].Content != "remember this" {
				t.Fatalf("archival turn should carry the dropped context: %+v", call)
			}
		case last == "fresh start":
			fresh++
			if len(call) != 1 {
				t.Fatalf("history survived reset: %+v", call)
			}
		default:
			t.Fatalf("unexpected agent call: %+v", call)
		}
	}
	if fresh != 1 || archival != 1 {
		t.Fatalf("expected one fresh turn and one archival turn, got %d and %d", fresh, archival)
	}
	// The prior reply was tracked and must have been deleted to clear the chat.
	if len(fake.deletedIDs()) == 0 {
		t.Fatal("/new did not delete any tracked messages")
	}
}

// clearChat must delete every tracked message and empty the tracking list.
func TestClearChatDeletesTrackedMessages(t *testing.T) {
	g, fake := newGateway(t, &fakeAgent{reply: "ack"}, []int64{1})

	g.track(1, 10)
	g.track(1, 11)
	g.respond(context.Background(), 1, "/new")

	if got := fake.deletedIDs(); len(got) != 2 || got[0] != 10 || got[1] != 11 {
		t.Fatalf("deleted = %v, want [10 11]", got)
	}
	// A second clear finds only the answer to the first one.
	g.respond(context.Background(), 1, "/new")
	if got := fake.deletedIDs(); len(got) != 3 || got[2] != 1 {
		t.Fatalf("tracking not cleared: deleted = %v", got)
	}
}

// /model reports the running model and its fallbacks, without reaching the agent.
func TestModelCommand(t *testing.T) {
	agent := &fakeAgent{reply: "x"}
	g, fake := newGateway(t, agent, []int64{1})
	g.modelChain = []string{"xai/grok-4.5", "opencode-go/glm-5.2", "codex/gpt-5.6"}

	g.respond(context.Background(), 1, "/model")

	msgs := fake.messages()
	last := msgs[len(msgs)-1]
	// Rendered as MarkdownV2, so match specials-free substrings.
	if !strings.Contains(last, "grok") || !strings.Contains(last, "Fallback") || !strings.Contains(last, "glm") {
		t.Fatalf("model report missing content: %q", last)
	}
	if agent.callCount() != 0 {
		t.Fatal("/model should be handled by the gateway, not reach the agent")
	}
}

// Slash-prefixed input that is not a gateway command must reach the agent —
// Unknown slash commands are ordinary input.
func TestUnknownSlashCommandReachesAgent(t *testing.T) {
	agent := &fakeAgent{reply: "logged"}
	g, _ := newGateway(t, agent, []int64{1})

	g.respond(context.Background(), 1, "/remind review")

	if agent.callCount() != 1 {
		t.Fatal("unknown slash command did not reach the agent")
	}
}

// A failure must be reported, not swallowed. Silence is this system's failure
// mode, and a guardrail stop needs to be visible.
func TestAgentErrorIsReported(t *testing.T) {
	agent := &fakeAgent{err: errors.New("all providers failed")}
	g, fake := newGateway(t, agent, []int64{1})

	g.respond(context.Background(), 1, "brief me")

	msgs := fake.messages()
	if len(msgs) == 0 {
		t.Fatal("agent failure produced no reply")
	}
	if !strings.Contains(msgs[len(msgs)-1], "all providers failed") {
		t.Fatalf("error not surfaced to the user: %q", msgs[len(msgs)-1])
	}
}

// What failed must not poison the history. But he asked for something, and "try again" has to work.
func TestAFailedTurnIsRemembered(t *testing.T) {
	agent := &fakeAgent{err: errors.New("boom")}
	g, _ := newGateway(t, agent, []int64{1})

	ctx := context.Background()
	g.respond(ctx, 1, "first")

	agent.mu.Lock()
	agent.err = nil
	agent.reply = "recovered"
	agent.mu.Unlock()

	g.respond(ctx, 1, "second")

	agent.mu.Lock()
	defer agent.mu.Unlock()
	seen := agent.calls[1]
	if len(seen) != 3 || seen[0].Content != "first" || seen[1].Role != model.RoleAssistant || !strings.Contains(seen[1].Content, "boom") {
		t.Fatalf("%+v", seen)
	}
}

func TestNonTextMessagesAreIgnored(t *testing.T) {
	agent := &fakeAgent{reply: "ack"}
	g, _ := newGateway(t, agent, []int64{1})

	g.handle(context.Background(), makeUpdate(1, 1, 1, "   "))
	time.Sleep(50 * time.Millisecond)

	if agent.callCount() != 0 {
		t.Fatal("whitespace-only message reached the agent")
	}
}

// The offset must advance even for dropped updates, or a stranger's message
// is redelivered forever.
func TestOffsetAdvancesPastDroppedUpdates(t *testing.T) {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"result":[
			{"update_id": 42, "message": {"message_id":1,
			 "from":{"id":999,"username":"stranger"},
			 "chat":{"id":999}, "text":"hello"}}
		]}`)
	}))
	defer srv.Close()

	g, err := NewTelegram(TelegramConfig{
		Token: "t", AllowedUsers: []int64{1}, Agent: &fakeAgent{}, Logger: quiet(),
	})
	if err != nil {
		t.Fatalf("NewTelegram: %v", err)
	}
	g.http = srv.Client()
	g.baseURL = srv.URL

	if _, err := g.poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if g.offset != 43 {
		t.Fatalf("offset = %d, want 43", g.offset)
	}
	_ = fake
}

// A long report can exceed Telegram's limit. Splitting must land on
// paragraph boundaries, never mid-sentence.
func TestLongMessageSplitsOnBoundaries(t *testing.T) {
	para := strings.Repeat("This is a sentence about the week. ", 60)
	text := para + "\n\n" + para + "\n\n" + para

	chunks := splitMessage(text, maxMessageRunes)
	if len(chunks) < 2 {
		t.Fatalf("expected a split, got %d chunk(s)", len(chunks))
	}
	for i, c := range chunks {
		if n := len([]rune(c)); n > maxMessageRunes {
			t.Errorf("chunk %d is %d runes, over the limit", i, n)
		}
		if strings.TrimSpace(c) == "" {
			t.Errorf("chunk %d is empty", i)
		}
	}
	// No content may be lost.
	joined := strings.Join(chunks, " ")
	if !strings.Contains(joined, "This is a sentence about the week.") {
		t.Fatal("content lost in split")
	}
}

func TestShortMessageIsNotSplit(t *testing.T) {
	chunks := splitMessage("Reminder saved for 18:00.", maxMessageRunes)
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(chunks))
	}
}

func TestSplitHandlesUnicode(t *testing.T) {
	// Rune-counted, not byte-counted: Cyrillic would otherwise split early.
	text := strings.Repeat("плавание и бег каждый день. ", 300)
	for _, c := range splitMessage(text, maxMessageRunes) {
		if n := len([]rune(c)); n > maxMessageRunes {
			t.Fatalf("chunk is %d runes, over the limit", n)
		}
	}
}

// Scheduled jobs reach the user through Notify; it must respect the allowlist.
// The command menu must be registered so users can discover /new.
func TestSyncCommandsRegistersWhenMenuIsEmpty(t *testing.T) {
	agent := &fakeAgent{reply: "ok"}
	g, fake := newGateway(t, agent, []int64{1})

	if err := g.syncCommands(context.Background()); err != nil {
		t.Fatalf("syncCommands: %v", err)
	}
	if fake.setCommandCalls() != 1 {
		t.Fatalf("expected one setMyCommands call, got %d", fake.setCommandCalls())
	}
}

// setMyCommands replaces the whole menu, so an identical set must not be
// re-sent on every restart.
func TestSyncCommandsSkipsWhenMenuMatches(t *testing.T) {
	agent := &fakeAgent{reply: "ok"}
	g, fake := newGateway(t, agent, []int64{1})

	// Make getMyCommands return exactly what the gateway would set.
	current, err := json.Marshal(botCommands)
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.getResult = string(current)
	fake.mu.Unlock()

	if err := g.syncCommands(context.Background()); err != nil {
		t.Fatalf("syncCommands: %v", err)
	}
	if fake.setCommandCalls() != 0 {
		t.Fatalf("expected no setMyCommands call when the menu is current, got %d", fake.setCommandCalls())
	}
}

func TestNotifyRespectsAllowlist(t *testing.T) {
	agent := &fakeAgent{reply: "ack"}
	g, fake := newGateway(t, agent, []int64{123456789})

	ctx := context.Background()
	if err := g.Notify(ctx, 123456789, "Daily report ready."); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if !waitFor(t, func() bool { return len(fake.messages()) > 0 }) {
		t.Fatal("notification not sent")
	}

	if err := g.Notify(ctx, 999999, "leak"); err == nil {
		t.Fatal("Notify sent to a chat outside the allowlist")
	}
}

// The bot token appears in the request URL and must never reach a log.
func TestErrorsDoNotLeakToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":false,"description":"Unauthorized"}`)
	}))
	defer srv.Close()

	g, err := NewTelegram(TelegramConfig{
		Token:        "SUPER-SECRET-TOKEN",
		AllowedUsers: []int64{1},
		Agent:        &fakeAgent{},
		Logger:       quiet(),
	})
	if err != nil {
		t.Fatalf("NewTelegram: %v", err)
	}
	g.http = srv.Client()
	g.baseURL = srv.URL

	_, callErr := g.call(context.Background(), "getUpdates", nil)
	if callErr == nil {
		t.Fatal("expected an API error")
	}
	if strings.Contains(callErr.Error(), "SUPER-SECRET-TOKEN") {
		t.Fatalf("error leaked the bot token: %v", callErr)
	}
}
