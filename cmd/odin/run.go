package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/arcbjorn/odin/agent"
	"github.com/arcbjorn/odin/gateway"
	"github.com/arcbjorn/odin/jobs"
	"github.com/arcbjorn/odin/model"
	"github.com/arcbjorn/odin/profile"
	"github.com/arcbjorn/odin/sched"
	"github.com/arcbjorn/odin/transcript"
)

// cmdInit scaffolds a new profile that loads and runs immediately.
func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	common := bindCommon(fs)
	timezone := fs.String("timezone", "", "IANA timezone, e.g. Europe/Lisbon (required)")
	schema := fs.String("db-schema", "", "optional schema.sql to apply to the new database")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// resolve() reports available profiles when --profile is missing, which is
	// unhelpful here: init is how the first one gets created.
	if common.profile == "" {
		return errors.New("--profile is required")
	}
	if common.root == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		common.root = wd
	}
	if *timezone == "" {
		// Asked for, never guessed. This value defines "today" for the whole
		// agent, and a wrong zone misfiles every late-night session.
		return errors.New("--timezone is required (e.g. --timezone Europe/Lisbon)")
	}

	dir, err := profile.Scaffold(profile.ScaffoldOptions{
		Root:       common.root,
		Name:       common.profile,
		Timezone:   *timezone,
		SchemaPath: *schema,
	})
	if err != nil {
		return err
	}

	fmt.Printf("Created profile %q at %s\n\n", common.profile, dir)
	fmt.Printf("Next:\n")
	fmt.Printf("  1. Edit %s/SOUL.md — the persona is the agent.\n", dir)
	fmt.Printf("  2. Configure the provider credential named in config.toml.\n")
	fmt.Printf("  3. odin status --root %s --profile %s\n", common.root, common.profile)
	return nil
}

// cmdRun starts the scheduler and the gateway together.
func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	common := bindCommon(fs)
	// Below the 30 seconds that Kubernetes and others give a container to stop.
	grace := fs.Duration("grace", 20*time.Second, "how long answers and jobs may go on after a request to stop")
	if err := fs.Parse(args); err != nil {
		return err
	}

	rt, log, err := common.load()
	if err != nil {
		return err
	}
	defer rt.Close()

	// SIGTERM is how systemd or a container runtime asks to stop. What is being worked
	// on gets the grace, and what is not done by then is taken up at the next start.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	tg, err := buildGateway(rt, log, *grace)
	if err != nil {
		return err
	}
	scheduler, err := buildScheduler(rt, tg, log, *grace)
	if err != nil {
		return err
	}

	log.Info("odin starting",
		"profile", rt.Profile.Name,
		"tools", rt.Tools.Names(),
		"provider", rt.Provider.Name())

	var wg sync.WaitGroup
	if scheduler != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := scheduler.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				log.Error("scheduler stopped", "error", err)
			}
		}()
	}
	if tg != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := tg.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				log.Error("gateway stopped", "error", err)
			}
		}()
	}
	if scheduler == nil && tg == nil {
		return errors.New("nothing to run: configure jobs or a telegram gateway")
	}

	wg.Wait()
	log.Info("odin stopped")
	return nil
}

// cmdOnce runs a single job immediately. This is how a scheduled prompt gets
// tested without waiting for its window, and how a missed run is replayed.
func cmdOnce(args []string) error {
	fs := flag.NewFlagSet("once", flag.ExitOnError)
	common := bindCommon(fs)
	jobName := fs.String("job", "", "job name")
	dryRun := fs.Bool("dry-run", false, "print the result instead of sending it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *jobName == "" {
		return errors.New("--job is required")
	}

	rt, log, err := common.load()
	if err != nil {
		return err
	}
	defer rt.Close()

	defs, err := jobs.Load(rt.Profile.Dir)
	if err != nil {
		return err
	}
	job, ok := defs.Find(*jobName)
	if !ok {
		return fmt.Errorf("no job %q (have: %s)", *jobName, strings.Join(defs.Names(), ", "))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	text, err := runJob(ctx, rt, job)
	if err != nil {
		return err
	}

	if *dryRun {
		if agent.IsNoReply(text) {
			fmt.Println("(NO_REPLY — nothing would be sent)")
			return nil
		}
		fmt.Println(text)
		return nil
	}
	if agent.IsNoReply(text) {
		log.Info("job produced no message", "job", job.Name)
		return nil
	}

	tg, err := buildGateway(rt, log, 0)
	if err != nil {
		return err
	}
	if tg == nil {
		fmt.Println(text)
		return nil
	}
	return tg.NotifyFrom(ctx, rt.Profile.Config.Telegram.ChatID, transcript.JobSource(job.Name), text)
}

// cmdAsk runs one turn from the command line — the fastest way to check a
// profile end to end without Telegram.
func cmdAsk(args []string) error {
	fs := flag.NewFlagSet("ask", flag.ExitOnError)
	common := bindCommon(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}

	question := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if question == "" {
		return errors.New("a question is required")
	}

	rt, _, err := common.load()
	if err != nil {
		return err
	}
	defer rt.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Chat, not Loop: `ask` is an interactive turn, so it honours an active
	// /model override — and is the quickest way to check one from the CLI.
	res, err := rt.Chat.Run(ctx, []model.Message{{Role: model.RoleUser, Content: question}})
	if res != nil && res.Text != "" {
		fmt.Println(res.Text)
	}
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "\n[%s/%s · %d turns · %d tools · %d in / %d out / %d cached]\n",
		res.Provider, res.Model, res.Turns, res.ToolCalls,
		res.Usage.Input, res.Usage.Output, res.Usage.Cached)
	if limits := model.FormatRateLimitCompact(res.RateLimit); limits != "" {
		fmt.Fprintf(os.Stderr, "[limits: %s]\n", limits)
	}
	return nil
}

// buildGateway returns nil when the profile has no telegram config.
func buildGateway(rt *profile.Runtime, log *slog.Logger, grace time.Duration) (*gateway.Telegram, error) {
	cfg := rt.Profile.Config.Telegram
	if cfg.TokenEnv == "" {
		return nil, nil
	}
	token := os.Getenv(cfg.TokenEnv)
	if token == "" {
		return nil, fmt.Errorf("%s is not set in the environment", cfg.TokenEnv)
	}
	chain := make([]string, 0, len(rt.Profile.Config.Providers))
	for _, pc := range rt.Profile.Config.Providers {
		chain = append(chain, pc.Name+"/"+pc.Model)
	}
	transcriber, err := profile.BuildTranscriber(rt.Profile)
	if err != nil {
		return nil, err
	}
	var tr gateway.Transcriber
	if transcriber != nil {
		tr = transcriber
	}
	return gateway.NewTelegram(gateway.TelegramConfig{
		Token:        token,
		AllowedUsers: cfg.AllowedUsers,
		Transcript:   rt.Transcript,
		Transcriber:  tr,
		Location:     rt.Location,
		// Chat, not Loop: interactive turns go through the router so /model
		// can redirect them. Scheduled jobs keep using rt.Loop.
		Agent:       loopAgent{rt.Chat},
		Logger:      log,
		ModelChain:  chain,
		Switcher:    rt.Switcher,
		OutboxPath:  filepath.Join(rt.Profile.StateDir, "outbox.json"),
		KeptSummary: keptAcrossReset(rt.Profile),
		Grace:       grace,
	})
}

// keptAcrossReset names what a /new does not touch, from the toolsets that are
// actually enabled. Built here rather than in the gateway because only the
// profile knows: claiming a database survives the reset when the db toolset is
// off would be a confident lie in the one message meant to remove doubt.
func keptAcrossReset(p *profile.Profile) string {
	kept := []string{"persona"}
	for _, toolset := range []struct{ name, label string }{
		{"skills", "skills"},
		{"file", "notes"},
		{"db", "database"},
	} {
		if p.HasToolset(toolset.name) {
			kept = append(kept, toolset.label)
		}
	}
	return strings.Join(kept, ", ")
}

// loopAgent adapts agent.Loop to the gateway's Agent interface.
type loopAgent struct{ loop *agent.Loop }

func (a loopAgent) Run(ctx context.Context, history []model.Message) (string, []model.Message, error) {
	res, err := a.loop.Run(ctx, history)
	if res == nil {
		return "", history, err
	}
	// Return res.Text even on error: a guardrail stop carries the blocker
	// message the user needs to see.
	return res.Text, res.Messages, err
}

// buildScheduler returns nil when the profile declares no jobs.
func buildScheduler(rt *profile.Runtime, tg *gateway.Telegram, log *slog.Logger, grace time.Duration) (*sched.Scheduler, error) {
	defs, err := jobs.Load(rt.Profile.Dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if len(defs.Jobs) == 0 {
		return nil, nil
	}
	chatID := rt.Profile.Config.Telegram.ChatID

	return sched.New(sched.Config{
		Jobs:      defs.Jobs,
		Location:  rt.Location,
		Logger:    log,
		StatePath: filepath.Join(rt.Profile.StateDir, "scheduler.json"),
		Grace:     grace,
		Missed: func(ctx context.Context, runs []sched.Missed) {
			if tg == nil {
				return
			}
			if err := tg.NotifyFrom(ctx, chatID, transcript.JobSource("missed"), missedRuns(runs)); err != nil {
				log.Warn("cannot say that runs were missed", "error", err)
			}
		},
		Runner: func(ctx context.Context, job sched.Job) error {
			var send func(context.Context, string) error
			if tg != nil {
				send = func(ctx context.Context, text string) error {
					return tg.NotifyFrom(ctx, chatID, transcript.JobSource(job.Name), text)
				}
			}
			return deliver(ctx, log, job.Name, func(ctx context.Context) (string, error) { return runJob(ctx, rt, job) }, send)
		},
	})
}

// deliver runs a job and sends what came of it. Without a gateway, send is nil.
func deliver(ctx context.Context, log *slog.Logger, name string, run func(context.Context) (string, error), send func(context.Context, string) error) error {
	text, err := run(ctx)
	if err != nil {
		// Without this only the log knows, and a brief that never comes looks like a quiet
		// day. Not while the program stops: then nothing has failed.
		if send != nil && ctx.Err() == nil {
			if sent := send(ctx, jobFailure(name, err)); sent != nil {
				log.Warn("cannot say that a job failed", "job", name, "error", sent)
			}
		}
		return err
	}
	if agent.IsNoReply(text) {
		// A job that decided there was nothing to say is a success, not
		// a failure. It says so with NO_REPLY: a
		// fixed token is what a model reliably produces when asked for
		// silence, where "output nothing" invites narration.
		log.Info("job produced no message", "job", name)
		return nil
	}
	if send == nil {
		log.Info("job output (no gateway)", "job", name, "text", text)
		return nil
	}
	if err := send(ctx, text); err != nil {
		return fmt.Errorf("%w: %w", sched.ErrDelivery, err)
	}
	return nil
}

// runJob executes one job's prompt as a single agent turn.
func runJob(ctx context.Context, rt *profile.Runtime, job sched.Job) (string, error) {
	// Jobs get their own timeout: a hung provider must not hold the slot
	// until the next day's run. A few turns that think for minutes each fit in.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()

	prompt, err := buildJobPrompt(rt, job)
	if err != nil {
		return "", err
	}

	res, err := rt.Loop.WithMaxTurns(job.MaxTurns).Run(ctx, []model.Message{{Role: model.RoleUser, Content: prompt}})
	if err != nil {
		if res != nil && res.Text != "" {
			return res.Text, err
		}
		return "", err
	}
	if res.CutOff {
		// Out of the blue, nobody would know what was cut off.
		return job.Name + ": " + res.Text, nil
	}
	if strings.TrimSpace(res.Text) == "" {
		return "", errors.New("the model gave no answer")
	}
	return res.Text, nil
}

// missedRuns is what a chat is told about jobs that did not run. In their place there is silence, which
// is also what a job with nothing to say sends.
func missedRuns(runs []sched.Missed) string {
	var b strings.Builder
	b.WriteString("I was not running, so these did not come:")
	for _, run := range runs {
		fmt.Fprintf(&b, "\n- %s, %s", run.Job, run.Due.Format("Mon 2 Jan 15:04"))
		if run.Interrupted {
			b.WriteString(" (it had begun)")
		}
	}
	return b.String()
}

// jobFailure is what a chat is told about a job that did not get through. The whole error is in the log.
func jobFailure(name string, err error) string {
	reason := []rune(strings.Join(strings.Fields(err.Error()), " "))
	if len(reason) > 300 {
		reason = append(reason[:300], '…')
	}
	return fmt.Sprintf("%s failed: %s", name, string(reason))
}

// buildJobPrompt resolves declared skill dependencies before the model call.
// This makes jobs deterministic and avoids spending a turn hoping the model
// notices an advisory skill name in the catalog.
func buildJobPrompt(rt *profile.Runtime, job sched.Job) (string, error) {
	if job.Again {
		job.Prompt += "\n\n[system: an earlier run of this job was interrupted by a restart. Some of it may be done already, so look before you write anything.]"
	}
	if len(job.Skills) == 0 {
		return job.Prompt, nil
	}
	if rt.Skills == nil {
		return "", fmt.Errorf("job %q declares skills but the skills toolset is disabled", job.Name)
	}

	var b strings.Builder
	b.WriteString("The following skill documents are required for this job. Follow their procedures.\n")
	for _, name := range job.Skills {
		body, err := rt.Skills.Read(name)
		if err != nil {
			return "", fmt.Errorf("job %q: load skill %q: %w", job.Name, name, err)
		}
		fmt.Fprintf(&b, "\n## Required skill: %s\n\n%s\n", name, strings.TrimSpace(body))
	}
	b.WriteString("\n## Job\n\n")
	b.WriteString(job.Prompt)
	return b.String(), nil
}
