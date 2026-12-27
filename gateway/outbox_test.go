package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/odin/transcript"
)

// once sends as the retries from the outbox do.
func (t *Telegram) once(ctx context.Context, m message) (string, error) { return t.send(ctx, m, 1) }

func newGatewayWithOutbox(t *testing.T, path string) (*Telegram, *fakeTelegram) {
	t.Helper()
	fake := &fakeTelegram{}
	srv := fake.server(t)

	g, err := NewTelegram(TelegramConfig{
		Token:        "test-token",
		AllowedUsers: []int64{1},
		Agent:        &fakeAgent{reply: "x"},
		Logger:       quiet(),
		OutboxPath:   path,
	})
	if err != nil {
		t.Fatalf("NewTelegram: %v", err)
	}
	g.http = srv.Client()
	g.baseURL = srv.URL
	g.sendPause = time.Millisecond
	return g, fake
}

// The bug this whole mechanism exists for: a failed delivery used to return
// nil, so the scheduler recorded the run as a success, status said "last run
// ok", and the watchdog had nothing to alert on while the output was gone.
func TestNotifyReportsDeliveryFailure(t *testing.T) {
	g, fake := newGatewayWithOutbox(t, "")
	fake.setFailSends(true, 0)

	err := g.Notify(context.Background(), 1, "the morning brief")
	if err == nil {
		t.Fatal("a failed delivery must be reported, not swallowed")
	}
	if !strings.Contains(err.Error(), "queued") {
		t.Fatalf("error should say the message was kept: %v", err)
	}
}

func TestNotifyQueuesUndeliveredMessage(t *testing.T) {
	g, fake := newGatewayWithOutbox(t, "")
	fake.setFailSends(true, 0)

	_ = g.Notify(context.Background(), 1, "the morning brief")
	if got := g.outbox.pending(); got != 1 {
		t.Fatalf("pending = %d, want the message queued for retry", got)
	}
}

func TestOutboxRetriesUntilDelivered(t *testing.T) {
	g, fake := newGatewayWithOutbox(t, "")
	fake.setFailSends(true, 0)

	_ = g.Notify(context.Background(), 1, "the morning brief")

	// Telegram comes back.
	fake.setFailSends(false, 0)
	g.outbox.flush(context.Background(), g.once, time.Now())

	if got := g.outbox.pending(); got != 0 {
		t.Fatalf("pending = %d, want the queue drained", got)
	}
	msgs := fake.messages()
	if len(msgs) != 1 || !strings.Contains(msgs[len(msgs)-1], "the morning brief") {
		t.Fatalf("message not delivered on retry: %v", msgs)
	}
}

// Tokens are already spent when delivery fails, so the content has to outlive
// the process that produced it.
func TestOutboxSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "outbox.json")

	first, firstFake := newGatewayWithOutbox(t, path)
	firstFake.setFailSends(true, 0)
	_ = first.Notify(context.Background(), 1, "the morning brief")
	if first.outbox.pending() != 1 {
		t.Fatal("message was not queued")
	}

	// A new process reads the same state directory.
	second, secondFake := newGatewayWithOutbox(t, path)
	if got := second.outbox.pending(); got != 1 {
		t.Fatalf("restored pending = %d, want 1", got)
	}
	second.outbox.flush(context.Background(), second.once, time.Now())

	if got := second.outbox.pending(); got != 0 {
		t.Fatalf("pending after flush = %d", got)
	}
	msgs := secondFake.messages()
	if len(msgs) != 1 || !strings.Contains(msgs[0], "the morning brief") {
		t.Fatalf("restored message not delivered: %v", msgs)
	}
}

// A brief that arrives hours late must not read as if it were written now.
func TestOutboxLabelsDelayedMessages(t *testing.T) {
	g, fake := newGatewayWithOutbox(t, "")
	queued := time.Now()
	g.outbox.queue(outboxEntry{message: message{ChatID: 1, Text: "the morning brief"}, QueuedAt: queued})

	g.outbox.flush(context.Background(), g.once, queued.Add(3*time.Hour))

	msgs := fake.messages()
	if len(msgs) != 1 {
		t.Fatalf("want one message, got %v", msgs)
	}
	if !strings.Contains(msgs[0], "delayed") {
		t.Fatalf("late message should be labelled: %q", msgs[0])
	}
	if !strings.Contains(msgs[0], "the morning brief") {
		t.Fatalf("label must not replace the content: %q", msgs[0])
	}
}

func TestOutboxDeliversPromptRetryWithoutALabel(t *testing.T) {
	g, fake := newGatewayWithOutbox(t, "")
	queued := time.Now()
	g.outbox.queue(outboxEntry{message: message{ChatID: 1, Text: "the morning brief"}, QueuedAt: queued})

	g.outbox.flush(context.Background(), g.once, queued.Add(30*time.Second))

	if msgs := fake.messages(); len(msgs) != 1 || strings.Contains(msgs[0], "delayed") {
		t.Fatalf("a prompt retry needs no delay label: %v", msgs)
	}
}

// Past a point, delivering is the wrong outcome — the scheduler skips stale
// runs for the same reason.
func TestOutboxDropsStaleMessages(t *testing.T) {
	g, fake := newGatewayWithOutbox(t, "")
	queued := time.Now()
	g.outbox.queue(outboxEntry{message: message{ChatID: 1, Text: "yesterday's brief"}, QueuedAt: queued})

	g.outbox.flush(context.Background(), g.once, queued.Add(maxOutboxAge+time.Minute))

	if got := g.outbox.pending(); got != 0 {
		t.Fatalf("pending = %d, want the stale entry dropped", got)
	}
	if msgs := fake.messages(); len(msgs) != 0 {
		t.Fatalf("a stale message must not be delivered: %v", msgs)
	}
}

// Twenty attempts, one at every poll, were over after twenty minutes, and sooner in a chat, where a
// poll returns at once. The queue promises a day.
func TestOutboxOutlastsALongOutage(t *testing.T) {
	g, fake := newGatewayWithOutbox(t, "")
	fake.setFailSends(true, 0)
	begin := time.Now()
	g.outbox.queue(outboxEntry{message: message{ChatID: 1, Text: "the morning brief"}, QueuedAt: begin})

	attempts := 0
	count := func(ctx context.Context, m message) (string, error) {
		attempts++
		return g.send(ctx, m, 1)
	}
	now := begin
	for ; now.Before(begin.Add(23 * time.Hour)); now = now.Add(time.Minute) {
		g.outbox.flush(context.Background(), count, now)
	}
	if got := g.outbox.pending(); got != 1 || attempts > 60 {
		t.Fatalf("after 23 hours %d wait, with %d attempts", got, attempts)
	}

	fake.setFailSends(false, 0)
	g.outbox.flush(context.Background(), count, now.Add(maxOutboxPause))
	if got := fake.messages(); len(got) != 1 || strings.Count(got[0], "delayed") != 1 || !strings.HasSuffix(got[0], "the morning brief") {
		t.Errorf("it arrives as %q", got)
	}
}

// Two jobs are minutes apart, so one outage is enough: what the second queued while the first was
// being retried was erased.
func TestOutboxKeepsWhatIsQueuedMeanwhile(t *testing.T) {
	for name, result := range map[string]error{"it fails": errors.New("still down"), "it is delivered": nil} {
		path := filepath.Join(t.TempDir(), "outbox.json")
		g, _ := newGatewayWithOutbox(t, path)
		now := time.Now()
		g.outbox.queue(outboxEntry{message: message{ChatID: 1, Text: "morning brief"}, QueuedAt: now})
		g.outbox.flush(context.Background(), func(_ context.Context, m message) (string, error) {
			g.outbox.queue(outboxEntry{message: message{ChatID: 1, Text: "travel day"}, QueuedAt: now})
			if result != nil {
				return m.Text, result
			}
			return "", nil
		}, now)
		var left []string
		for _, entry := range newOutbox(path, quiet()).entries {
			left = append(left, entry.Text)
		}
		want := "travel day"
		if result != nil {
			want = "morning brief, travel day"
		}
		if got := strings.Join(left, ", "); got != want {
			t.Errorf("%s: %q is left, want %q", name, got, want)
		}
	}
}

// An outage that lasts must not grow the queue without bound.
func TestOutboxBoundsQueueSize(t *testing.T) {
	g, fake := newGatewayWithOutbox(t, "")
	fake.setFailSends(true, 0)
	now := time.Now()

	for i := 0; i < maxOutboxEntries+10; i++ {
		g.outbox.queue(outboxEntry{message: message{ChatID: 1, Text: "brief"}, QueuedAt: now})
	}
	if got := g.outbox.pending(); got != maxOutboxEntries {
		t.Fatalf("pending = %d, want it capped at %d", got, maxOutboxEntries)
	}
}

// Re-sending chunks the user already received would duplicate them, so only
// the remainder is queued.
func TestOutboxQueuesOnlyUndeliveredChunks(t *testing.T) {
	g, fake := newGatewayWithOutbox(t, "")

	// Two blocks, each under the limit, separated by the paragraph break
	// splitMessage prefers — so the split lands exactly between them.
	long := strings.Repeat("alpha ", 500) + "\n\n" + strings.Repeat("omega ", 500)
	if got := len(splitMessage(long, maxMessageRunes)); got != 2 {
		t.Fatalf("fixture split into %d chunks, want exactly 2", got)
	}

	// The first chunk lands, then Telegram goes down.
	fake.setFailSends(true, 1)
	if err := g.Notify(context.Background(), 1, long); err == nil {
		t.Fatal("partial delivery must still report failure")
	}

	fake.setFailSends(false, 0)
	g.outbox.flush(context.Background(), g.once, time.Now())

	msgs := fake.messages()
	withAlpha, withOmega := 0, 0
	for _, m := range msgs {
		if strings.Contains(m, "alpha") {
			withAlpha++
		}
		if strings.Contains(m, "omega") {
			withOmega++
		}
	}
	if withOmega != 1 {
		t.Fatalf("undelivered chunk sent %d times, want exactly 1: %d messages", withOmega, len(msgs))
	}
	if withAlpha != 1 {
		t.Fatalf("delivered chunk sent %d times, want exactly 1 — the retry duplicated it", withAlpha)
	}
}

// No retry fixes a message addressed to a chat that is not allowed to receive
// it, so it must fail loudly and never enter the queue.
func TestNotifyDoesNotQueueForDisallowedChat(t *testing.T) {
	g, _ := newGatewayWithOutbox(t, "")

	if err := g.Notify(context.Background(), 999, "brief"); err == nil {
		t.Fatal("an unallowed chat must be rejected")
	}
	if got := g.outbox.pending(); got != 0 {
		t.Fatalf("pending = %d, want nothing queued", got)
	}
}

// The work is done and the agent believes that he knows the answer, so an answer that cannot be sent is
// kept, and is a part of the conversation once it arrives.
func TestAChatReplyThatFailsIsDeliveredLater(t *testing.T) {
	g, fake := newGatewayWithOutbox(t, "")
	g.transcript = openTranscript(t)
	fake.setFailSends(true, 0)

	g.respond(context.Background(), 1, "hello")
	if got := g.outbox.pending(); got != 1 || g.outbox.entries[0].Source != transcript.SourceChat {
		t.Fatalf("%d wait", got)
	}
	fake.setFailSends(false, 0)
	g.outbox.flush(context.Background(), g.once, time.Now())
	said, err := g.transcript.Recent(context.Background(), 1, time.Now().Add(-time.Hour), 10, transcript.SourceChat)
	if got := fake.messages(); len(got) != 1 || err != nil || len(said) != 1 || said[0].Text != "x" {
		t.Errorf("sent %q, recorded %+v, %v", got, said, err)
	}
}

// A corrupt state file must not stop the agent from starting.
func TestOutboxDiscardsUnreadableState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := newOutbox(path, quiet())
	if o.pending() != 0 {
		t.Fatal("a corrupt outbox should start empty rather than fail")
	}
}
