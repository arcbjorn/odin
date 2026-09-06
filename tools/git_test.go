package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func gitServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI())
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/repos":
			_, _ = w.Write([]byte(`{"repos":[{"name":"busy","healthy":true},{"name":"idle","healthy":true},{"name":"broken","healthy":false}]}`))
		case r.URL.Path == "/v1/repos/busy/log":
			_, _ = w.Write([]byte(`{"commits":[
			  {"short":"c3","author":"o","date":"2026-09-04T23:30:00-03:00","subject":"feat: three"},
			  {"short":"c2","author":"o","date":"2026-09-04T10:00:00-03:00","subject":"fix: two"},
			  {"short":"c1","author":"o","date":"2026-09-02T09:00:00-03:00","subject":"feat: one"}]}`))
		case r.URL.Path == "/v1/repos/idle/log":
			_, _ = w.Write([]byte(`{"commits":[]}`))
		case r.URL.Path == "/v1/repos/broken/log":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"mirror unavailable"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func newTestGit(t *testing.T, srv *httptest.Server) *Git {
	t.Helper()
	loc, _ := time.LoadLocation("Etc/GMT+3")
	g, err := NewGit(GitConfig{BaseURL: srv.URL + "/", Token: "secret", Location: loc})
	if err != nil {
		t.Fatalf("NewGit: %v", err)
	}
	return g
}

func TestGitActivityAggregatesPerRepo(t *testing.T) {
	srv, seen := gitServer(t)
	g := newTestGit(t, srv)

	out, err := g.handleActivity(context.Background(), json.RawMessage(`{"since":"3 days ago"}`))
	if err != nil {
		t.Fatalf("git_activity: %v", err)
	}
	for _, want := range []string{
		"3 repositories readable, 1 with commits",
		"busy: 3 commits on 2 days, Wed 2026-09-02 09:00 .. Fri 2026-09-04 23:30",
		"09-04 23:30  feat: three",
		"no commits: idle",
		"unreadable: broken (git api: mirror unavailable)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	joined := strings.Join(*seen, "\n")
	if !strings.Contains(joined, "since=3+days+ago") {
		t.Errorf("since was not passed through encoded:\n%s", joined)
	}
}

func TestGitActivityDefaultsToAWeek(t *testing.T) {
	srv, seen := gitServer(t)
	g := newTestGit(t, srv)
	if _, err := g.handleActivity(context.Background(), nil); err != nil {
		t.Fatalf("git_activity: %v", err)
	}
	if !strings.Contains(strings.Join(*seen, "\n"), "since=7+days+ago") {
		t.Errorf("default since missing:\n%s", strings.Join(*seen, "\n"))
	}
}

func TestGitLogRendersLocalTime(t *testing.T) {
	srv, _ := gitServer(t)
	g := newTestGit(t, srv)
	out, err := g.handleLog(context.Background(), json.RawMessage(`{"repo":"busy","limit":2}`))
	if err != nil {
		t.Fatalf("git_log: %v", err)
	}
	if !strings.HasPrefix(out, "c3  2026-09-04 23:30  feat: three\n") {
		t.Fatalf("unexpected log output:\n%s", out)
	}
	if _, err := g.handleLog(context.Background(), json.RawMessage(`{"repo":"../etc"}`)); err == nil {
		t.Fatal("a repo name with a path separator must be rejected")
	}
	if _, err := g.handleLog(context.Background(), json.RawMessage(`{"repo":"missing"}`)); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("API error should be surfaced, got %v", err)
	}
}

func TestGitRejectsBadConfig(t *testing.T) {
	if _, err := NewGit(GitConfig{BaseURL: "ftp://x", Token: "t"}); err == nil {
		t.Error("non-http url accepted")
	}
	if _, err := NewGit(GitConfig{BaseURL: "http://x:2224", Token: " "}); err == nil {
		t.Error("blank token accepted")
	}
}
