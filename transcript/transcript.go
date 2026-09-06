// Package transcript is the durable record of everything said through the
// gateway: what the user sent, what the agent replied, what a scheduled job
// delivered. It exists because the alternative was nothing — sessions lived
// in memory, expired daily, and there was no way to answer "what did you send
// me on Tuesday" or "what did I tell you about X" except to guess.
//
// Two readers: the agent, through the recall tool (full-text search), and the
// gateway, which rebuilds a chat's recent history from it after a restart so
// a redeploy does not amputate a conversation mid-thought.
package transcript

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/arcbjorn/odin/agent"
	"github.com/arcbjorn/odin/model"
	_ "modernc.org/sqlite"
)

// Roles.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// Sources say how a message got here. Chat-shaped ones take part in session
// restore; the rest are context the conversation never saw.
const (
	SourceChat   = "chat"   // typed in the chat
	SourceButton = "button" // a tapped keyboard button, as the text it stands for
	SourceVoice  = "voice"  // a voice note, transcribed
	SourceOutbox = "outbox" // a retried delivery of queued job output
	SourceFlush  = "flush"  // the archival turn's own output (never sent)
)

// JobSource labels a scheduled job's delivery, e.g. "job:Morning brief".
func JobSource(name string) string { return "job:" + name }

// Entry is one recorded message.
type Entry struct {
	ID        int64
	At        time.Time // UTC
	ChatID    int64
	Role      string
	Source    string
	Text      string
	MessageID int64 // Telegram message id when known
}

// Store is the SQLite-backed transcript.
type Store struct {
	db  *sql.DB
	loc *time.Location
}

// Open creates or opens the transcript database at path.
func Open(path string, loc *time.Location) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("transcript path is required")
	}
	if loc == nil {
		loc = time.UTC
	}
	dsn := (&url.URL{Scheme: "file", Path: path}).String() + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open transcript: %w", err)
	}
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS messages (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			at         TEXT    NOT NULL,
			chat_id    INTEGER NOT NULL,
			role       TEXT    NOT NULL,
			source     TEXT    NOT NULL,
			text       TEXT    NOT NULL,
			message_id INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_chat_at ON messages(chat_id, at)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(text, content='messages', content_rowid='id')`,
		`CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
			INSERT INTO messages_fts(rowid, text) VALUES (new.id, new.text);
		END`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("init transcript: %w", err)
		}
	}
	return &Store{db: db, loc: loc}, nil
}

// Close releases the database.
func (s *Store) Close() error { return s.db.Close() }

// Record appends one message. An empty text is not recorded: nothing was
// said, and a blank row would only pad the search index.
func (s *Store) Record(ctx context.Context, e Entry) error {
	text := strings.TrimSpace(e.Text)
	if text == "" {
		return nil
	}
	at := e.At
	if at.IsZero() {
		at = time.Now()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO messages (at, chat_id, role, source, text, message_id) VALUES (?, ?, ?, ?, ?, ?)`,
		at.UTC().Format(time.RFC3339), e.ChatID, e.Role, e.Source, text, e.MessageID)
	if err != nil {
		return fmt.Errorf("record transcript: %w", err)
	}
	return nil
}

// Recent returns a chat's messages since a time, oldest first, capped at
// limit (newest kept). Only the given sources are included, so a caller
// rebuilding a conversation can leave out job deliveries that were never
// part of it.
func (s *Store) Recent(ctx context.Context, chatID int64, since time.Time, limit int, sources ...string) ([]Entry, error) {
	if limit <= 0 {
		limit = 200
	}
	q := `SELECT id, at, chat_id, role, source, text, message_id FROM messages WHERE chat_id = ? AND at >= ?`
	args := []any{chatID, since.UTC().Format(time.RFC3339)}
	if len(sources) > 0 {
		q += ` AND source IN (` + strings.TrimRight(strings.Repeat("?,", len(sources)), ",") + `)`
		for _, src := range sources {
			args = append(args, src)
		}
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := scan(rows)
	if err != nil {
		return nil, err
	}
	// Newest first from the query; the caller wants them in order.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// Search runs a full-text query, newest first. The query is tokenised and
// every token quoted, so punctuation the user types ("what's", "c++") is
// matched as text rather than parsed as FTS syntax.
func (s *Store) Search(ctx context.Context, query string, since time.Time, limit int) ([]Entry, error) {
	match := ftsQuery(query)
	if match == "" {
		return nil, fmt.Errorf("search needs at least one word")
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT m.id, m.at, m.chat_id, m.role, m.source, m.text, m.message_id
		 FROM messages_fts f JOIN messages m ON m.id = f.rowid
		 WHERE messages_fts MATCH ? AND m.at >= ?
		 ORDER BY m.id DESC LIMIT ?`,
		match, since.UTC().Format(time.RFC3339), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scan(rows)
}

// ftsQuery turns free text into an FTS5 expression: each word quoted, all
// required. Quotes inside a word are doubled per FTS5's own escaping.
func ftsQuery(query string) string {
	var parts []string
	for _, w := range strings.Fields(query) {
		w = strings.Trim(w, `"'`)
		if w == "" {
			continue
		}
		parts = append(parts, `"`+strings.ReplaceAll(w, `"`, `""`)+`"`)
	}
	return strings.Join(parts, " ")
}

func scan(rows *sql.Rows) ([]Entry, error) {
	var out []Entry
	for rows.Next() {
		var e Entry
		var at string
		if err := rows.Scan(&e.ID, &at, &e.ChatID, &e.Role, &e.Source, &e.Text, &e.MessageID); err != nil {
			return nil, err
		}
		if t, err := time.Parse(time.RFC3339, at); err == nil {
			e.At = t
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Format renders entries for a reader, one per line, times in the store's
// zone, long texts trimmed.
func (s *Store) Format(entries []Entry, width int) string {
	if len(entries) == 0 {
		return "(nothing recorded)"
	}
	if width <= 0 {
		width = 400
	}
	var b strings.Builder
	for _, e := range entries {
		text := strings.Join(strings.Fields(e.Text), " ")
		if len(text) > width {
			text = text[:width] + "…"
		}
		who := e.Role
		if e.Role == RoleAssistant && strings.HasPrefix(e.Source, "job:") {
			who = e.Source
		} else if e.Source == SourceVoice {
			who = "user (voice)"
		}
		fmt.Fprintf(&b, "%s  %s: %s\n", e.At.In(s.loc).Format("2006-01-02 15:04"), who, text)
	}
	return b.String()
}

// Tool is the agent's recall tool: full-text search over the transcript.
func (s *Store) Tool() agent.Tool {
	return agent.Tool{
		Def: model.Tool{
			Name: "recall",
			Description: "Search past conversations and delivered briefs by words. Use it when the user refers to something said earlier " +
				"('what did I tell you about X', 'the thing you sent on Tuesday') instead of guessing or asking again.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "Words to look for; all must appear."},
					"days":  map[string]any{"type": "integer", "description": "How far back to look (default 90)."},
					"limit": map[string]any{"type": "integer", "description": "Max messages (default 20, max 100)."},
				},
				"required": []string{"query"},
			},
		},
		Handle: s.handleRecall,
	}
}

type recallInput struct {
	Query string `json:"query"`
	Days  int    `json:"days"`
	Limit int    `json:"limit"`
}

func (s *Store) handleRecall(ctx context.Context, raw json.RawMessage) (string, error) {
	var in recallInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid input: %w", err)
	}
	days := in.Days
	if days <= 0 {
		days = 90
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	entries, err := s.Search(ctx, in.Query, time.Now().AddDate(0, 0, -days), limit)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "(no matching messages)", nil
	}
	return s.Format(entries, 600), nil
}
