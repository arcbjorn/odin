package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/arcbjorn/odin/agent"
	"github.com/arcbjorn/odin/model"
)

// Git reads repository history through an agentic-git JSON API.
//
// The API is read-only by construction and scoped by its bearer token: a
// repository the token was not granted is indistinguishable from one that
// does not exist. Nothing here clones, and nothing touches a mirror on disk.
//
// git_activity is the tool a coach actually wants: one call, every readable
// repository, commits since a date, grouped and dated in the profile's zone.
// Composing that from per-repository logs would cost a turn per repository.
type Git struct {
	http    *http.Client
	baseURL string
	token   string
	loc     *time.Location
}

// GitConfig configures the git toolset.
type GitConfig struct {
	// BaseURL is the API root, e.g. http://100.64.0.1:2224 (no trailing /v1).
	BaseURL string
	// Token is the bearer token. Profile assembly resolves it from the
	// configured environment variable; it is never in config.
	Token string
	// Location renders commit times in the user's zone, not the author's
	// offset, so "yesterday" means his yesterday.
	Location *time.Location
	Timeout  time.Duration
}

const (
	maxGitBytes         = 64 << 10
	defaultActivityDays = 7
	maxActivityLimit    = 500
	maxLogLimit         = 200
	activitySubjects    = 5
)

// NewGit builds the git toolset.
func NewGit(cfg GitConfig) (*Git, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("git: invalid api url %q", cfg.BaseURL)
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, fmt.Errorf("git: token is required")
	}
	loc := cfg.Location
	if loc == nil {
		loc = time.UTC
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	return &Git{
		http:    &http.Client{Timeout: timeout},
		baseURL: base,
		token:   cfg.Token,
		loc:     loc,
	}, nil
}

// Tools returns the git tools.
func (g *Git) Tools() []agent.Tool {
	return []agent.Tool{g.activityTool(), g.logTool()}
}

func (g *Git) activityTool() agent.Tool {
	return agent.Tool{
		Def: model.Tool{
			Name: "git_activity",
			Description: "Commit activity across every repository this profile may read, since a date: " +
				"per repository the commit count, the days touched, first and last commit time, and the latest subjects. " +
				"This is the evidence of what the user actually worked on and when — read it before asking him.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"since": map[string]any{"type": "string", "description": "Git date syntax, e.g. '2026-09-01' or '3 days ago'. Default: 7 days ago."},
					"limit": map[string]any{"type": "integer", "description": "Max commits to read per repository (default 200, max 500)."},
				},
			},
		},
		Handle: g.handleActivity,
	}
}

func (g *Git) logTool() agent.Tool {
	return agent.Tool{
		Def: model.Tool{
			Name:        "git_log",
			Description: "Recent commits of one repository, newest first: short sha, local time, subject.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":  map[string]any{"type": "string", "description": "Repository name as listed by git_activity."},
					"since": map[string]any{"type": "string", "description": "Optional git date syntax."},
					"path":  map[string]any{"type": "string", "description": "Optional: only commits touching this path."},
					"limit": map[string]any{"type": "integer", "description": "Max commits (default 20, max 200)."},
				},
				"required": []string{"repo"},
			},
		},
		Handle: g.handleLog,
	}
}

type gitRepo struct {
	Name        string `json:"name"`
	Healthy     bool   `json:"healthy"`
	LastSuccess string `json:"last_success"`
}

type gitCommit struct {
	Short   string `json:"short"`
	Author  string `json:"author"`
	Date    string `json:"date"`
	Subject string `json:"subject"`
}

type activityInput struct {
	Since string `json:"since"`
	Limit int    `json:"limit"`
}

type logInput struct {
	Repo  string `json:"repo"`
	Since string `json:"since"`
	Path  string `json:"path"`
	Limit int    `json:"limit"`
}

type repoActivity struct {
	name     string
	commits  []gitCommit
	days     map[string]bool
	first    time.Time
	last     time.Time
	unparsed int
}

func (g *Git) handleActivity(ctx context.Context, raw json.RawMessage) (string, error) {
	var in activityInput
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return "", fmt.Errorf("invalid input: %w", err)
		}
	}
	since := strings.TrimSpace(in.Since)
	if since == "" {
		since = fmt.Sprintf("%d days ago", defaultActivityDays)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > maxActivityLimit {
		limit = maxActivityLimit
	}

	repos, err := g.repos(ctx)
	if err != nil {
		return "", err
	}
	if len(repos) == 0 {
		return "(no repositories are readable by this token)", nil
	}

	var active []repoActivity
	var quiet, failed []string
	for _, r := range repos {
		commits, err := g.log(ctx, r.Name, since, "", limit)
		if err != nil {
			failed = append(failed, r.Name+" ("+err.Error()+")")
			continue
		}
		if len(commits) == 0 {
			quiet = append(quiet, r.Name)
			continue
		}
		a := repoActivity{name: r.Name, commits: commits, days: map[string]bool{}}
		for _, c := range commits {
			t, ok := g.localTime(c.Date)
			if !ok {
				a.unparsed++
				continue
			}
			a.days[t.Format("2006-01-02")] = true
			if a.first.IsZero() || t.Before(a.first) {
				a.first = t
			}
			if t.After(a.last) {
				a.last = t
			}
		}
		active = append(active, a)
	}
	sort.Slice(active, func(i, j int) bool {
		if len(active[i].commits) != len(active[j].commits) {
			return len(active[i].commits) > len(active[j].commits)
		}
		return active[i].name < active[j].name
	})

	var b strings.Builder
	fmt.Fprintf(&b, "since %s: %d repositories readable, %d with commits\n", since, len(repos), len(active))
	for _, a := range active {
		fmt.Fprintf(&b, "\n%s: %d commits on %d days", a.name, len(a.commits), len(a.days))
		if !a.first.IsZero() {
			fmt.Fprintf(&b, ", %s .. %s", a.first.Format("Mon 2006-01-02 15:04"), a.last.Format("Mon 2006-01-02 15:04"))
		}
		if len(a.commits) >= limit {
			fmt.Fprintf(&b, " (capped at %d; raise limit for the full count)", limit)
		}
		b.WriteByte('\n')
		for i, c := range a.commits {
			if i >= activitySubjects {
				break
			}
			b.WriteString("  ")
			if t, ok := g.localTime(c.Date); ok {
				b.WriteString(t.Format("01-02 15:04"))
			} else {
				b.WriteString(c.Date)
			}
			b.WriteString("  ")
			b.WriteString(c.Subject)
			b.WriteByte('\n')
		}
	}
	if len(quiet) > 0 {
		sort.Strings(quiet)
		fmt.Fprintf(&b, "\nno commits: %s\n", strings.Join(quiet, ", "))
	}
	if len(failed) > 0 {
		fmt.Fprintf(&b, "\nunreadable: %s\n", strings.Join(failed, "; "))
	}
	return truncateGit(b.String()), nil
}

func (g *Git) handleLog(ctx context.Context, raw json.RawMessage) (string, error) {
	var in logInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid input: %w", err)
	}
	repo := strings.TrimSpace(in.Repo)
	if repo == "" || strings.ContainsAny(repo, "/?#%\\ ") {
		return "", fmt.Errorf("invalid repo name %q", in.Repo)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > maxLogLimit {
		limit = maxLogLimit
	}
	commits, err := g.log(ctx, repo, strings.TrimSpace(in.Since), strings.TrimSpace(in.Path), limit)
	if err != nil {
		return "", err
	}
	if len(commits) == 0 {
		return "(no commits)", nil
	}
	var b strings.Builder
	for _, c := range commits {
		b.WriteString(c.Short)
		b.WriteString("  ")
		if t, ok := g.localTime(c.Date); ok {
			b.WriteString(t.Format("2006-01-02 15:04"))
		} else {
			b.WriteString(c.Date)
		}
		b.WriteString("  ")
		b.WriteString(c.Subject)
		b.WriteByte('\n')
	}
	return truncateGit(b.String()), nil
}

func (g *Git) repos(ctx context.Context) ([]gitRepo, error) {
	var out struct {
		Repos []gitRepo `json:"repos"`
	}
	if err := g.get(ctx, "/v1/repos", nil, &out); err != nil {
		return nil, err
	}
	return out.Repos, nil
}

func (g *Git) log(ctx context.Context, repo, since, path string, limit int) ([]gitCommit, error) {
	q := url.Values{}
	q.Set("limit", fmt.Sprint(limit))
	if since != "" {
		q.Set("since", since)
	}
	if path != "" {
		q.Set("path", path)
	}
	var out struct {
		Commits []gitCommit `json:"commits"`
	}
	if err := g.get(ctx, "/v1/repos/"+url.PathEscape(repo)+"/log", q, &out); err != nil {
		return nil, err
	}
	return out.Commits, nil
}

// get performs one API call. Every response is JSON, including errors, whose
// "error" field is surfaced verbatim.
func (g *Git) get(ctx context.Context, path string, q url.Values, out any) error {
	target := g.baseURL + path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/json")
	resp, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("git api request failed: %w", err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(payload, &e) == nil && e.Error != "" {
			return fmt.Errorf("git api: %s", e.Error)
		}
		return fmt.Errorf("git api: http %d", resp.StatusCode)
	}
	if err := json.Unmarshal(payload, out); err != nil {
		return fmt.Errorf("git api: invalid json: %w", err)
	}
	return nil
}

func (g *Git) localTime(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t.In(g.loc), true
}

func truncateGit(s string) string {
	if len(s) <= maxGitBytes {
		return s
	}
	return s[:maxGitBytes] + "\n(truncated)"
}
