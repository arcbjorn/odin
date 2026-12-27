package transcript

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "transcript.sqlite"), time.UTC)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestRecordRecentAndSearch(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	base := time.Date(2026, 9, 6, 10, 0, 0, 0, time.UTC)
	for i, e := range []Entry{
		{ChatID: 1, Role: RoleUser, Source: SourceChat, Text: "current weight 77.7 kg"},
		{ChatID: 1, Role: RoleAssistant, Source: SourceChat, Text: "Logged 77.7 kg."},
		{ChatID: 1, Role: RoleAssistant, Source: JobSource("Morning brief"), Text: "act by 2026-09-10: Nerdearla"},
		{ChatID: 1, Role: RoleUser, Source: SourceVoice, Text: "idea: what's a cheap way to test the matcher"},
		{ChatID: 2, Role: RoleUser, Source: SourceChat, Text: "weight 90"},
		{ChatID: 1, Role: RoleUser, Source: SourceChat, Text: "   "},
	} {
		e.At = base.Add(time.Duration(i) * time.Minute)
		if err := s.Record(ctx, e); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}

	recent, err := s.Recent(ctx, 1, base, 10, SourceChat, SourceVoice)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 3 || recent[0].Text != "current weight 77.7 kg" || recent[2].Source != SourceVoice {
		t.Fatalf("Recent: %+v", recent)
	}

	hits, err := s.Search(ctx, "weight", base.Add(-time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ChatID != 2 {
		t.Fatalf("Search newest-first across chats: %+v", hits)
	}
	hits, err = s.Search(ctx, `what's matcher`, base.Add(-time.Hour), 10)
	if err != nil || len(hits) != 1 || hits[0].Source != SourceVoice {
		t.Fatalf("punctuated query should still match: err=%v hits=%+v", err, hits)
	}
	if _, err := s.Search(ctx, `""`, base, 10); err == nil {
		t.Fatal("an empty query should be rejected")
	}
}

func TestRecallToolFormats(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	_ = s.Record(ctx, Entry{At: time.Now().Add(-time.Hour), ChatID: 1, Role: RoleAssistant, Source: JobSource("Weekly debrief"), Text: "Swim: 13,250 m over 5 sessions"})
	out, err := s.handleRecall(ctx, json.RawMessage(`{"query":"swim sessions"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "job:Weekly debrief: Swim: 13,250 m") {
		t.Fatalf("unexpected recall output:\n%s", out)
	}
	out, _ = s.handleRecall(ctx, json.RawMessage(`{"query":"unicorn"}`))
	if out != "(no matching messages)" {
		t.Fatalf("miss should say so, got %q", out)
	}
}

// A chat goes on when a new version opens what an older one wrote, and nothing in it waits for an answer.
func TestATranscriptOfAnOlderVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, at TEXT NOT NULL, chat_id INTEGER NOT NULL, role TEXT NOT NULL,
			source TEXT NOT NULL, text TEXT NOT NULL, message_id INTEGER NOT NULL DEFAULT 0)`,
		`CREATE VIRTUAL TABLE messages_fts USING fts5(text, content='messages', content_rowid='id')`,
		`CREATE TRIGGER messages_ai AFTER INSERT ON messages BEGIN INSERT INTO messages_fts(rowid, text) VALUES (new.id, new.text); END`,
		`INSERT INTO messages (at, chat_id, role, source, text, message_id) VALUES ('2099-01-01T00:00:00Z', 1, 'user', 'chat', 'never answered', 5)`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	ctx, since := context.Background(), time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC)
	// Two processes at once, as with an `odin ask` beside the one that starts.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s, err := Open(path, time.UTC); err != nil {
				t.Error(err)
			} else {
				s.Close()
			}
		}()
	}
	wg.Wait()
	for range 2 { // and the second start finds what the first one made
		s, err := Open(path, time.UTC)
		if err != nil {
			t.Fatal(err)
		}
		if open, err := s.Waiting(ctx, 1, since); err != nil || len(open) != 0 {
			t.Errorf("%+v, %v", open, err)
		}
		if found, err := s.Search(ctx, "answered", since, 5); err != nil || len(found) != 1 {
			t.Errorf("%+v, %v", found, err)
		}
		s.Close()
	}
}

func TestAMessageWaitsUntilItIsAnswered(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.sqlite"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	waiting := func() string {
		t.Helper()
		open, err := s.Waiting(ctx, 1, time.Now().Add(-time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, e := range open {
			texts = append(texts, fmt.Sprintf("%s/%d/%s", e.Text, e.Attempts, e.Steps))
		}
		return strings.Join(texts, " ")
	}
	do := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for id := range int64(3) {
		do(s.Record(ctx, Entry{ChatID: 1, Role: RoleUser, Source: SourceVoice, Text: fmt.Sprint("m", id+1), MessageID: id + 1, Waits: true}))
	}
	do(s.Record(ctx, Entry{ChatID: 2, Role: RoleUser, Source: SourceChat, Text: "another chat", MessageID: 2, Waits: true}))
	do(s.Begun(ctx, 1, 2))
	do(s.Done(ctx, 1, 2, "one"))
	do(s.Done(ctx, 1, 2, "\n\ntwo\n"))
	do(s.Record(ctx, Entry{ChatID: 1, Role: RoleAssistant, Source: SourceChat, Text: "a", MessageID: 1}))
	do(s.Record(ctx, Entry{ChatID: 1, Role: RoleAssistant, Source: JobSource("Brief"), Text: "no answer to anything"}))
	do(s.Answered(ctx, 1, 3))
	if got := waiting(); got != "m2/1/one\ntwo" {
		t.Errorf("%q", got)
	}
	do(s.Heard(ctx, 1, 2, "buy bread"))
	for words, want := range map[string]int{"bread": 1, "m2": 0} {
		if found, err := s.Search(ctx, words, time.Now().Add(-time.Hour), 5); err != nil || len(found) != want {
			t.Errorf("%s: %+v, %v", words, found, err)
		}
	}
}
