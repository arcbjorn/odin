package gateway

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/odin/model"
	"github.com/arcbjorn/odin/transcript"
)

func openTranscript(t *testing.T) *transcript.Store {
	t.Helper()
	s, err := transcript.Open(filepath.Join(t.TempDir(), "t.sqlite"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTranscriptRecordsBothDirectionsAndJobs(t *testing.T) {
	store := openTranscript(t)
	agent := &fakeAgent{reply: "Logged 77.7 kg."}
	g, _ := newGateway(t, agent, []int64{7})
	g.transcript = store

	g.handle(context.Background(), makeUpdate(1, 7, 7, "current weight 77.7 kg"))
	waitUntil(t, "reply", func() bool { return agent.callCount() == 1 })
	waitUntil(t, "recorded reply", func() bool {
		e, _ := store.Recent(context.Background(), 7, time.Now().Add(-time.Hour), 10)
		return len(e) == 2
	})
	if err := g.NotifyFrom(context.Background(), 7, transcript.JobSource("Morning brief"), "act by 2026-09-10: Nerdearla"); err != nil {
		t.Fatal(err)
	}

	all, _ := store.Recent(context.Background(), 7, time.Now().Add(-time.Hour), 10)
	if len(all) != 3 || all[0].Role != transcript.RoleUser || all[1].Text != "Logged 77.7 kg." || all[2].Source != "job:Morning brief" {
		t.Fatalf("transcript: %+v", all)
	}
	chatOnly, _ := store.Recent(context.Background(), 7, time.Now().Add(-time.Hour), 10, transcript.SourceChat)
	if len(chatOnly) != 2 {
		t.Fatalf("job delivery should not be chat-sourced: %+v", chatOnly)
	}
}

func TestSessionsRestoreFromTranscriptAfterRestart(t *testing.T) {
	store := openTranscript(t)
	ctx := context.Background()
	now := time.Now()
	_ = store.Record(ctx, transcript.Entry{At: now.Add(-30 * time.Minute), ChatID: 7, Role: transcript.RoleUser, Source: transcript.SourceChat, Text: "remember: bike on Sundays"})
	_ = store.Record(ctx, transcript.Entry{At: now.Add(-29 * time.Minute), ChatID: 7, Role: transcript.RoleAssistant, Source: transcript.SourceChat, Text: "Noted."})
	_ = store.Record(ctx, transcript.Entry{At: now.Add(-28 * time.Minute), ChatID: 7, Role: transcript.RoleAssistant, Source: transcript.JobSource("Morning brief"), Text: "NEXT — ship it"})
	_ = store.Record(ctx, transcript.Entry{At: now.Add(-1 * time.Minute), ChatID: 7, Role: transcript.RoleUser, Source: transcript.SourceChat, Text: "unanswered, restart hit"})
	_ = store.Record(ctx, transcript.Entry{At: now.Add(-9 * time.Hour), ChatID: 7, Role: transcript.RoleUser, Source: transcript.SourceChat, Text: "too old"})

	agent := &fakeAgent{reply: "ok"}
	g, _ := newGateway(t, agent, []int64{7})
	g.transcript = store
	g.restoreSessions(ctx)

	sess := g.session(7)
	h := sess.snapshot()
	if len(h) != 2 || h[0].Content != "remember: bike on Sundays" || h[1].Role != model.RoleAssistant {
		t.Fatalf("restored history: %+v", h)
	}

	// The next message continues the restored conversation.
	g.handle(ctx, makeUpdate(2, 7, 7, "and what did I say about Sundays?"))
	waitUntil(t, "turn", func() bool { return agent.callCount() == 1 })
	agent.mu.Lock()
	seen := agent.calls[0]
	agent.mu.Unlock()
	if len(seen) != 3 || seen[0].Content != "remember: bike on Sundays" {
		t.Fatalf("turn should carry restored history: %+v", seen)
	}
}

func TestExpiredSessionIsArchivedWithASilentTurn(t *testing.T) {
	store := openTranscript(t)
	agent := &fakeAgent{reply: "NO_REPLY"}
	g, fake := newGateway(t, agent, []int64{7})
	g.transcript = store
	g.sessionTTL = 50 * time.Millisecond

	g.handle(context.Background(), makeUpdate(1, 7, 7, "from now on, one-line answers"))
	waitUntil(t, "turn", func() bool { return agent.callCount() == 1 })
	time.Sleep(80 * time.Millisecond)
	g.sweepExpired(context.Background())
	waitUntil(t, "archival turn", func() bool { return agent.callCount() == 2 })

	agent.mu.Lock()
	archival := agent.calls[1]
	agent.mu.Unlock()
	last := archival[len(archival)-1]
	if last.Role != model.RoleUser || !strings.Contains(last.Content, "being archived") || archival[0].Content != "from now on, one-line answers" {
		t.Fatalf("archival turn should append the prompt to the old history: %+v", archival)
	}
	if got := fake.messages(); len(got) != 1 {
		t.Fatalf("the archival reply must never be sent, got %v", got)
	}
	g.mu.Lock()
	_, still := g.sessions[7]
	g.mu.Unlock()
	if still {
		t.Fatal("expired session should be dropped")
	}
}

func TestVoiceNoteIsTranscribedAndFramed(t *testing.T) {
	store := openTranscript(t)
	agent := &fakeAgent{reply: "Captured."}
	g, fake := newGateway(t, agent, []int64{7})
	g.transcript = store
	g.transcriber = stubTranscriber{text: "idea: cheap matcher test"}
	fake.fileBody = "OggS-bytes"

	var u update
	raw := `{"update_id": 9, "message": {"message_id": 4, "from": {"id": 7, "username": "t"}, "chat": {"id": 7},
		"voice": {"file_id": "abc", "duration": 12}}}`
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		t.Fatal(err)
	}
	g.handle(context.Background(), u)
	waitUntil(t, "turn", func() bool { return agent.callCount() == 1 })
	agent.mu.Lock()
	seen := agent.calls[0][0].Content
	agent.mu.Unlock()
	if !strings.HasPrefix(seen, "[voice note, 12s, machine-transcribed") || !strings.HasSuffix(seen, "idea: cheap matcher test") {
		t.Fatalf("framed transcript: %q", seen)
	}
	waitUntil(t, "recorded", func() bool {
		e, _ := store.Recent(context.Background(), 7, time.Now().Add(-time.Hour), 10, transcript.SourceVoice)
		return len(e) == 1 && e[0].Text == "idea: cheap matcher test"
	})
}

func TestVoiceNoteWithoutTranscriberSaysSo(t *testing.T) {
	agent := &fakeAgent{reply: "x"}
	g, fake := newGateway(t, agent, []int64{7})
	var u update
	_ = json.Unmarshal([]byte(`{"update_id": 9, "message": {"message_id": 4, "from": {"id": 7}, "chat": {"id": 7}, "voice": {"file_id": "abc", "duration": 3}}}`), &u)
	g.handle(context.Background(), u)
	waitUntil(t, "reply", func() bool { return len(fake.messages()) == 1 })
	if !strings.Contains(fake.messages()[0], "Voice notes aren't wired") || agent.callCount() != 0 {
		t.Fatalf("expected a not-wired reply and no agent turn, got %v", fake.messages())
	}
}

type stubTranscriber struct{ text string }

func (s stubTranscriber) Transcribe(_ context.Context, audio []byte, _ string) (string, error) {
	if string(audio) != "OggS-bytes" {
		return "", context.DeadlineExceeded
	}
	return s.text, nil
}
