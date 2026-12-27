package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/odin/model"
)

// syncCommands registers the command menu, but only when it differs from what
// the bot already advertises. getMyCommands returns the current set; if it
// already matches, no setMyCommands call is made.
func (t *Telegram) syncCommands(ctx context.Context) error {
	current, err := t.call(ctx, "getMyCommands", url.Values{})
	if err != nil {
		return err
	}
	var existing []botCommand
	if err := json.Unmarshal(current, &existing); err != nil {
		// A decode failure shouldn't block registration — fall through and set.
		existing = nil
	}
	if sameCommands(existing, botCommands) {
		t.log.Debug("command menu already current")
		return nil
	}

	encoded, err := json.Marshal(botCommands)
	if err != nil {
		return err
	}
	if _, err := t.call(ctx, "setMyCommands", url.Values{"commands": {string(encoded)}}); err != nil {
		return err
	}
	t.log.Info("registered telegram command menu", "commands", len(botCommands))
	return nil
}

// sameCommands compares two command sets by name and description, order
// included — Telegram returns them in the order they were set.
func sameCommands(a, b []botCommand) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Command != b[i].Command || a[i].Description != b[i].Description {
			return false
		}
	}
	return true
}

// clearedContext describes what a reset actually dropped.
//
// "Cleared." alone leaves the user guessing whether the agent had any recent
// context at all, which is the one thing they wanted to know by clearing it.
type clearedContext struct {
	// exchanges counts the user's own turns, not raw messages: tool calls and
	// tool results inflate the history without being anything he said.
	exchanges int
	// span is how long the dropped conversation ran.
	span time.Duration
	// busy says that a message sent before the reset is still being answered.
	busy bool
}

// detach ends the conversation of a chat, and reports what was dropped and which
// messages can be deleted. What was sent before and is not answered yet is still
// answered, in the old conversation: it may be something to log, and a reset must
// not lose it.
//
// Telegram only lets a bot delete messages from the
// last 48h, and only ones it has the ID for (since this process started), so
// this clears the recent visible chat rather than the entire history — the most
// a bot can do. Deletion is best effort: a message too old or already gone is
// skipped silently.
func (t *Telegram) detach(chatID int64) (cleared clearedContext, messages []int64) {
	t.mu.Lock()
	messages = t.deletable[chatID]
	sess := t.sessions[chatID]
	delete(t.deletable, chatID)
	delete(t.sessions, chatID)
	t.mu.Unlock()

	if sess != nil {
		cleared = sess.summarize(time.Now())
		cleared.busy = sess.busy()
		t.mu.Lock()
		t.detached[chatID] = append(slices.DeleteFunc(t.detached[chatID], func(old *session) bool { return !old.busy() }), sess)
		t.mu.Unlock()
		// A reset is not amnesia — and what he said in this context should
		// not be lost either. Archive it in the background before it goes.
		t.enqueue(sess, func() { t.archive(chatID, sess) })
	}
	return cleared, messages
}

func (s *session) summarize(now time.Time) clearedContext {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out clearedContext
	for _, m := range s.history {
		if m.Role == model.RoleUser {
			out.exchanges++
		}
	}
	if out.exchanges > 0 && !s.startedAt.IsZero() {
		out.span = now.Sub(s.startedAt)
	}
	return out
}

// contextResetReport says what was dropped and, more importantly, what was
// not. A reset is not amnesia — the persona, the skills, the notes and the
// database all survive it — and without that line the honest reading of
// "Cleared." is that the agent just forgot everything it knows.
func (t *Telegram) contextResetReport(cleared clearedContext) string {
	kept := t.keptSummary
	if kept == "" {
		kept = "persona and profile data"
	}

	if cleared.busy {
		return "Context cleared. What you sent before is still being worked on, and that answer will come.\nKept: " + kept + "."
	}
	if cleared.exchanges == 0 {
		// Worth naming the idle timeout here: finding the context already
		// empty is exactly when someone wonders whether the agent forgot on
		// its own, and it did.
		return "Context was already empty — nothing had been said since it last cleared" +
			" (chat memory also clears itself after " + humanDuration(t.sessionTTL) + " idle).\n" +
			"Kept: " + kept + "."
	}

	turns := "1 exchange"
	if cleared.exchanges > 1 {
		turns = fmt.Sprintf("%d exchanges", cleared.exchanges)
	}
	// A span only carries information once it is worth stating; "1 exchange
	// over under a minute" is noise dressed as detail.
	if cleared.span < time.Minute {
		return fmt.Sprintf("Context cleared — %s dropped.\nKept: %s.", turns, kept)
	}
	return fmt.Sprintf("Context cleared — %s over %s dropped.\nKept: %s.",
		turns, humanDuration(cleared.span), kept)
}

// humanDuration renders a span the way someone would say it out loud.
func humanDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	hours := int(d.Hours())
	minutes := int(d.Minutes()) % 60
	if minutes == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh %dm", hours, minutes)
}

func (t *Telegram) deleteMessage(ctx context.Context, chatID, msgID int64) {
	params := url.Values{
		"chat_id":    {fmt.Sprint(chatID)},
		"message_id": {fmt.Sprint(msgID)},
	}
	if _, err := t.call(ctx, "deleteMessage", params); err != nil {
		// Expected for anything older than 48h or already deleted.
		t.log.Debug("delete message skipped", "chat_id", chatID, "message_id", msgID, "error", err)
	}
}

// track records a message ID as deletable by a future /new, bounding the list.
func (t *Telegram) track(chatID, msgID int64) {
	if msgID == 0 {
		return
	}
	t.mu.Lock()
	ids := append(t.deletable[chatID], msgID)
	if len(ids) > maxTrackedMessages {
		ids = ids[len(ids)-maxTrackedMessages:]
	}
	t.deletable[chatID] = ids
	t.mu.Unlock()
}

// trackSent records the ID of a message the bot just sent, from the
// sendMessage response, so /new can delete it too.
func (t *Telegram) trackSent(chatID int64, result json.RawMessage) {
	var m struct {
		MessageID int64 `json:"message_id"`
	}
	if err := json.Unmarshal(result, &m); err == nil {
		t.track(chatID, m.MessageID)
	}
}

// maxListedModels bounds how much of one provider's catalog /model list
// prints. A full catalog can run past a hundred entries and turn a chat
// command into several screens; any model can still be selected by name
// whether or not it was listed.
const maxListedModels = 30

// handleModel implements /model. Bare shows the active target, "list" prints
// the live catalogs, "reset" restores config.toml, and anything else is a
// switch target.
//
// Deliberately message-driven rather than an inline keyboard: this gateway
// polls for messages only, and adding callback queries would widen the
// transport surface for a command that reads fine as text.
func (t *Telegram) handleModel(ctx context.Context, args string) string {
	if t.switcher == nil {
		return t.modelReport()
	}
	// A leading sub-command decides the scope; everything after it is the
	// target, so "once" and "verify" compose with any accepted target form.
	verb, rest, _ := strings.Cut(args, " ")
	rest = strings.TrimSpace(rest)
	scope := model.SwitchPersistent

	switch strings.ToLower(verb) {
	case "":
		return t.modelReport()
	case "list", "ls":
		options, err := t.switcher.Options(ctx)
		if err != nil {
			return "Could not list models: " + err.Error()
		}
		return t.modelOptions(options)
	case "reset", "default":
		target, err := t.switcher.Reset()
		if err != nil {
			return "Restored " + code(target) + ", but: " + err.Error()
		}
		return "Restored the configured chain.\n**Model:** " + code(target)
	case "verify", "check":
		return t.modelVerify(ctx, rest, scope)
	case "once":
		if rest == "" {
			return "`/model once NAME` needs a target."
		}
		args, scope = rest, model.SwitchOnce
		if strings.EqualFold(strings.Fields(rest)[0], "verify") {
			_, target, _ := strings.Cut(rest, " ")
			return t.modelVerify(ctx, strings.TrimSpace(target), scope)
		}
	}

	change, err := t.switcher.Switch(ctx, args, scope)
	if err != nil {
		return "Cannot switch: " + err.Error()
	}
	t.log.Info("model switched",
		"target", change.Target, "previous", change.Previous, "resolved_via", change.ResolvedVia)

	var b strings.Builder
	b.WriteString("**Model:** " + code(change.Target))
	if change.ResolvedVia != "" && change.ResolvedVia != "catalog" {
		b.WriteString("  (" + change.ResolvedVia + ")")
	}
	if change.Previous != "" && change.Previous != change.Target {
		b.WriteString("\nWas: " + code(change.Previous))
	}
	if change.ProviderChanged {
		b.WriteString("\nProvider changed — the rest of the chain stays as fallback.")
	}
	if change.Transient {
		b.WriteString("\nThis process only — a restart returns to the stored choice.")
	}
	if change.Warning != "" {
		b.WriteString("\n⚠️ " + change.Warning)
	}
	b.WriteString("\n\nThis applies to chat only; scheduled jobs keep the configured model.")
	return b.String()
}

// modelVerify reports a live protocol check. Naming a target switches to it
// only once it passes, so a model that cannot hold up the tool exchange never
// becomes the one answering.
func (t *Telegram) modelVerify(ctx context.Context, target string, scope model.SwitchScope) string {
	result, err := t.switcher.Verify(ctx, target, scope)
	if err != nil {
		if result.Target != "" {
			return "❌ " + code(result.Target) + " failed verification: " + err.Error()
		}
		return "Cannot verify: " + err.Error()
	}

	var b strings.Builder
	b.WriteString("✅ " + code(result.Target) + "\n")
	if result.CatalogChecked {
		b.WriteString("· catalog ok\n")
	} else {
		b.WriteString("· catalog not offered by this endpoint\n")
	}
	b.WriteString("· tool call ok\n· continuation ok")
	if result.Switched {
		b.WriteString("\n\nSwitched.")
		if scope == model.SwitchOnce {
			b.WriteString(" This process only.")
		}
	}
	return b.String()
}

// modelReport describes what runs now and what it falls back to.
func (t *Telegram) modelReport() string {
	if t.switcher == nil {
		return t.staticModelReport()
	}
	selection := t.switcher.Current()
	target := selection.Target
	if target == "" {
		return "No model configured."
	}

	var b strings.Builder
	b.WriteString("**Model:** " + code(target))
	switch {
	case selection.Overridden && selection.Transient:
		b.WriteString("  (override, this process only)")
	case selection.Overridden:
		b.WriteString("  (override)")
	}

	// The active provider is promoted to primary on a switch, so the fallback
	// order is the rest of the configured chain in its committed order.
	activeProvider, _, _ := strings.Cut(target, "/")
	configured := t.switcher.Configured()
	fallback := make([]string, 0, len(configured))
	for _, entry := range configured {
		if name, _, _ := strings.Cut(entry, "/"); name == activeProvider {
			continue
		}
		fallback = append(fallback, entry)
	}
	if len(fallback) > 0 {
		b.WriteString("\n**Fallback:** " + strings.Join(fallback, " → "))
		b.WriteString("\n(restarts from the primary each turn; falls back on error)")
	} else {
		b.WriteString("\n(no fallback)")
	}
	if selection.Overridden && len(configured) > 0 {
		b.WriteString("\n**config.toml:** " + code(configured[0]))
	}
	b.WriteString("\n\n`/model NAME` switch · `/model list` catalog · `/model reset` restore" +
		"\n`/model once NAME` this process only · `/model verify [NAME]` live check")
	return b.String()
}

// staticModelReport is the read-only view used when no switcher is wired.
func (t *Telegram) staticModelReport() string {
	if len(t.modelChain) == 0 {
		return "No model configured."
	}
	if len(t.modelChain) == 1 {
		return "Model: " + t.modelChain[0] + "\n(no fallback)"
	}
	return "Model: " + t.modelChain[0] +
		"\nFallback: " + strings.Join(t.modelChain[1:], " → ") +
		"\n(restarts from the primary each turn; falls back on error)"
}

// modelOptions renders the per-provider catalogs, marking the active model.
func (t *Telegram) modelOptions(options []model.ProviderModels) string {
	if len(options) == 0 {
		return "No providers configured."
	}
	target := t.switcher.Current().Target

	var b strings.Builder
	for i, option := range options {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString("**" + option.Provider + "**\n")
		if option.Err != "" {
			// Still switchable at its configured model, so say so rather than
			// leaving the provider looking unusable.
			b.WriteString("· " + code(option.Provider+"/"+option.Configured) + " (configured)\n")
			b.WriteString("_" + option.Err + "_\n")
			continue
		}
		listed := option.Models
		if len(listed) > maxListedModels {
			listed = listed[:maxListedModels]
		}
		for _, id := range listed {
			line := "· " + code(id)
			if option.Provider+"/"+id == target {
				line += " ← active"
			} else if id == option.Configured {
				line += " (configured)"
			}
			b.WriteString(line + "\n")
		}
		if rest := len(option.Models) - len(listed); rest > 0 {
			b.WriteString(fmt.Sprintf("_…%d more; `odin models` lists them all_\n", rest))
		}
	}
	b.WriteString("\n`/model NAME` to switch — any catalog model works, listed or not.")
	return b.String()
}

// code wraps a value in backticks so Telegram renders it monospace and
// tap-to-copy, which is how a model id gets reused in the next command.
func code(s string) string {
	if s == "" {
		return "(none)"
	}
	return "`" + s + "`"
}

func (t *Telegram) session(chatID int64) *session {
	t.mu.Lock()
	defer t.mu.Unlock()

	sess, ok := t.sessions[chatID]
	if ok && sess.idleSince(time.Now()) < t.sessionTTL {
		return sess
	}
	if ok {
		// Expired sessions are dropped to bound memory and cost — after the
		// archival turn has had its chance to write down what mattered.
		t.log.Info("session expired, starting fresh", "chat_id", chatID)
		old := sess
		t.enqueue(old, func() { t.archive(chatID, old) })
	}
	sess = &session{lastSeen: time.Now(), startedAt: time.Now()}
	t.sessions[chatID] = sess
	return sess
}
