package transcript

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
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
