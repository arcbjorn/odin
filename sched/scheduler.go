package sched

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Job is one scheduled task.
//
// There is no cronjob tool and no jobs.json written by the model: jobs are
// declared in config and their prompts live in files. That removes the whole
// class of failure where a job's stored provider snapshot drifts from the
// global config and the job hard-skips with a spend-guard error — the morning
// brief died that way and stayed dead until someone noticed the silence.
type Job struct {
	Name     string
	Schedule *Schedule

	// Prompt is the instruction sent to the agent when the job fires.
	Prompt string

	// Skills lists documents loaded into this job's isolated prompt before it
	// runs. Interactive turns still load skills on demand with read_skill.
	Skills []string

	// Enabled allows a job to be switched off without deleting its history.
	Enabled bool

	// MaxTurns overrides the profile's turn budget for this job. Zero keeps
	// the profile default. A scout that searches, fetches, and upserts needs
	// more turns than a chat reply, and raising the profile-wide limit would
	// hand that budget to every interactive turn as well.
	MaxTurns int

	// Again says that an earlier run for the same time was interrupted, so a part of
	// it may be done. Set by the scheduler.
	Again bool
}

// Runner executes a job. Returning an error marks the run failed; the
// scheduler records it and continues rather than exiting.
type Runner func(ctx context.Context, job Job) error

// ErrDelivery is in the error of a Runner whose job is done and could not be delivered. That may be because
// the process stops, and still the job must not run again.
var ErrDelivery = errors.New("done, but not delivered")

// Missed is a run that did not happen, or did not come to its end.
type Missed struct {
	Job string
	Due time.Time
	// Interrupted says that it had begun.
	Interrupted bool
}

const (
	// maxLate is how late a run may still begin. Firing a time-sensitive job hours
	// after its window is worse than skipping it: the content is stale and it reads as
	// the system being confused.
	maxLate = time.Hour

	// maxAttempts bounds the runs for one time. A job that ends the process, by using
	// all of its memory say, would otherwise do that at every start.
	maxAttempts = 2

	// afterGrace is what jobs get to return once their context has ended.
	afterGrace = 5 * time.Second
)

// Scheduler fires jobs on local wall-clock time.
type Scheduler struct {
	jobs   []Job
	loc    *time.Location
	run    Runner
	missed func(context.Context, []Missed)
	log    *slog.Logger
	state  *stateStore
	grace  time.Duration

	// work is the context of the jobs. It outlives the one of Run by the grace, so
	// that a job which is nearly done when the process has to stop gets there.
	work    context.Context
	endWork context.CancelFunc
	runs    sync.WaitGroup

	// now is swappable so tests can drive time deterministically.
	now func() time.Time

	// jitter spreads simultaneous jobs. Zero in tests.
	jitter time.Duration

	mu      sync.Mutex
	nextRun map[string]time.Time
	running map[string]bool
	// skipped is the last time that was skipped because the run before it goes on.
	skipped map[string]time.Time
}

// Config configures a Scheduler.
type Config struct {
	Jobs []Job

	// Location must come from the database's settings table, not from the host
	// clock or config.toml. It is fixed for this process; restart Odin after a
	// travel-related timezone change so every job moves with it.
	Location *time.Location

	Runner Runner
	Logger *slog.Logger

	// Missed is told about runs that did not happen, because the process was not
	// running at the time or was stopped in the middle. Optional.
	Missed func(context.Context, []Missed)

	// Grace is how long Run waits for jobs when it is asked to stop. What is not done
	// by then is interrupted, and run again at the next start.
	Grace time.Duration

	// StatePath persists last-run times so a restart does not re-fire a job
	// that already ran, and so a missed run is visible.
	StatePath string

	// Jitter delays each fire by up to this much, so several jobs sharing a
	// minute do not hit the provider at once. Defaults to 10s.
	Jitter time.Duration

	now func() time.Time
}

// New builds a Scheduler.
func New(cfg Config) (*Scheduler, error) {
	if cfg.Location == nil {
		// Defaulting to UTC would silently misfile every late-night session.
		return nil, errors.New("scheduler requires a location from the database")
	}
	if cfg.Runner == nil {
		return nil, errors.New("scheduler requires a runner")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	jitter := cfg.Jitter
	if jitter == 0 {
		jitter = 10 * time.Second
	}

	seen := map[string]bool{}
	for _, j := range cfg.Jobs {
		if j.Name == "" {
			return nil, errors.New("job name is required")
		}
		if seen[j.Name] {
			return nil, fmt.Errorf("duplicate job name %q", j.Name)
		}
		seen[j.Name] = true
		if j.Schedule == nil {
			return nil, fmt.Errorf("job %q has no schedule", j.Name)
		}
		if j.Prompt == "" {
			return nil, fmt.Errorf("job %q has no prompt", j.Name)
		}
	}

	s := &Scheduler{
		jobs:    cfg.Jobs,
		loc:     cfg.Location,
		run:     cfg.Runner,
		missed:  cfg.Missed,
		grace:   cfg.Grace,
		log:     cfg.Logger,
		now:     cfg.now,
		jitter:  jitter,
		nextRun: make(map[string]time.Time),
		running: make(map[string]bool),
		skipped: make(map[string]time.Time),
	}

	s.work, s.endWork = context.WithCancel(context.Background())

	store, err := newStateStore(cfg.StatePath)
	if err != nil {
		return nil, err
	}
	s.state = store
	s.state.setTimezone(s.loc.String())

	now := s.now().In(s.loc)
	for _, j := range s.jobs {
		if !j.Enabled {
			continue
		}
		next, err := j.Schedule.Next(now)
		if err != nil {
			return nil, fmt.Errorf("job %q: %w", j.Name, err)
		}
		s.nextRun[j.Name] = next
	}
	return s, nil
}

// Run fires jobs until ctx is cancelled.
//
// Ticks every 30s rather than sleeping until the next due time, so a laptop
// suspend or a clock jump is noticed within half a minute instead of leaving
// the agent asleep on a stale timer.
func (s *Scheduler) Run(ctx context.Context) error {
	s.log.Info("scheduler started",
		"jobs", len(s.jobs), "timezone", s.loc.String(), "next", s.NextRuns())

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	s.catchUp(ctx)
	s.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			s.drain()
			s.log.Info("scheduler stopped")
			return ctx.Err()
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

// drain waits for the jobs that run, and interrupts them when the grace is over.
func (s *Scheduler) drain() {
	defer s.endWork()
	done := make(chan struct{})
	go func() { s.runs.Wait(); close(done) }()
	select {
	case <-done:
		return
	case <-time.After(s.grace):
	}
	s.log.Warn("stopping while a job runs; the next start takes it up")
	s.endWork()
	select {
	case <-done:
	case <-time.After(afterGrace):
	}
}

// catchUp looks for runs that should have been while the process was away, and for one that was
// interrupted. What was due less than maxLate ago runs now. The rest is reported, because otherwise a
// job that did not run looks like one that had nothing to say.
//
// It is not a part of New: `odin status` builds a scheduler beside the one that runs.
func (s *Scheduler) catchUp(ctx context.Context) {
	now := s.now().In(s.loc)
	var missed []Missed
	for _, job := range s.jobs {
		last, known := s.state.last(job.Name)
		if !known && !job.Enabled {
			continue
		}
		schedule := job.Schedule.String()
		if !job.Enabled {
			schedule = ""
		}
		if last.Schedule != schedule {
			// The job or its schedule is new, or it was off. Nothing was promised for the time before,
			// except for a run that had begun.
			if last.Running {
				missed = append(missed, Missed{Job: job.Name, Due: last.Due.In(s.loc), Interrupted: true})
			}
			last.Schedule, last.Due, last.Running, last.Attempts = schedule, now, false, 0
			last.Timezone = s.loc.String()
			s.state.record(job.Name, last)
			continue
		}
		if !job.Enabled {
			continue
		}

		// The latest time that is not too late counts, whatever happened before it.
		var due time.Time
		for next, err := job.Schedule.Next(now.Add(-maxLate)); err == nil && !next.After(now); next, err = job.Schedule.Next(next) {
			if next.After(last.Due) {
				due = next
			}
		}
		if due.IsZero() && last.Running && now.Sub(last.Due) <= maxLate && last.Attempts < maxAttempts {
			due = last.Due.In(s.loc)
		}
		if !due.IsZero() {
			s.log.Info("catching up on a run", "job", job.Name, "due", due.Format(time.RFC3339))
			s.mu.Lock()
			s.nextRun[job.Name] = due
			s.mu.Unlock()
			continue
		}

		run := Missed{Job: job.Name, Due: last.Due.In(s.loc), Interrupted: last.Running}
		reason := "interrupted: the process was stopped"
		if !last.Running {
			next, err := job.Schedule.Next(last.Due.In(s.loc))
			if err != nil || next.After(now) {
				continue
			}
			run.Due, reason = next, "not run: the process was not running"
		}
		missed = append(missed, run)
		// Due is now, not the time that was missed: everything up to here has been reported.
		s.state.record(job.Name, runRecord{At: last.At, Timezone: s.loc.String(), Due: now, Schedule: schedule, Error: reason, Skipped: !last.Running})
	}
	s.report(ctx, missed)
}

func (s *Scheduler) report(ctx context.Context, missed []Missed) {
	if len(missed) == 0 {
		return
	}
	for _, run := range missed {
		s.log.Warn("a run was missed", "job", run.Job, "due", run.Due.Format(time.RFC3339), "interrupted", run.Interrupted)
	}
	if s.missed != nil {
		s.missed(ctx, missed)
	}
}

func (s *Scheduler) tick(ctx context.Context) {
	now := s.now().In(s.loc)

	for _, job := range s.jobs {
		if !job.Enabled {
			continue
		}

		s.mu.Lock()
		due, ok := s.nextRun[job.Name]
		s.mu.Unlock()
		if !ok || now.Before(due) {
			continue
		}

		// Schedule the following run before executing, so a slow or panicking
		// run cannot wedge the job permanently.
		next, err := job.Schedule.Next(now)
		if err != nil {
			s.log.Error("cannot compute next run", "job", job.Name, "error", err)
			continue
		}
		s.mu.Lock()
		s.nextRun[job.Name] = next
		s.mu.Unlock()

		// More than that late means that the process, or the machine, stood still.
		if late := now.Sub(due); late > maxLate {
			s.state.record(job.Name, runRecord{
				At: now, Timezone: s.loc.String(), Due: due, Schedule: job.Schedule.String(), Skipped: true,
				Error: fmt.Sprintf("skipped: %s late", late.Round(time.Minute)),
			})
			s.report(ctx, []Missed{{Job: job.Name, Due: due}})
			continue
		}

		s.mu.Lock()
		if s.running[job.Name] {
			s.skipped[job.Name] = due
			s.mu.Unlock()
			// Not recorded: that would replace the record of the run that goes on, which is
			// what the next start knows it by if it is interrupted.
			s.log.Warn("skipping overlapping run", "job", job.Name,
				"due", due.Format(time.RFC3339))
			continue
		}
		s.running[job.Name] = true
		s.mu.Unlock()

		s.runs.Add(1)
		go func() {
			defer s.runs.Done()
			s.execute(ctx, job, due)
		}()
	}
}

// execute runs one job. stop ends the wait before it, and work the job itself.
func (s *Scheduler) execute(stop context.Context, job Job, due time.Time) {
	defer func() {
		s.mu.Lock()
		delete(s.running, job.Name)
		s.mu.Unlock()
	}()

	if s.jitter > 0 {
		select {
		case <-time.After(jitterFor(job.Name, s.jitter)):
		case <-stop.Done():
			return // not recorded, so the next start catches up on it
		}
	}

	start := s.now().In(s.loc)
	rec := runRecord{At: start, Timezone: s.loc.String(), Due: due, Schedule: job.Schedule.String(), Running: true, Attempts: 1}
	if last, ok := s.state.last(job.Name); ok && last.Running && last.Due.Equal(due) {
		rec.Attempts, job.Again = last.Attempts+1, true
	}
	// Before it begins: when the process is killed, this is all that is left of the run.
	s.state.record(job.Name, rec)
	s.log.Info("job started", "job", job.Name, "due", due.Format(time.RFC3339), "attempt", rec.Attempts)

	err := s.safeRun(s.work, job)
	rec.Duration = s.now().Sub(start)
	// One that ended because the process stops has not failed. It stays open for the next start.
	rec.Running = err != nil && s.work.Err() != nil && !errors.Is(err, ErrDelivery)
	s.mu.Lock()
	if skipped := s.skipped[job.Name]; skipped.After(rec.Due) {
		rec.Due = skipped
	}
	s.mu.Unlock()
	if err != nil {
		rec.Error = err.Error()
		// Failed runs are logged and persisted for status reporting.
		s.log.Error("job failed", "job", job.Name, "error", err,
			"duration", rec.Duration.Round(time.Second))
	} else {
		s.log.Info("job finished", "job", job.Name,
			"duration", rec.Duration.Round(time.Second))
	}
	s.state.record(job.Name, rec)
}

// safeRun converts a panic in a job into an error, so one bad run cannot take
// down a process that is meant to stay up for months.
func (s *Scheduler) safeRun(ctx context.Context, job Job) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return s.run(ctx, job)
}

// NextRuns reports the next fire time per job, for `odin status`.
func (s *Scheduler) NextRuns() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]string, len(s.nextRun))
	for name, t := range s.nextRun {
		out[name] = t.Format("2006-01-02 15:04 MST")
	}
	return out
}

// Health reports each job's last outcome.
func (s *Scheduler) Health() []JobHealth {
	s.mu.Lock()
	next := make(map[string]time.Time, len(s.nextRun))
	for k, v := range s.nextRun {
		next[k] = v
	}
	s.mu.Unlock()

	out := make([]JobHealth, 0, len(s.jobs))
	for _, job := range s.jobs {
		h := JobHealth{Name: job.Name, Enabled: job.Enabled, Schedule: job.Schedule.String()}
		if t, ok := next[job.Name]; ok {
			h.NextRun = t
		}
		if rec, ok := s.state.last(job.Name); ok {
			h.LastRun = rec.At
			h.LastError = rec.Error
			h.LastSkipped = rec.Skipped
			h.Running = rec.Running
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// JobHealth is one job's status.
type JobHealth struct {
	Name        string
	Enabled     bool
	Schedule    string
	NextRun     time.Time
	LastRun     time.Time
	LastError   string
	LastSkipped bool
	// Running says that a run has begun and not ended: it goes on now, or it was interrupted.
	Running bool
}

// jitterFor derives a stable per-job offset from its name, so two jobs sharing
// a minute reliably separate instead of colliding differently each restart.
func jitterFor(name string, max time.Duration) time.Duration {
	var h uint32 = 2166136261
	for i := 0; i < len(name); i++ {
		h ^= uint32(name[i])
		h *= 16777619
	}
	return time.Duration(uint64(h) % uint64(max))
}

// stateStore persists last-run records.
type stateStore struct {
	path string

	mu   sync.Mutex
	runs map[string]runRecord
}

type runRecord struct {
	// At is when the last run began, zero for a job that never ran.
	At       time.Time     `json:"at"`
	Timezone string        `json:"timezone,omitempty"`
	Duration time.Duration `json:"duration_ns,omitempty"`
	Error    string        `json:"error,omitempty"`
	Skipped  bool          `json:"skipped,omitempty"`

	// Due is the time that this run was for, and Schedule the one it came from. Together
	// they say which run is next, also for a process that was not there.
	Due      time.Time `json:"due,omitzero"`
	Schedule string    `json:"schedule,omitempty"`
	// Running is true from the beginning of a run to its end.
	Running  bool `json:"running,omitempty"`
	Attempts int  `json:"attempts,omitempty"`
}

func newStateStore(path string) (*stateStore, error) {
	s := &stateStore{path: path, runs: make(map[string]runRecord)}
	if path == "" {
		return s, nil // in-memory, for tests
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("read scheduler state: %w", err)
	}
	if err := json.Unmarshal(raw, &s.runs); err != nil {
		// Corrupt state must not block startup: the jobs matter more than
		// the history, and the next run rewrites it.
		slog.Default().Warn("discarding unreadable scheduler state", "path", path, "error", err)
		s.runs = make(map[string]runRecord)
	}
	return s, nil
}

// setTimezone updates the scheduling context on existing records at startup.
// JSON timestamps retain only a numeric offset, which is insufficient across
// DST or after travel. The watchdog needs the authoritative IANA zone even
// before the next job records a fresh run.
func (s *stateStore) setTimezone(name string) {
	s.mu.Lock()
	changed := false
	for job, rec := range s.runs {
		if rec.Timezone != name {
			rec.Timezone = name
			s.runs[job] = rec
			changed = true
		}
	}
	snapshot := make(map[string]runRecord, len(s.runs))
	for k, v := range s.runs {
		snapshot[k] = v
	}
	s.mu.Unlock()

	if !changed || s.path == "" {
		return
	}
	if err := writeJSONAtomic(s.path, snapshot); err != nil {
		slog.Default().Warn("could not persist scheduler timezone", "error", err)
	}
}

func (s *stateStore) record(job string, rec runRecord) {
	// Also while it writes: of two jobs that end together, the older state must not win.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[job] = rec
	if s.path == "" {
		return
	}
	if err := writeJSONAtomic(s.path, s.runs); err != nil {
		slog.Default().Warn("could not persist scheduler state", "error", err)
	}
}

func (s *stateStore) last(job string) (runRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.runs[job]
	return rec, ok
}

func writeJSONAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sched-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
