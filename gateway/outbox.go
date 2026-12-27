package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/arcbjorn/odin/transcript"
)

const outboxVersion = 1

// Bounds on the outbox. A queue that grows without limit, or that replays a
// day-old briefing as if it were fresh, is worse than the loss it prevents.
const (
	maxOutboxEntries = 50
	maxOutboxAge     = 24 * time.Hour

	// The time between two attempts doubles up to this. A count of attempts is no
	// bound: the poll that they follow returns every minute, and at once in a chat.
	maxOutboxPause = 30 * time.Minute

	// delayNoticeAfter is how late a message has to be before it is labelled.
	// A scheduled brief that arrives hours after its window must not read as
	// if it were written just now — the scheduler skips stale runs for the
	// same reason.
	delayNoticeAfter = 5 * time.Minute
)

// outbox persists messages that could not be delivered so an outage costs a
// late message rather than the model's work.
//
// The tokens are spent, and what the tools did is done. After a scheduled job
// nobody is waiting who could notice, and in a chat the agent believes that the
// user knows the answer. Entries survive a restart, and a
// failed Notify still reports its error so the run is recorded as failed —
// the queue makes the content recoverable, it does not hide the fault.
type outbox struct {
	// path is where entries persist. Empty keeps the queue in memory only,
	// which is what a gateway built without a profile directory gets.
	path string
	log  *slog.Logger

	// mu is also held while the file is written, so that an older queue never replaces a newer one.
	mu      sync.Mutex
	entries []*outboxEntry
}

type outboxEntry struct {
	message
	QueuedAt time.Time `json:"queued_at"`
	Attempts int       `json:"attempts"`
	// NotBefore is when the next attempt is due.
	NotBefore time.Time `json:"not_before,omitzero"`
}

type outboxFile struct {
	Version int            `json:"version"`
	Entries []*outboxEntry `json:"entries"`
}

// newOutbox loads any persisted queue. A corrupt or unreadable file is
// reported and discarded rather than blocking startup: the agent running
// matters more than one undelivered message.
func newOutbox(path string, log *slog.Logger) *outbox {
	if log == nil {
		log = slog.Default()
	}
	o := &outbox{path: path, log: log}
	if path == "" {
		return o
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Warn("could not read outbox; starting empty", "path", path, "error", err)
		}
		return o
	}
	var file outboxFile
	if err := json.Unmarshal(raw, &file); err != nil || file.Version != outboxVersion {
		log.Warn("discarding unreadable outbox", "path", path, "error", err)
		return o
	}
	o.entries = file.Entries
	for _, entry := range o.entries {
		entry.NotBefore = time.Time{} // the pause was for what is over now
	}
	if len(o.entries) > 0 {
		log.Info("restored undelivered messages", "count", len(o.entries))
	}
	return o
}

// queue stores a message for a later attempt, dropping the oldest entries
// once the queue is full.
func (o *outbox) queue(entry outboxEntry) {
	if entry.Text == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.entries = append(o.entries, &entry)
	if len(o.entries) > maxOutboxEntries {
		dropped := len(o.entries) - maxOutboxEntries
		o.log.Warn("outbox full, dropping oldest messages", "dropped", dropped)
		o.entries = o.entries[dropped:]
	}
	o.persist()
}

// sender delivers one message, returning whatever was left undelivered, so that a partial
// send re-queues only the chunks that never landed instead of repeating the ones that did.
type sender func(ctx context.Context, m message) (undelivered string, err error)

// flush retries every queued message whose time has come. Entries that are too old
// are dropped with a warning: at some point a message
// is stale enough that delivering it is the wrong outcome.
//
// Sending takes a while, and a job can queue its message meanwhile. So flush changes the
// entries that it handled, and leaves the queue as it finds it.
func (o *outbox) flush(ctx context.Context, deliver sender, now time.Time) {
	o.mu.Lock()
	pending := append([]*outboxEntry(nil), o.entries...)
	o.mu.Unlock()

	delivered := 0
	for _, entry := range pending {
		if ctx.Err() != nil {
			return
		}
		if now.Before(entry.NotBefore) {
			continue
		}
		age := now.Sub(entry.QueuedAt)
		if age > maxOutboxAge {
			o.log.Error("dropping undelivered message",
				"chat_id", entry.ChatID, "age", age.Round(time.Minute),
				"attempts", entry.Attempts, "bytes", len(entry.Text))
			o.settle(entry, "", nil, now)
			continue
		}

		m := entry.message
		if m.Source == "" {
			m.Source = transcript.SourceOutbox // an older version did not keep it
		}
		m.Text = withDelayNotice(entry.Text, age)
		undelivered, err := deliver(ctx, m)
		if err == nil {
			delivered++
		}
		if undelivered == strings.TrimSpace(m.Text) {
			undelivered = entry.Text // the notice is made anew each time
		}
		o.settle(entry, undelivered, err, now)
	}
	if delivered > 0 {
		o.log.Info("delivered queued messages", "count", delivered, "remaining", o.pending())
	}
}

// settle keeps what is left of an entry after an attempt, or removes it when nothing is.
func (o *outbox) settle(entry *outboxEntry, undelivered string, err error, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err != nil {
		if undelivered != "" {
			entry.Text = undelivered
		}
		entry.Attempts++
		entry.NotBefore = now.Add(min(time.Minute<<min(entry.Attempts-1, 10), maxOutboxPause))
	} else {
		o.entries = slices.DeleteFunc(o.entries, func(e *outboxEntry) bool { return e == entry })
	}
	o.persist()
}

func (o *outbox) pending() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.entries)
}

// persist writes the queue atomically. A write failure is logged and the
// in-memory queue kept, so a full disk costs durability across a restart
// rather than the message itself. The caller holds mu.
func (o *outbox) persist() {
	if o.path == "" {
		return
	}
	file := outboxFile{Version: outboxVersion, Entries: o.entries}

	if err := os.MkdirAll(filepath.Dir(o.path), 0o700); err != nil {
		o.log.Warn("could not create outbox directory", "error", err)
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(o.path), ".outbox-*.tmp")
	if err != nil {
		o.log.Warn("could not persist outbox", "error", err)
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		o.log.Warn("could not persist outbox", "error", err)
		return
	}
	if err := json.NewEncoder(tmp).Encode(file); err != nil {
		tmp.Close()
		o.log.Warn("could not persist outbox", "error", err)
		return
	}
	if err := tmp.Close(); err != nil {
		o.log.Warn("could not persist outbox", "error", err)
		return
	}
	if err := os.Rename(tmpName, o.path); err != nil {
		o.log.Warn("could not persist outbox", "error", err)
	}
}

// withDelayNotice labels a message that missed its moment, so late output is
// never mistaken for current.
func withDelayNotice(text string, age time.Duration) string {
	if age < delayNoticeAfter {
		return text
	}
	return fmt.Sprintf("_(delayed %s)_\n\n%s", roundAge(age), text)
}

func roundAge(age time.Duration) time.Duration {
	if age >= time.Hour {
		return age.Round(time.Hour)
	}
	return age.Round(time.Minute)
}
