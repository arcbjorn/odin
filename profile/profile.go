// Package profile loads a single agent's configuration.
//
// A profile is a directory:
//
//	<root>/profiles/<name>/
//	  config.toml      model chain, toolset allowlist, limits
//	  SOUL.md          primary system prompt
//	  context/         optional ordered system-prompt fragments
//	  skills/          markdown skill documents
//	  migrations/      profile-owned database migrations
//	  notes/           the model's scoped file area
//	  db.sqlite        profile domain database
//	  state/           runtime state, including timezone override
//	  auth/            OAuth tokens, 0600
//
// Everything is profile-scoped. There are no globals and no default profile;
// a name that does not resolve to a directory is a hard error.
package profile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Profile is a loaded, validated agent configuration.
type Profile struct {
	Name string
	Dir  string
	// DataDir holds everything the agent writes: its database, notes,
	// credentials, state and backups. It is Dir unless LoadWithData names
	// another one.
	DataDir string

	// Soul is the system prompt, read from SOUL.md.
	Soul string
	// System is the ordered, stable composition of every configured system
	// file. Soul remains available for callers that only need the primary file.
	System string
	// sys is the reload state behind CurrentSystem. A pointer, so the shallow
	// copies made to build one provider share it rather than copying a lock.
	sys *systemState

	Config Config

	// Resolved paths. Every one is inside Dir.
	SkillsDir     string
	NotesDir      string
	DBPath        string
	AuthDir       string
	StateDir      string
	MigrationsDir string
}

// Config is the parsed config.toml.
type Config struct {
	// SystemFiles are composed in order into the stable prompt. Empty defaults
	// to SOUL.md for backward compatibility.
	SystemFiles []string

	// Toolsets is the allowlist. A tool absent here is never registered, so
	// the model cannot call it. This is a profile boundary, not a prompt rule.
	Toolsets []string

	// Providers is the fallback chain, in order. providers[0] is primary.
	Providers []ProviderConfig

	// Timezone is the committed default. A machine-local runtime override may
	// temporarily replace it while travelling.
	Timezone string

	MaxTurns  int
	MaxTokens int
	Effort    string

	Telegram TelegramConfig
	Web      WebConfig
	// Git configures the git toolset; required when "git" is in Toolsets.
	Git GitConfig
	// Transcribe, when its URL is set, turns Telegram voice notes into text.
	Transcribe TranscribeConfig
	Database   DatabaseConfig
	ToolRegs   []ToolRegConfig
}

// DatabaseConfig defines generic write boundaries. Domain behavior belongs in
// profile skills and schema constraints, not in the runtime tool.
type DatabaseConfig struct {
	// MaxAffectedRows rolls a write back when it would change more rows than
	// this. Zero disables the limit.
	MaxAffectedRows int64
}

// ToolRegConfig configures one remote typed tool registry ([[toolreg]]).
// Every field is required when the toolset is enabled: an agent that cannot
// reach an authenticated registry must fail at build, not at the first
// scheduled job.
type ToolRegConfig struct {
	// Name labels the registry and prefixes its tool names: a registry named
	// "health" exposes health_tools and health_tool.
	Name string
	// URL is the registry's catalog endpoint itself, e.g.
	// https://backend.example.com/v1/tools.
	URL string
	// TokenEnv names the env var holding the bearer token. The token itself
	// is never in config.
	TokenEnv string
}

// WebConfig configures the web toolset. All fields are optional: the defaults
// use the public markdown reader and leave search disabled.
type WebConfig struct {
	// ReaderURL is the markdown-reader prefix. Swappable so a self-hosted
	// reader can replace the public one without a code change.
	ReaderURL string
	// ReaderKeyEnv names an env var holding an optional reader key, which
	// raises the rate limit. The key itself is never in config.
	ReaderKeyEnv string
	// SearchURL points at a self-hosted SearXNG instance. Empty means no
	// search tool is offered at all.
	SearchURL string
}

// GitConfig points the git toolset at an agentic-git JSON API. Both values
// name environment variables: the address is tailnet-only and the token is a
// secret, so neither belongs in a file that is committed.
type GitConfig struct {
	// APIEnv names the env var holding the API root, e.g. http://100.64.0.1:2224.
	APIEnv string
	// TokenEnv names the env var holding the bearer token whose scope is the
	// whole security boundary: a repository it was not granted does not exist.
	TokenEnv string
}

// TranscribeConfig points voice-note transcription at an OpenAI-compatible
// /audio/transcriptions endpoint (OpenAI, Groq, a local whisper server).
// Empty URL means voice notes are answered with a one-line "not wired".
type TranscribeConfig struct {
	URL       string
	APIKeyEnv string
	Model     string
}

// ProviderConfig is one entry in the fallback chain.
type ProviderConfig struct {
	// Kind is "openai" (any OpenAI-compatible endpoint) or "anthropic".
	Kind    string
	Name    string
	Model   string
	BaseURL string

	// APIKeyEnv names the environment variable holding the key. The key
	// itself never appears in config.toml — systemd injects it via
	// EnvironmentFile from a 0600 file owned by the agent user.
	APIKeyEnv string

	// APIKeyCmd is a shell command whose stdout is the key, for a credential
	// that already lives in a secret store — sops, a password manager, a
	// vault CLI. It runs once at startup as the agent's own user, which is
	// the same trust boundary as APIKeyEnv rather than a new one. Mutually
	// exclusive with APIKeyEnv.
	APIKeyCmd string

	// APIMode selects the provider wire protocol. Empty means infer it from
	// Kind, provider name, and model. The explicit forms are chat_completions,
	// responses, and anthropic_messages.
	APIMode string

	// Subscription selects a first-party subscription preset. Codex, Claude,
	// xAI, and MiniMax use OAuth. Qwen and Kimi use plan API keys from
	// APIKeyEnv; no provider CLI credential stores are read.
	Subscription string

	// Accounts enables a named credential pool. Each account is stored in its
	// own auth/<provider>/<account>.json file and tried in declaration order.
	Accounts []string

	// OAuth marks a provider whose token lives in auth/<name>.json and is
	// refreshed before expiry.
	OAuth    bool
	ClientID string
	TokenURL string
	// DeviceURL is the device-authorization endpoint. Device flow is used
	// because the server is headless: no browser, no inbound port.
	DeviceURL string
	Scope     string

	// DropEffort suppresses reasoning_effort for models that reject it with
	// HTTP 400 even though they do reason.
	DropEffort bool

	// Effort overrides [agent].effort for this provider. One level cannot fit
	// a chain whose members are different model families, and /model can move
	// a conversation onto a model the profile-wide default was never chosen
	// for. Empty defers to [agent].effort.
	Effort string
}

// TelegramConfig configures the chat gateway.
type TelegramConfig struct {
	TokenEnv string
	// AllowedUsers is a strict allowlist of Telegram user IDs. Empty means
	// the gateway refuses to start.
	AllowedUsers []int64
	// ChatID is where scheduled jobs deliver. Defaults to the first allowed
	// user, which is correct for a single-user agent in a direct message.
	ChatID int64
}

// knownToolsets is the closed set of toolset names. A typo in config.toml
// must fail at load, not silently omit a capability at 07:00.
var knownToolsets = map[string]bool{
	"db":      true, // sqlite query + exec against db.sqlite
	"file":    true, // scoped read/write/list under notes/
	"skills":  true, // read markdown skill documents
	"web":     true, // fetch + search
	"shell":   true, // ops shell; confine its service user and credentials
	"toolreg": true, // remote typed tool registries ([[toolreg]] tables)
	"git":     true, // commit history through an agentic-git API ([git] table)
	"recall":  true, // full-text search over the gateway transcript
}

// Load reads and validates the profile named by name under root.
func Load(root, name string) (*Profile, error) {
	return LoadWithData(root, "", name)
}

// LoadWithData is Load for a profile that is installed read-only, as in a
// container image or a mounted configuration: what the agent writes goes to
// dataDir instead. An empty dataDir keeps everything in the profile.
func LoadWithData(root, dataDir, name string) (*Profile, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("profile name is required")
	}
	// A profile name is a directory name, never a path.
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return nil, fmt.Errorf("invalid profile name %q", name)
	}

	dir := filepath.Join(root, "profiles", name)

	// Gotcha #9, made impossible: no fallback, no default, no silent empty
	// profile. If the directory is not there, stop.
	info, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("profile %q does not exist at %s%s", name, dir, availableHint(root))
		}
		return nil, fmt.Errorf("stat profile %s: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("profile path %s is not a directory", dir)
	}

	if dataDir == "" {
		dataDir = dir
	} else if info, err := os.Stat(dataDir); err != nil {
		// Never created here: a volume that was not mounted would otherwise
		// look like an agent without a past.
		return nil, fmt.Errorf("data directory: %w", err)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("data directory %s is not a directory", dataDir)
	}

	p := &Profile{
		Name:          name,
		Dir:           dir,
		DataDir:       dataDir,
		SkillsDir:     filepath.Join(dir, "skills"),
		NotesDir:      filepath.Join(dataDir, "notes"),
		DBPath:        filepath.Join(dataDir, "db.sqlite"),
		AuthDir:       filepath.Join(dataDir, "auth"),
		StateDir:      filepath.Join(dataDir, "state"),
		MigrationsDir: filepath.Join(dir, "migrations"),
	}

	raw, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if err != nil {
		return nil, fmt.Errorf("read config.toml for profile %q: %w", name, err)
	}
	cfg, err := parseConfig(string(raw))
	if err != nil {
		return nil, fmt.Errorf("parse config.toml for profile %q: %w", name, err)
	}
	p.Config = cfg
	if len(p.Config.SystemFiles) == 0 {
		p.Config.SystemFiles = []string{"SOUL.md"}
	}

	soul, system, stamps, err := composeSystem(p.Dir, p.DataDir, p.Name, p.Config.SystemFiles)
	if err != nil {
		return nil, err
	}
	p.Soul, p.System, p.sys = soul, system, &systemState{stamps: stamps}

	if err := p.validate(); err != nil {
		return nil, fmt.Errorf("profile %q: %w", name, err)
	}
	return p, nil
}

// systemState guards Soul, System, and the file stamps across CurrentSystem
// calls from the job loop and chat turns at once.
type systemState struct {
	mu     sync.Mutex
	stamps []systemStamp
}

// systemStamp remembers a system file's identity so CurrentSystem can tell
// whether it changed without re-reading every file on every turn.
type systemStamp struct {
	name    string
	path    string // empty while an optional file is absent
	modTime time.Time
	size    int64
}

// optionalSystemFile reports whether a system file may be absent or empty.
// Files under notes/ are the agent's own: it writes them, and a profile that
// has not accumulated any yet is not misconfigured.
func optionalSystemFile(name string) bool {
	return strings.HasPrefix(filepath.ToSlash(filepath.Clean(name)), "notes/")
}

// composeSystem reads the system files in order into one prompt.
func composeSystem(profileDir, dataDir, profile string, names []string) (soul, system string, stamps []systemStamp, err error) {
	var parts []string
	for i, name := range names {
		dir := profileDir
		if optionalSystemFile(name) {
			dir = dataDir
			if _, statErr := os.Stat(filepath.Join(dir, filepath.Clean(name))); errors.Is(statErr, fs.ErrNotExist) {
				stamps = append(stamps, systemStamp{name: name})
				continue
			}
		}
		path, err := profileFile(dir, name)
		if err != nil {
			return "", "", nil, fmt.Errorf("system_files[%d]: %w", i, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", "", nil, fmt.Errorf("system_files[%d]: %w", i, err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return "", "", nil, fmt.Errorf("read system file %q for profile %q: %w", name, profile, err)
		}
		stamps = append(stamps, systemStamp{name: name, path: path, modTime: info.ModTime(), size: info.Size()})
		text := strings.TrimSpace(string(body))
		if text == "" {
			if optionalSystemFile(name) {
				continue
			}
			return "", "", nil, fmt.Errorf("system file %q for profile %q is empty", name, profile)
		}
		if name == "SOUL.md" {
			soul = text
		}
		parts = append(parts, text)
	}
	if soul == "" {
		return "", "", nil, fmt.Errorf("system_files must include SOUL.md")
	}
	return soul, strings.Join(parts, "\n\n"), stamps, nil
}

// CurrentSystem returns the composed system prompt, re-reading the files first
// if any changed on disk since they were last read.
//
// The agent keeps notes under notes/ that are part of its own prompt. Without
// this, what it wrote down would apply only after the next restart — which is
// the difference between a coach that remembers and one that takes minutes.
// A file that cannot be re-read keeps the last good prompt and reports why.
func (p *Profile) CurrentSystem() (system string, refreshed bool, err error) {
	if p.sys == nil {
		// Not loaded from disk (a test-built profile): nothing to re-read.
		return p.System, false, nil
	}
	p.sys.mu.Lock()
	defer p.sys.mu.Unlock()
	if !p.systemChanged() {
		return p.System, false, nil
	}
	soul, system, stamps, err := composeSystem(p.Dir, p.DataDir, p.Name, p.Config.SystemFiles)
	if err != nil {
		return p.System, false, err
	}
	p.Soul, p.System, p.sys.stamps = soul, system, stamps
	return p.System, true, nil
}

func (p *Profile) systemChanged() bool {
	for _, s := range p.sys.stamps {
		if s.path == "" {
			if _, err := os.Stat(filepath.Join(p.DataDir, filepath.Clean(s.name))); err == nil {
				return true
			}
			continue
		}
		info, err := os.Stat(s.path)
		if err != nil || !info.ModTime().Equal(s.modTime) || info.Size() != s.size {
			return true
		}
	}
	return false
}

func (p *Profile) validate() error {
	if p.Config.Timezone == "" {
		return fmt.Errorf("timezone is required")
	}
	if p.HasToolset("git") && (p.Config.Git.APIEnv == "" || p.Config.Git.TokenEnv == "") {
		return fmt.Errorf("git toolset needs a [git] table with api_env and token_env")
	}
	if p.Config.Transcribe.URL != "" && p.Config.Transcribe.Model == "" {
		return fmt.Errorf("[transcribe] needs a model")
	}
	if _, err := time.LoadLocation(p.Config.Timezone); err != nil {
		return fmt.Errorf("unknown timezone %q: %w", p.Config.Timezone, err)
	}
	if p.Config.Database.MaxAffectedRows < 0 {
		return fmt.Errorf("database max_affected_rows must not be negative")
	}
	systemSeen := make(map[string]bool, len(p.Config.SystemFiles))
	for _, name := range p.Config.SystemFiles {
		if systemSeen[name] {
			return fmt.Errorf("duplicate system file %q", name)
		}
		systemSeen[name] = true
	}
	if len(p.Config.Providers) == 0 {
		return fmt.Errorf("no providers configured")
	}
	seen := map[string]bool{}
	for i, pr := range p.Config.Providers {
		switch pr.Kind {
		case "openai", "anthropic":
		default:
			return fmt.Errorf("provider %d: unknown kind %q (want openai or anthropic)", i, pr.Kind)
		}
		if pr.Name == "" {
			return fmt.Errorf("provider %d: name is required", i)
		}
		if pr.APIKeyEnv != "" && !validEnvironmentName(pr.APIKeyEnv) {
			return fmt.Errorf("provider %q: invalid api_key_env %q", pr.Name, pr.APIKeyEnv)
		}
		if pr.APIKeyEnv != "" && pr.APIKeyCmd != "" {
			return fmt.Errorf("provider %q: api_key_env and api_key_cmd are mutually exclusive", pr.Name)
		}
		// The point of api_key_cmd is to fetch a secret, not to hold one. An
		// echoed literal would put the key straight into git, which the
		// rejected api_key/token/secret keys already exist to prevent.
		if strings.HasPrefix(strings.TrimSpace(pr.APIKeyCmd), "echo ") {
			return fmt.Errorf("provider %q: api_key_cmd must fetch the key, not echo it; use api_key_env for a literal", pr.Name)
		}
		if strings.ContainsAny(pr.Name, `/\`) || strings.Contains(pr.Name, "..") {
			return fmt.Errorf("provider %d: invalid name %q", i, pr.Name)
		}
		if seen[pr.Name] {
			return fmt.Errorf("duplicate provider name %q", pr.Name)
		}
		seen[pr.Name] = true
		if pr.Model == "" {
			return fmt.Errorf("provider %q: model is required", pr.Name)
		}
		if pr.Kind == "openai" && pr.BaseURL == "" && pr.Subscription == "" {
			return fmt.Errorf("provider %q: base_url is required for openai-compatible providers", pr.Name)
		}
		switch pr.APIMode {
		case "", "auto", "chat_completions", "responses", "anthropic_messages":
		default:
			return fmt.Errorf("provider %q: unknown api_mode %q", pr.Name, pr.APIMode)
		}
		if !validEffort(pr.Effort) {
			return fmt.Errorf("provider %q: effort %q is not one of low, medium, high", pr.Name, pr.Effort)
		}
		if pr.Effort != "" && pr.DropEffort {
			return fmt.Errorf("provider %q: effort and drop_effort are mutually exclusive", pr.Name)
		}
		switch pr.Subscription {
		case "", "codex", "claude", "xai", "minimax", "qwen", "kimi":
		default:
			return fmt.Errorf("provider %q: unknown subscription %q", pr.Name, pr.Subscription)
		}
		if pr.OAuth && pr.Subscription != "" {
			return fmt.Errorf("provider %q: oauth and subscription are mutually exclusive", pr.Name)
		}
		if len(pr.Accounts) > 0 {
			if pr.Subscription == "qwen" || pr.Subscription == "kimi" {
				return fmt.Errorf("provider %q: %s plan keys do not support OAuth account pools", pr.Name, pr.Subscription)
			}
			if !pr.OAuth && pr.Subscription == "" {
				return fmt.Errorf("provider %q: accounts require oauth or subscription credentials", pr.Name)
			}
			if len(pr.Accounts) < 2 {
				return fmt.Errorf("provider %q: accounts requires at least two names", pr.Name)
			}
			accountNames := make(map[string]bool, len(pr.Accounts))
			for _, account := range pr.Accounts {
				if !validPathName(account) {
					return fmt.Errorf("provider %q: invalid account name %q", pr.Name, account)
				}
				if accountNames[account] {
					return fmt.Errorf("provider %q: duplicate account name %q", pr.Name, account)
				}
				accountNames[account] = true
			}
		}
		if pr.OAuth {
			if pr.TokenURL == "" || pr.ClientID == "" {
				return fmt.Errorf("provider %q: oauth requires client_id and token_url", pr.Name)
			}
		} else if (pr.Subscription == "qwen" || pr.Subscription == "kimi") && pr.APIKeyEnv == "" && pr.APIKeyCmd == "" {
			return fmt.Errorf("provider %q: %s plan requires api_key_env or api_key_cmd", pr.Name, pr.Subscription)
		} else if pr.Subscription == "" && pr.APIKeyEnv == "" && pr.APIKeyCmd == "" {
			return fmt.Errorf("provider %q: api_key_env or api_key_cmd is required when oauth and subscription are unset", pr.Name)
		}
		if err := validateSubscriptionTransport(pr); err != nil {
			return err
		}
	}

	if len(p.Config.Toolsets) == 0 {
		return fmt.Errorf("no toolsets enabled; an agent with no tools cannot read its own database")
	}
	toolsetSeen := make(map[string]bool, len(p.Config.Toolsets))
	for _, ts := range p.Config.Toolsets {
		if !knownToolsets[ts] {
			return fmt.Errorf("unknown toolset %q (known: %s)", ts, knownToolsetNames())
		}
		if toolsetSeen[ts] {
			return fmt.Errorf("duplicate toolset %q", ts)
		}
		toolsetSeen[ts] = true
	}

	// The db toolset needs a database. Discovering this at 07:00, inside
	// a cron run with no human present, is exactly the silent failure mode
	// this package exists to prevent.
	if p.HasToolset("db") {
		if _, err := os.Stat(p.DBPath); err != nil {
			return fmt.Errorf("toolset \"database\" is enabled but %s is missing", p.DBPath)
		}
	}
	if p.HasToolset("skills") {
		if _, err := os.Stat(p.SkillsDir); err != nil {
			return fmt.Errorf("toolset \"skills\" is enabled but %s is missing", p.SkillsDir)
		}
	}

	if p.Config.Telegram.TokenEnv != "" {
		if !validEnvironmentName(p.Config.Telegram.TokenEnv) {
			return fmt.Errorf("telegram token_env %q is not a valid environment variable name", p.Config.Telegram.TokenEnv)
		}
		if len(p.Config.Telegram.AllowedUsers) == 0 {
			// Guest access is never enabled implicitly.
			return fmt.Errorf("telegram is configured but allowed_users is empty; refusing to run an open gateway")
		}
		if p.Config.Telegram.ChatID == 0 {
			// Direct messages use the user's own ID as the chat ID.
			p.Config.Telegram.ChatID = p.Config.Telegram.AllowedUsers[0]
		}
	}
	if p.Config.Web.ReaderKeyEnv != "" && !validEnvironmentName(p.Config.Web.ReaderKeyEnv) {
		return fmt.Errorf("web reader_key_env %q is not a valid environment variable name", p.Config.Web.ReaderKeyEnv)
	}

	if !validEffort(p.Config.Effort) {
		return fmt.Errorf("effort %q is not one of low, medium, high", p.Config.Effort)
	}
	return nil
}

// validEffort accepts the portable levels every provider Odin speaks to
// understands. A level only some of them accept would turn a fallback into a
// 400, which the chain treats as fatal rather than retryable.
func validEffort(effort string) bool {
	switch effort {
	case "", "low", "medium", "high":
		return true
	}
	return false
}

func validateSubscriptionTransport(pr ProviderConfig) error {
	want := ""
	wantMode := ""
	switch pr.Subscription {
	case "codex", "qwen", "kimi":
		want = "openai"
		wantMode = "chat_completions"
		if pr.Subscription == "codex" {
			wantMode = "responses"
		}
	case "xai":
		want = "openai"
		wantMode = "chat_completions"
	case "claude", "minimax":
		want = "anthropic"
		wantMode = "anthropic_messages"
	}
	if want != "" && pr.Kind != want {
		return fmt.Errorf("provider %q: subscription %q requires kind %q", pr.Name, pr.Subscription, want)
	}
	if pr.APIMode != "" && pr.APIMode != "auto" && wantMode != "" && pr.APIMode != wantMode {
		return fmt.Errorf("provider %q: subscription %q requires api_mode %q", pr.Name, pr.Subscription, wantMode)
	}
	return nil
}

// HasToolset reports whether a toolset is in the allowlist.
func (p *Profile) HasToolset(name string) bool {
	for _, ts := range p.Config.Toolsets {
		if ts == name {
			return true
		}
	}
	return false
}

// EnsureDirs creates the writable directories a profile needs. Auth is 0700
// because it holds refresh tokens.
func (p *Profile) EnsureDirs() error {
	for _, dir := range []string{p.NotesDir, p.AuthDir, p.StateDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	return nil
}

func profileFile(root, name string) (string, error) {
	if strings.TrimSpace(name) == "" || filepath.IsAbs(name) || strings.Contains(name, `\`) {
		return "", fmt.Errorf("invalid relative path %q", name)
	}
	clean := filepath.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid relative path %q", name)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve profile directory: %w", err)
	}
	path, err := filepath.EvalSymlinks(filepath.Join(root, clean))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(resolvedRoot, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("system file %q resolves outside the profile", name)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("system file %q is not a regular file", name)
	}
	return path, nil
}

// AuthPath is the credential file for a provider.
func (p *Profile) AuthPath(provider string) string {
	return filepath.Join(p.AuthDir, provider+".json")
}

// AccountAuthPath is the credential file for one named provider account.
func (p *Profile) AccountAuthPath(provider, account string) string {
	return filepath.Join(p.AuthDir, provider, account+".json")
}

func validPathName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		alphanumeric := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		if alphanumeric || i > 0 && (r == '-' || r == '_') {
			continue
		}
		return false
	}
	return true
}

func validEnvironmentName(name string) bool {
	for i, r := range name {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '_' || i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return name != ""
}

// List returns the profile names available under root, for error messages and
// `odin status`.
func List(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, "profiles"))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// availableHint names the profiles that do exist, so a typo is obvious rather
// than sending the operator to read the source.
func availableHint(root string) string {
	names, err := List(root)
	if err != nil || len(names) == 0 {
		return ""
	}
	return fmt.Sprintf(" (available: %s)", strings.Join(names, ", "))
}

func knownToolsetNames() string {
	names := make([]string, 0, len(knownToolsets))
	for n := range knownToolsets {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}
