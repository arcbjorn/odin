package sched

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// life runs a scheduler on the state of the one before, from start until it is asked to stop. The clock is
// that of a synctest bubble, so an hour takes no time.
type life struct {
	t      *testing.T
	path   string
	jobs   []Job
	mu     sync.Mutex
	ran    []string
	missed []string
}

func (l *life) live(start, stop time.Time, grace time.Duration, run Runner) {
	l.t.Helper()
	time.Sleep(time.Until(start))
	s, err := New(Config{Jobs: l.jobs, Location: time.UTC, Logger: quiet(), StatePath: l.path, Grace: grace,
		Runner: func(ctx context.Context, job Job) error {
			l.mu.Lock()
			l.ran = append(l.ran, fmt.Sprintf("%s %s again=%t", job.Name, time.Now().UTC().Format("02 15:04"), job.Again))
			l.mu.Unlock()
			if run == nil {
				return nil
			}
			return run(ctx, job)
		},
		Missed: func(_ context.Context, runs []Missed) {
			l.mu.Lock()
			defer l.mu.Unlock()
			for _, run := range runs {
				l.missed = append(l.missed, fmt.Sprintf("%s %s interrupted=%t", run.Job, run.Due.UTC().Format("02 15:04"), run.Interrupted))
			}
		},
	})
	if err != nil {
		l.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx) }()
	time.Sleep(time.Until(stop))
	cancel()
	<-done
}

func (l *life) expect(what string, ran, missed []string) {
	l.t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if strings.Join(l.ran, "\n") != strings.Join(ran, "\n") || strings.Join(l.missed, "\n") != strings.Join(missed, "\n") {
		l.t.Errorf("%s:\nran    %q\nwant   %q\nmissed %q\nwant   %q", what, l.ran, ran, l.missed, missed)
	}
	l.ran, l.missed = nil, nil
}

// The bubble begins at midnight of 1 January 2000, a Saturday.
func at(day, hour, minute int) time.Time {
	return time.Date(2000, 1, day, hour, minute, 0, 0, time.UTC)
}

func daily(t *testing.T, name string) Job {
	return Job{Name: name, Schedule: mustParse(t, "0 10 * * *"), Prompt: "go", Enabled: true}
}

// A restart at the wrong moment cost a daily job its day and a weekly one its week, and looked like a
// job that had nothing to say.
func TestARestartCostsNoRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sched.json")
	synctest.Test(t, func(t *testing.T) {
		l := &life{t: t, path: path, jobs: []Job{daily(t, "Brief")}}
		l.live(at(1, 9, 0), at(1, 12, 0), 0, nil)
		l.expect("an ordinary day", []string{"Brief 01 10:00 again=false"}, nil)

		l.live(at(2, 9, 0), at(2, 9, 59), 0, nil)
		l.live(at(2, 10, 5), at(2, 12, 0), 0, nil)
		l.expect("it was away at ten", []string{"Brief 02 10:05 again=false"}, nil)

		l.live(at(2, 12, 1), at(2, 13, 0), 0, nil)
		l.expect("another restart runs nothing twice", nil, nil)

		l.live(at(3, 11, 30), at(3, 12, 0), 0, nil)
		l.expect("it was away for too long", nil, []string{"Brief 03 10:00 interrupted=false"})
		l.live(at(3, 12, 1), at(3, 13, 0), 0, nil)
		l.expect("it says so once", nil, nil)

		l.live(at(6, 10, 30), at(6, 12, 0), 0, nil)
		l.expect("it was away for days", []string{"Brief 06 10:30 again=false"}, nil)
		l.live(at(7, 9, 0), at(7, 12, 0), 0, nil)
		l.expect("and goes on as always", []string{"Brief 07 10:00 again=false"}, nil)
	})
}

// waits is a job that takes as long as it is told, and ends when it is stopped.
func waits(long time.Duration) Runner {
	return func(ctx context.Context, _ Job) error {
		select {
		case <-time.After(long):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func TestAnInterruptedRunIsTakenUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sched.json")
	synctest.Test(t, func(t *testing.T) {
		l := &life{t: t, path: path, jobs: []Job{daily(t, "Brief")}}
		l.live(at(1, 9, 0), at(1, 10, 2), 25*time.Second, waits(10*time.Minute))
		l.live(at(1, 10, 3), at(1, 12, 0), 0, waits(10*time.Minute))
		l.expect("it was stopped in the middle", []string{"Brief 01 10:00 again=false", "Brief 01 10:03 again=true"}, nil)

		l.live(at(2, 9, 0), at(2, 10, 2), 25*time.Second, waits(2*time.Minute+10*time.Second))
		l.live(at(2, 10, 3), at(2, 12, 0), 0, nil)
		l.expect("it was nearly done, and got the time", []string{"Brief 02 10:00 again=false"}, nil)

		// One that ends the process every time must not do so for ever.
		for minute := range 4 {
			l.live(at(3, 10, 2*minute), at(3, 10, 2*minute+1), 0, waits(time.Hour))
		}
		l.expect("it never gets through", []string{"Brief 03 10:00 again=false", "Brief 03 10:02 again=true"}, []string{"Brief 03 10:00 interrupted=true"})

		l.live(at(4, 9, 0), at(4, 10, 2), 0, waits(time.Hour))
		l.live(at(4, 15, 0), at(4, 16, 0), 0, nil)
		l.expect("it is too late to take it up", []string{"Brief 04 10:00 again=false"}, []string{"Brief 04 10:00 interrupted=true"})

		l.live(at(5, 9, 0), at(5, 10, 2), 0, waits(time.Hour))
		l.live(at(6, 10, 4), at(6, 11, 0), 0, nil)
		l.expect("the next time has come", []string{"Brief 05 10:00 again=false", "Brief 06 10:04 again=false"}, nil)

		// It was done, and its message waits in the outbox.
		l.live(at(7, 9, 0), at(7, 10, 2), 0, func(ctx context.Context, _ Job) error {
			<-ctx.Done()
			return fmt.Errorf("%w: %w", ErrDelivery, ctx.Err())
		})
		l.live(at(7, 10, 3), at(7, 11, 0), 0, nil)
		l.expect("it was done", []string{"Brief 07 10:00 again=false"}, nil)

		// A failure is no interruption: it was reported, and is not repeated.
		l.live(at(8, 9, 0), at(8, 10, 2), 0, func(context.Context, Job) error { return errors.New("no provider") })
		l.live(at(8, 10, 3), at(8, 11, 0), 0, nil)
		l.expect("it failed", []string{"Brief 08 10:00 again=false"}, nil)
	})
}

// Killed, a process cannot write anything any more. What it wrote before the run has to do.
func TestARunIsRecordedBeforeItBegins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sched.json")
	synctest.Test(t, func(t *testing.T) {
		l := &life{t: t, path: path, jobs: []Job{daily(t, "Brief")}}
		l.live(at(1, 9, 0), at(1, 10, 2), 0, func(context.Context, Job) error {
			store, err := newStateStore(path)
			if err != nil {
				t.Fatal(err)
			}
			if rec, _ := store.last("Brief"); !rec.Running || !rec.Due.Equal(at(1, 10, 0)) || rec.Attempts != 1 {
				t.Errorf("%+v", rec)
			}
			return nil
		})
	})
}

// What was not promised is not missed: a schedule that is new, a job that was off, and the first
// start of a version that keeps these records.
func TestNothingIsMissedThatWasNotPromised(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sched.json")
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(at(1, 9, 0)))
		store, err := newStateStore(path)
		if err != nil {
			t.Fatal(err)
		}
		store.record("Brief", runRecord{At: at(1, 1, 0).AddDate(0, -3, 0), Timezone: "UTC"})
		l := &life{t: t, path: path, jobs: []Job{daily(t, "Brief"), {Name: "New", Schedule: mustParse(t, "0 8 * * *"), Prompt: "go", Enabled: true}}}
		l.live(at(1, 10, 30), at(1, 11, 0), 0, nil)
		l.expect("an older version wrote the state", nil, nil)

		l.jobs = l.jobs[:1]
		l.jobs[0].Enabled = false
		l.live(at(2, 9, 0), at(2, 9, 30), 0, nil)
		l.jobs[0].Enabled = true
		l.live(at(5, 10, 30), at(5, 11, 0), 0, nil)
		l.expect("it was off", nil, nil)

		l.jobs[0].Schedule = mustParse(t, "0 12 * * *")
		l.live(at(5, 12, 30), at(5, 13, 0), 0, nil)
		l.expect("another time", nil, nil)
		l.live(at(6, 12, 30), at(6, 13, 0), 0, nil)
		l.expect("which counts from then on", []string{"Brief 06 12:30 again=false"}, nil)

		// Except for a run that the same push interrupts.
		l.live(at(7, 11, 0), at(7, 12, 1), 0, waits(time.Hour))
		l.jobs[0].Schedule = mustParse(t, "0 10 * * *")
		l.live(at(7, 12, 2), at(7, 12, 30), 0, nil)
		l.expect("it was running", []string{"Brief 07 12:00 again=false"}, []string{"Brief 07 12:00 interrupted=true"})

		// A new job counts from its first start on, not from its first run.
		l.jobs = append(l.jobs, Job{Name: "Weekly", Schedule: mustParse(t, "0 18 * * *"), Prompt: "go", Enabled: true})
		l.live(at(7, 17, 0), at(7, 17, 30), 0, nil)
		l.live(at(7, 18, 5), at(7, 18, 30), 0, nil)
		l.expect("the first run of a new job", []string{"Weekly 07 18:05 again=false"}, nil)
	})
}
