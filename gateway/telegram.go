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

	// outbox holds messages whose delivery failed, retried on each poll.
	outbox *outbox

	// keptSummary names what survives a /new, for the reset report.
	keptSummary string

	// transcript records every message in and out. Nil records nothing.
	transcript *transcript.Store
	// transcriber turns voice notes into text. Nil means voice notes get a
	// one-line "not wired" reply rather than silence.
	transcriber Transcriber
	// loc is the user's zone, for the time that a message is stamped with.
	loc *time.Location

	// sendPause is before the second try to send something, and twice that before the third.
	sendPause time.Duration

	// turnLimit is how long the agent may take for one message.
	turnLimit time.Duration

	// work is the context of everything that answers. It outlives the one of Run
	// by the grace, so that an answer which is nearly done gets out.
	work     context.Context
	endWork  context.CancelCauseFunc
	grace    time.Duration
	running  sync.WaitGroup
	stopping atomic.Bool

	mu       sync.Mutex
	sessions map[int64]*session
	// detached are conversations that a /new ended while they were being worked on.
	detached map[int64][]*session
	// deletable tracks message IDs per chat that /new may delete to clear the
	// visible chat. Populated as messages come and go; bounded by
	// maxTrackedMessages. Guarded by mu.
	deletable map[int64][]int64
	offset    int64
	// known are the messages that the transcript had at the start. Telegram sends
	// one again if the process ended before it could confirm it.
	known map[chatMessage]bool
	// album is the last group of pictures that was answered: each of them comes
	// as a message of its own.
	album string

	// richDisabled latches once sendRichMessage proves unavailable, so later
	// sends skip the doomed rich attempt and go straight to plain text.
	richDisabled atomic.Bool
}

type chatMessage struct{ chat, message int64 }

// session is one conversation. Its work is done in order, see enqueue.
type session struct {
	mu        sync.Mutex
	history   []model.Message
	lastSeen  time.Time
	startedAt time.Time

	waiting []func()
	working bool
	stop    context.CancelCauseFunc // ends the turn that runs, nil between turns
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

// idleSince is how long nothing has happened. While something is worked on, that is not at all.
func (s *session) idleSince(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.working {
		return 0
	}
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

	// OutboxPath persists messages that could not be delivered, so they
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

	// Grace is how long Run waits for answers when it is asked to stop. What is
	// not answered by then is taken up at the next start, which needs a Transcript.
	Grace time.Duration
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

	work, endWork := context.WithCancelCause(context.Background())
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
		sendPause:   2 * time.Second,
		turnLimit:   defaultTurnLimit,
		work:        work,
		endWork:     endWork,
		grace:       cfg.Grace,
		known:       make(map[chatMessage]bool),
		sessions:    make(map[int64]*session),
		detached:    make(map[int64][]*session),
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
		Text    string `json:"text"`
		Caption string `json:"caption"`
		Date    int64  `json:"date"`
		// Voice is a Telegram voice note (OGG/Opus). Only the file id and
		// length are needed; the bytes are fetched on demand.
		Voice *struct {
			FileID   string `json:"file_id"`
			Duration int    `json:"duration"`
		} `json:"voice"`
		// What the agent cannot read. Only whether it is there matters.
		Photo     json.RawMessage `json:"photo"`
		Document  json.RawMessage `json:"document"`
		Video     json.RawMessage `json:"video"`
		VideoNote json.RawMessage `json:"video_note"`
		Audio     json.RawMessage `json:"audio"`
		Location  json.RawMessage `json:"location"`
		Contact   json.RawMessage `json:"contact"`
		// AlbumID is the same for all pictures that were sent together.
		AlbumID string `json:"media_group_id"`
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
	ErrorCode   int             `json:"error_code"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"` // seconds
	} `json:"parameters"`
}

// botCommands is the menu Telegram shows when a user types "/". It is static —
// the commands are compiled in — so it only changes across deploys.
var botCommands = []botCommand{
	{Command: "new", Description: "Clear the chat and start fresh"},
	{Command: "stop", Description: "Stop the answer that is being worked on"},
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

// Run polls for updates until ctx is cancelled, and then waits for the answers that are being
// worked on.
func (t *Telegram) Run(ctx context.Context) error {
	t.log.Info("telegram gateway started", "allowed_users", len(t.allowed))
	defer t.log.Info("telegram gateway stopped")
	defer t.drain()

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
		// One try each: the queue is what tries again, and nothing is heard meanwhile.
		t.outbox.flush(ctx, func(ctx context.Context, m message) (string, error) { return t.send(ctx, m, 1) }, time.Now())

		// Archive conversations that went quiet, on the same beat. Done here
		// rather than on the next message so the archival turn runs while
		// the context is still fresh, not days later when he next writes.
		t.sweepExpired()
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

	// The allowlist is enforced here, before the agent or the database is
	// touched. An unknown sender gets no reply at all — a bot that answers
	// strangers confirms it exists.
	if !t.allowed[msg.From.ID] {
		t.log.Warn("ignoring message from unauthorized user",
			"user_id", msg.From.ID, "username", msg.From.Username)
		return
	}
	if t.known[chatMessage{msg.Chat.ID, msg.MessageID}] {
		return
	}

	attached := false
	for _, part := range []json.RawMessage{msg.Photo, msg.Document, msg.Video, msg.VideoNote, msg.Audio, msg.Location, msg.Contact} {
		attached = attached || len(part) > 0
	}
	text := msg.Text
	if attached && strings.TrimSpace(msg.Caption) != "" {
		text = "[sent with a picture or file that you cannot see]\n" + msg.Caption
	}
	inAlbum := msg.AlbumID != "" && msg.AlbumID == t.album
	t.album = msg.AlbumID

	// Track the incoming message so /new can delete it along with the rest.
	t.track(msg.Chat.ID, msg.MessageID)

	switch {
	case msg.Voice != nil:
		t.receive(ctx, msg.Chat.ID, msg.MessageID, transcript.SourceVoice, unheard)
		t.takeVoice(msg.Chat.ID, msg.MessageID, msg.Voice.FileID, msg.Voice.Duration, arrival(msg.Date))
	case strings.TrimSpace(text) != "":
		t.receive(ctx, msg.Chat.ID, msg.MessageID, transcript.SourceChat, text)
		t.take(msg.Chat.ID, input{id: msg.MessageID, text: text, at: arrival(msg.Date)})
	case attached && !inAlbum:
		// Without a word, he would believe that it was understood.
		t.spawn(func() {
			t.say(msg.Chat.ID, "I can only read text, so I have not seen that. Write it to me, or send it again with a caption.")
		})
	}
}

// receive records a message of the user. From the next poll on, which confirms it to Telegram, the
// transcript is all that knows of it.
func (t *Telegram) receive(ctx context.Context, chatID, messageID int64, source, text string) {
	if isCommand(text) {
		source = transcript.SourceCommand
	}
	t.record(ctx, transcript.Entry{ChatID: chatID, Role: transcript.RoleUser, Source: source, Text: text,
		MessageID: messageID, Waits: source != transcript.SourceCommand})
}

// unheard stands in the transcript for a voice note until it is transcribed.
const unheard = "(a voice note)"

// arrival is the time that Telegram gives a message, or none if it gives none.
func arrival(date int64) time.Time {
	if date == 0 {
		return time.Time{}
	}
	return time.Unix(date, 0)
}

// takeVoice fetches a voice note, transcribes it, and runs the transcript
// as an ordinary turn. The text reaches the agent framed as machine-made:
// his words, but not verbatim, so a garbled number is questioned rather
// than logged. All of that in the queue, so that it keeps its place in the
// conversation.
func (t *Telegram) takeVoice(chatID, messageID int64, fileID string, seconds int, at time.Time) {
	sess := t.session(chatID)
	stopTyping := t.holdTyping(t.work, chatID)
	t.enqueue(sess, func() {
		defer stopTyping()
		if t.stopping.Load() {
			return
		}
		text, problem := t.hear(chatID, fileID)
		if t.work.Err() != nil {
			return
		}
		if problem != "" {
			t.reply(chatID, messageID, problem)
			return
		}
		t.note(chatID, messageID, "heard", func(s *transcript.Store, ctx context.Context, chatID, messageID int64) error {
			return s.Heard(ctx, chatID, messageID, text)
		})
		framed := fmt.Sprintf("[voice note, %ds, machine-transcribed — his words, not verbatim; confirm any number before storing it]\n%s", seconds, text)
		t.turn(sess, chatID, input{id: messageID, text: framed, at: at})
	})
}

// hear returns what was said in a voice note, or why that is not known.
func (t *Telegram) hear(chatID int64, fileID string) (text, problem string) {
	if t.transcriber == nil {
		return "", "Voice notes aren't wired to a transcriber yet — text for now."
	}
	audio, err := t.downloadFile(t.work, fileID)
	if err != nil {
		t.log.Error("voice note download failed", "chat_id", chatID, "error", err)
		return "", "Couldn't fetch that voice note."
	}
	text, err = t.transcriber.Transcribe(t.work, audio, "voice.ogg")
	if err != nil {
		t.log.Error("voice note transcription failed", "chat_id", chatID, "error", err)
		return "", "Couldn't transcribe that voice note."
	}
	if strings.TrimSpace(text) == "" {
		return "", "The voice note came back empty."
	}
	return text, ""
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

	// A tap is no message, but it is answered like one, so it needs an id that no message has.
	id := -u.UpdateID
	if t.known[chatMessage{cb.Message.Chat.ID, id}] {
		return
	}
	t.receive(ctx, cb.Message.Chat.ID, id, transcript.SourceButton, text)
	t.take(cb.Message.Chat.ID, input{id: id, text: text})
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
