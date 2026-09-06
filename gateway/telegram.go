// Package gateway connects the agent to a chat transport.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arcbjorn/odin/model"
	"github.com/arcbjorn/odin/transcript"
)

const telegramAPI = "https://api.telegram.org"

// maxMessageRunes is Telegram's per-message limit. Longer replies are split on
// paragraph boundaries rather than truncated — a debrief cut mid-sentence is
// worse than two messages.
const maxMessageRunes = 4096

// Agent is the conversation driver the gateway calls. Implemented by
// profile.Runtime's loop; kept as an interface so the gateway can be tested
// without a provider.
type Agent interface {
	Run(ctx context.Context, history []model.Message) (text string, updated []model.Message, err error)
}

// Telegram is a long-polling Telegram gateway.
//
// Long-poll rather than webhooks: no inbound port, no TLS certificate, no
// reverse proxy. The agent runs on a box that only needs outbound HTTPS.
type Telegram struct {
	token   string
	allowed map[int64]bool
	agent   Agent
	log     *slog.Logger
	http    *http.Client

	// baseURL is the API root, overridden in tests to point at a stub.
	baseURL string

	// typingEvery is how often the typing indicator is re-asserted while a turn
	// runs. Overridden in tests so a case does not have to sleep for seconds to
	// observe a refresh.
	typingEvery time.Duration

	// sessionTTL resets a conversation after inactivity, so a stale morning
	// context is not still in the prompt at midnight.
	sessionTTL time.Duration

	// modelChain is the configured provider chain ("name/model" each), primary
	// first. Static — the fallback when no switcher is wired.
	modelChain []string

	// switcher applies /model changes. Nil leaves /model a read-only report,
	// which is what a gateway built without a runtime gets.
	switcher ModelSwitcher

	// outbox holds job messages whose delivery failed, retried on each poll.
	outbox *outbox

	// keptSummary names what survives a /new, for the reset report.
	keptSummary string

	// transcript records every message in and out. Nil records nothing.
	transcript *transcript.Store
	// transcriber turns voice notes into text. Nil means voice notes get a
	// one-line "not wired" reply rather than silence.
	transcriber Transcriber
	// loc is the user's zone, for the dates a restored session is stamped with.
	loc *time.Location

	mu       sync.Mutex
	sessions map[int64]*session
	// deletable tracks message IDs per chat that /new may delete to clear the
	// visible chat. Populated as messages come and go; bounded by
	// maxTrackedMessages. Guarded by mu.
	deletable map[int64][]int64
	offset    int64

	// richDisabled latches once sendRichMessage proves unavailable, so later
	// sends skip the doomed rich attempt and go straight to plain text.
	richDisabled atomic.Bool
}

// session is one chat's conversation state.
//
// Two locks with distinct jobs. busy serializes whole turns so two messages
// arriving together cannot interleave into one history. mu guards the fields
// themselves, because session() reads lastSeen for the TTL check while a turn
// may be writing it — that read happens under the gateway's map lock, not
// under busy, so busy alone does not order it.
type session struct {
	busy sync.Mutex

	mu        sync.Mutex
	history   []model.Message
	lastSeen  time.Time
	startedAt time.Time
}

func (s *session) snapshot() []model.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.Message(nil), s.history...)
}

func (s *session) commit(history []model.Message, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history = history
	s.lastSeen = now
}

func (s *session) idleSince(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return now.Sub(s.lastSeen)
}

// TelegramConfig configures the gateway.
type TelegramConfig struct {
	Token string

	// AllowedUsers is a strict allowlist of Telegram user IDs. Enforced at
	// the transport, before the message reaches the agent — an empty list is
	// a configuration error, never "allow everyone".
	AllowedUsers []int64

	Agent      Agent
	Logger     *slog.Logger
	SessionTTL time.Duration

	// ModelChain is the configured provider chain, "name/model" each, primary
	// first. Reported by the /model command.
	ModelChain []string

	// Switcher lets /model change the model for interactive turns. Optional:
	// without it /model still reports, it just cannot switch.
	Switcher ModelSwitcher

	// OutboxPath persists messages a scheduled job could not deliver, so they
	// survive a restart. Empty keeps the queue in memory for this process.
	OutboxPath string

	// KeptSummary names what a context reset does NOT touch — "persona,
	// skills, notes, database" — so the reply can say a reset is not amnesia.
	// The gateway cannot know this itself; it is built from the profile's
	// enabled toolsets. Empty falls back to a generic phrase.
	KeptSummary string

	// Transcript, when set, records every inbound and outbound message and
	// lets a restarted gateway restore each chat's recent conversation.
	Transcript *transcript.Store

	// Transcriber, when set, turns voice notes into text that enters the
	// conversation as the user's own words, marked as machine-transcribed.
	Transcriber Transcriber

	// Location is the user's zone. Defaults to local time.
	Location *time.Location
}

// Transcriber turns an audio clip into text. Declared here so the gateway
// stays testable without a provider; model.Transcriber satisfies it.
type Transcriber interface {
	Transcribe(ctx context.Context, audio []byte, filename string) (string, error)
}

// ModelSwitcher is the gateway's view of the runtime's model selection.
//
// Declared here rather than imported so the gateway stays testable without a
// profile, a provider, or a credential — the same reason Agent is an
// interface. profile.Switcher satisfies it.
type ModelSwitcher interface {
	// Current reports the active selection.
	Current() model.Selection

	// Configured lists the committed chain as "provider/model", primary first.
	Configured() []string

	// Options lists switchable models per provider, live where the endpoint
	// offers a catalog.
	Options(ctx context.Context) ([]model.ProviderModels, error)

	// Switch resolves free-form input and redirects interactive turns.
	Switch(ctx context.Context, input string, scope model.SwitchScope) (model.SwitchChange, error)

	// Verify runs a live protocol check. An empty input checks the running
	// target; a named one is switched to only if it passes.
	Verify(ctx context.Context, input string, scope model.SwitchScope) (model.VerifyResult, error)

	// Reset restores the configured chain, returning the resulting target.
	Reset() (target string, err error)
}

// NewTelegram builds the gateway.
func NewTelegram(cfg TelegramConfig) (*Telegram, error) {
	if cfg.Token == "" {
		return nil, errors.New("telegram token is required")
	}
	if len(cfg.AllowedUsers) == 0 {
		// Never expose an agent gateway without an explicit allowlist.
		return nil, errors.New("allowed_users is empty; refusing to run an open gateway")
	}
	if cfg.Agent == nil {
		return nil, errors.New("gateway requires an agent")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	ttl := cfg.SessionTTL
	if ttl == 0 {
		ttl = 4 * time.Hour
	}

	allowed := make(map[int64]bool, len(cfg.AllowedUsers))
	for _, id := range cfg.AllowedUsers {
		allowed[id] = true
	}
	loc := cfg.Location
	if loc == nil {
		loc = time.Local
	}

	return &Telegram{
		token:       cfg.Token,
		allowed:     allowed,
		agent:       cfg.Agent,
		log:         cfg.Logger,
		baseURL:     telegramAPI,
		typingEvery: typingRefresh,
		sessionTTL:  ttl,
		modelChain:  cfg.ModelChain,
		switcher:    cfg.Switcher,
		outbox:      newOutbox(cfg.OutboxPath, cfg.Logger),
		keptSummary: cfg.KeptSummary,
		transcript:  cfg.Transcript,
		transcriber: cfg.Transcriber,
		loc:         loc,
		sessions:    make(map[int64]*session),
		deletable:   make(map[int64][]int64),
		// Slightly longer than the poll timeout so the request itself does not
		// time out mid-long-poll.
		http: &http.Client{Timeout: 70 * time.Second},
	}, nil
}

type update struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		MessageID int64 `json:"message_id"`
		From      *struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
		} `json:"from"`
		Chat *struct {
			ID int64 `json:"id"`
		} `json:"chat"`
		Text string `json:"text"`
		Date int64  `json:"date"`
		// Voice is a Telegram voice note (OGG/Opus). Only the file id and
		// length are needed; the bytes are fetched on demand.
		Voice *struct {
			FileID   string `json:"file_id"`
			Duration int    `json:"duration"`
		} `json:"voice"`
	} `json:"message"`

	// CallbackQuery is a tap on an inline button. Same allowlist and same
	// conversation path as a typed message — see handleCallback.
	CallbackQuery *struct {
		ID   string `json:"id"`
		From *struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
		} `json:"from"`
		Message *struct {
			MessageID int64 `json:"message_id"`
			Chat      *struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"message"`
		Data string `json:"data"`
	} `json:"callback_query"`
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
}

// Run polls for updates until ctx is cancelled.
// botCommands is the menu Telegram shows when a user types "/". It is static —
// the commands are compiled in — so it only changes across deploys.
var botCommands = []botCommand{
	{Command: "new", Description: "Clear the chat and start fresh"},
	{Command: "model", Description: "Show or switch the model (list, reset)"},
}

// maxTrackedMessages bounds the per-chat list of message IDs /new may delete,
// so a long-running chat that never clears cannot grow it without limit. The
// oldest are dropped first — and Telegram refuses to delete anything older than
// 48h anyway, so the tail is the only useful part.
const maxTrackedMessages = 500

type botCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

func (t *Telegram) Run(ctx context.Context) error {
	t.log.Info("telegram gateway started", "allowed_users", len(t.allowed))

	// Register the command menu so the commands are discoverable, but only if
	// it differs from what the bot already advertises — setMyCommands replaces
	// the whole menu, so re-sending an identical set on every restart is a
	// wasted call. Non-fatal: a bot that can't set its menu still works.
	if err := t.syncCommands(ctx); err != nil {
		t.log.Warn("could not sync command menu", "error", err)
	}
	t.restoreSessions(ctx)

	backoff := time.Second
	for {
		if ctx.Err() != nil {
			t.log.Info("telegram gateway stopped")
			return ctx.Err()
		}

		updates, err := t.poll(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Network blips are expected on a box that runs for months.
			// Back off, but never give up — silence is the failure mode.
			t.log.Warn("poll failed", "error", err, "retry_in", backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return ctx.Err()
			}
			if backoff < time.Minute {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second

		for _, u := range updates {
			t.handle(ctx, u)
		}

		// Retry undelivered job output on the same beat as the poll. The loop
		// already wakes roughly once a minute and only runs when Telegram is
		// reachable, so it needs no timer of its own — and a queue that is
		// empty, which is the normal case, costs nothing here.
		t.outbox.flush(ctx, t.sendWithButtons, time.Now())

		// Archive conversations that went quiet, on the same beat. Done here
		// rather than on the next message so the archival turn runs while
		// the context is still fresh, not days later when he next writes.
		t.sweepExpired(ctx)
	}
}

func (t *Telegram) poll(ctx context.Context) ([]update, error) {
	t.mu.Lock()
	offset := t.offset
	t.mu.Unlock()

	params := url.Values{
		"timeout": {"60"},
		"offset":  {fmt.Sprint(offset)},
		// Messages and button taps; still ignoring edits and channel posts.
		"allowed_updates": {`["message","callback_query"]`},
	}

	raw, err := t.call(ctx, "getUpdates", params)
	if err != nil {
		return nil, err
	}
	var updates []update
	if err := json.Unmarshal(raw, &updates); err != nil {
		return nil, fmt.Errorf("decode updates: %w", err)
	}

	// Advance the offset even for updates we drop, or a message from a
	// stranger would be redelivered forever.
	for _, u := range updates {
		t.mu.Lock()
		if u.UpdateID >= t.offset {
			t.offset = u.UpdateID + 1
		}
		t.mu.Unlock()
	}
	return updates, nil
}

func (t *Telegram) handle(ctx context.Context, u update) {
	if u.CallbackQuery != nil {
		t.handleCallback(ctx, u)
		return
	}

	msg := u.Message
	if msg == nil || msg.From == nil || msg.Chat == nil {
		return
	}
	if strings.TrimSpace(msg.Text) == "" && msg.Voice == nil {
		return // non-text: photos, stickers, documents
	}

	// The allowlist is enforced here, before the agent or the database is
	// touched. An unknown sender gets no reply at all — a bot that answers
	// strangers confirms it exists.
	if !t.allowed[msg.From.ID] {
		t.log.Warn("ignoring message from unauthorized user",
			"user_id", msg.From.ID, "username", msg.From.Username)
		return
	}

	// Track the incoming message so /new can delete it along with the rest.
	t.track(msg.Chat.ID, msg.MessageID)

	if msg.Voice != nil {
		go t.respondVoice(ctx, msg.Chat.ID, msg.MessageID, msg.Voice.FileID, msg.Voice.Duration)
		return
	}
	t.record(ctx, msg.Chat.ID, transcript.RoleUser, transcript.SourceChat, msg.Text, msg.MessageID)
	go t.respond(ctx, msg.Chat.ID, msg.Text)
}

// respondVoice fetches a voice note, transcribes it, and runs the transcript
// as an ordinary turn. The text reaches the agent framed as machine-made:
// his words, but not verbatim, so a garbled number is questioned rather
// than logged.
func (t *Telegram) respondVoice(ctx context.Context, chatID, messageID int64, fileID string, seconds int) {
	if t.transcriber == nil {
		t.reply(ctx, chatID, "Voice notes aren't wired to a transcriber yet — text for now.")
		return
	}
	stopTyping := t.holdTyping(ctx, chatID)
	audio, err := t.downloadFile(ctx, fileID)
	if err != nil {
		stopTyping()
		t.log.Error("voice note download failed", "chat_id", chatID, "error", err)
		t.reply(ctx, chatID, "Couldn't fetch that voice note.")
		return
	}
	text, err := t.transcriber.Transcribe(ctx, audio, "voice.ogg")
	stopTyping()
	if err != nil {
		t.log.Error("voice note transcription failed", "chat_id", chatID, "error", err)
		t.reply(ctx, chatID, "Couldn't transcribe that voice note.")
		return
	}
	if strings.TrimSpace(text) == "" {
		t.reply(ctx, chatID, "The voice note came back empty.")
		return
	}
	t.record(ctx, chatID, transcript.RoleUser, transcript.SourceVoice, text, messageID)
	framed := fmt.Sprintf("[voice note, %ds, machine-transcribed — his words, not verbatim; confirm any number before storing it]\n%s", seconds, text)
	t.respond(ctx, chatID, framed)
}

// handleCallback turns a button tap into an ordinary turn.
//
// The tap is rewritten into the text he would have typed and pushed through
// the same path, so the agent has no idea a button was involved and the
// scout's numbered-reply procedure needs no special case.
func (t *Telegram) handleCallback(ctx context.Context, u update) {
	cb := u.CallbackQuery
	if cb.From == nil || cb.Message == nil || cb.Message.Chat == nil {
		return
	}

	// Same allowlist as a typed message, enforced before anything else. A
	// button in a forwarded message must not become an open door.
	if !t.allowed[cb.From.ID] {
		t.log.Warn("ignoring callback from unauthorized user",
			"user_id", cb.From.ID, "username", cb.From.Username)
		return
	}

	text, ok := verdictReply(cb.Data)
	if !ok {
		// Unknown payload: still answer, or the client spins forever.
		t.answerCallback(ctx, cb.ID)
		return
	}

	// Answer first. Telegram shows a loading spinner on the button until this
	// lands, and the agent turn below can take tens of seconds.
	t.answerCallback(ctx, cb.ID)

	t.record(ctx, cb.Message.Chat.ID, transcript.RoleUser, transcript.SourceButton, text, 0)
	go t.respond(ctx, cb.Message.Chat.ID, text)
}

// answerCallback clears the button's loading state. Best-effort: a failure
// here costs a spinner, not a turn.
func (t *Telegram) answerCallback(ctx context.Context, id string) {
	if _, err := t.call(ctx, "answerCallbackQuery", url.Values{
		"callback_query_id": {id},
	}); err != nil {
		t.log.Debug("answerCallbackQuery failed", "error", err)
	}
}

func (t *Telegram) respond(ctx context.Context, chatID int64, text string) {
	// Held for the whole handler, the wait for the session lock included: a
	// follow-up sent mid-turn is queued rather than dropped, and the indicator
	// is the only sign the user gets that it was received at all.
	stopTyping := t.holdTyping(ctx, chatID)
	defer stopTyping()

	sess := t.session(chatID)

	// One turn at a time per chat. Rapid follow-ups queue rather than
	// interleaving into a corrupted history.
	sess.busy.Lock()
	defer sess.busy.Unlock()

	if cmd := strings.TrimSpace(text); strings.HasPrefix(cmd, "/") {
		name, args, _ := strings.Cut(cmd, " ")
		switch name {
		// /new is the single "clear the chat" command; /start is what Telegram
		// sends when a chat is first opened. Both delete the tracked messages
		// and reset the conversation.
		case "/start", "/new":
			cleared := t.clearChat(ctx, chatID)
			t.reply(ctx, chatID, t.contextResetReport(cleared))
			return
		case "/model":
			t.reply(ctx, chatID, t.handleModel(ctx, strings.TrimSpace(args)))
			return
		}
		// Any other slash command falls through to the agent as ordinary input.
	}

	// Work on a copy: the turn runs outside the session lock because it can
	// take tens of seconds, and holding a lock that long would block the TTL
	// check for every other chat.
	history := append(sess.snapshot(), model.Message{Role: model.RoleUser, Content: text})

	reply, updated, err := t.agent.Run(ctx, history)
	if err != nil {
		t.log.Error("agent run failed", "chat_id", chatID, "error", err)
		// Report the blocker rather than going quiet. A guardrail stop or a
		// dead provider must be visible to the user, not swallowed.
		if reply == "" {
			reply = "Something went wrong: " + err.Error()
		}
		// The failed turn is simply never committed, so a broken exchange is
		// not replayed on every subsequent message.
		t.reply(ctx, chatID, reply)
		return
	}

	sess.commit(updated, time.Now())
	t.reply(ctx, chatID, reply)
}
