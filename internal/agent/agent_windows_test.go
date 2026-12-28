package agent

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"shadowvault/internal/config"
	"shadowvault/internal/repo"
	"shadowvault/internal/schedule"
)

// fakeRepo records what jobs do and fails on demand.
type fakeRepo struct {
	mu     sync.Mutex
	saved  []string
	pruned int
	fail   map[string]error
	block  bool // backups wait until they are cancelled
}

func (f *fakeRepo) Backup(ctx context.Context, path string, _ func(repo.Progress)) (repo.Snapshot, error) {
	f.mu.Lock()
	err, block := f.fail[path], f.block
	f.mu.Unlock()

	if block {
		<-ctx.Done()
		return repo.Snapshot{}, ctx.Err()
	}

	if err != nil {
		return repo.Snapshot{}, err
	}

	f.mu.Lock()
	f.saved = append(f.saved, path)
	f.mu.Unlock()

	return repo.Snapshot{ID: "x"}, nil
}

func (f *fakeRepo) Prune(context.Context, bool) (repo.PruneResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruned++

	return repo.PruneResult{}, nil
}

func (f *fakeRepo) Close(context.Context) error { return nil }

func (f *fakeRepo) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// want checks and forgets which paths were saved.
func (f *fakeRepo) want(t *testing.T, what string, paths ...string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()

	if !slices.Equal(f.saved, paths) {
		t.Errorf("%s: saved %q, want %q", what, f.saved, paths)
	}

	f.saved = nil
}

func newAgent(t *testing.T, f *fakeRepo) *Agent {
	t.Helper()

	a, err := New(slog.New(slog.DiscardHandler), func(context.Context) (Repository, error) { return f, nil }, func() { t.Error("gave up") })
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// at ticks at a time and waits for whatever that started.
func at(t *testing.T, a *Agent, now time.Time) {
	t.Helper()
	a.tick(t.Context(), now)
	a.wg.Wait()
}

func (a *Agent) set(id string, change func(*JobState)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change(a.state.Jobs[id])
}

func save(t *testing.T, a *Agent, name string, s schedule.Schedule, paths ...string) config.Job {
	t.Helper()

	j, err := a.SaveJob(config.Job{Name: name, Paths: paths, Schedule: s})
	if err != nil {
		t.Fatal(err)
	}

	return j
}

const (
	pathA = `C:\a`
	pathB = `C:\b`
)

// yesterday returns a time of day in the past, so that the real end times that
// the agent records do not lie in the test's future.
func yesterday(hour, minute, second int) time.Time {
	y, m, d := time.Now().Date()
	return time.Date(y, m, d-1, hour, minute, second, 0, time.Local)
}

func TestMissedBackupRunsOnceAfterStart(t *testing.T) {
	t.Setenv("SHADOWVAULT_HOME", t.TempDir())

	f := &fakeRepo{}
	a := newAgent(t, f)
	j := save(t, a, "hourly", schedule.Schedule{EveryHours: 1}, pathA)

	// Off since midnight, so that eight hourly times were missed.
	a.set(j.ID, func(s *JobState) { s.Covered = yesterday(0, 5, 0) })
	a.saveState()
	a = newAgent(t, f)

	boot := yesterday(8, 30, 0)
	at(t, a, boot)
	at(t, a, boot.Add(50*time.Second))
	at(t, a, boot.Add(100*time.Second))
	f.want(t, "within two minutes of the start")

	at(t, a, boot.Add(2*time.Minute))
	f.want(t, "after two minutes", pathA)

	for i := range 6 {
		at(t, a, boot.Add(2*time.Minute+time.Duration(i+1)*50*time.Second))
	}

	f.want(t, "until the next time")
}

func TestMissedBackupRunsAfterSleep(t *testing.T) {
	t.Setenv("SHADOWVAULT_HOME", t.TempDir())

	f := &fakeRepo{}
	a := newAgent(t, f)
	j := save(t, a, "nightly", schedule.Schedule{At: "02:00"}, pathA)
	a.set(j.ID, func(s *JobState) { s.Covered = yesterday(1, 0, 0) })

	// Awake until 01:30, then asleep until 07:00.
	for now := yesterday(1, 0, 0); now.Before(yesterday(1, 30, 0)); now = now.Add(tickInterval) {
		at(t, a, now)
	}

	wake := yesterday(7, 0, 0)
	at(t, a, wake)
	at(t, a, wake.Add(time.Minute))
	f.want(t, "right after waking up")
	at(t, a, wake.Add(2*time.Minute))
	f.want(t, "two minutes after waking up", pathA)
}

func TestScheduledTime(t *testing.T) {
	t.Setenv("SHADOWVAULT_HOME", t.TempDir())

	f := &fakeRepo{}
	a := newAgent(t, f)
	j := save(t, a, "nightly", schedule.Schedule{At: "02:00"}, pathA)
	save(t, a, "by hand", schedule.Schedule{}, pathB)
	a.set(j.ID, func(s *JobState) { s.Covered = yesterday(1, 0, 0) })

	for now := yesterday(1, 0, 0); now.Before(yesterday(2, 0, 0)); now = now.Add(tickInterval) {
		at(t, a, now)
	}

	f.want(t, "before the time")

	for now := yesterday(2, 0, 0); now.Before(yesterday(4, 0, 0)); now = now.Add(tickInterval) {
		at(t, a, now)
	}

	f.want(t, "at the time", pathA)
}

func TestFailuresAreRetried(t *testing.T) {
	t.Setenv("SHADOWVAULT_HOME", t.TempDir())

	f := &fakeRepo{fail: map[string]error{pathB: errors.New("broken")}}
	a := newAgent(t, f)
	j := save(t, a, "two folders", schedule.Schedule{EveryHours: 24}, pathA, pathB)
	a.set(j.ID, func(s *JobState) { s.Covered = time.Now().Add(-25 * time.Hour) })

	now := time.Now()
	at(t, a, now)
	at(t, a, now.Add(settleTime/2))
	at(t, a, now.Add(settleTime)) // due since midnight
	f.want(t, "first attempt", pathA)

	var last time.Time

	for i, delay := range append(slices.Clone(retryDelays), time.Hour) {
		st := a.Status().Jobs[0].State
		if st.Failures != i+1 || !strings.Contains(st.Error, "broken") {
			t.Fatalf("after attempt %d: %+v", i+1, st)
		}

		// The agent counts the delay from the real time.
		if got := time.Until(st.RetryAt).Round(10 * time.Second); got != delay {
			t.Errorf("retry %d in %s, want %s", i+1, got, delay)
		}

		a.set(j.ID, func(s *JobState) { s.RetryAt = time.Now() })

		last = time.Now()
		a.mu.Lock()
		a.notBefore, a.lastTick = time.Time{}, last
		a.mu.Unlock()
		at(t, a, last)
	}

	f.want(t, "retries") // pathA was already saved

	f.set(func() { f.fail = nil })
	a.set(j.ID, func(s *JobState) { s.RetryAt = time.Now() })
	at(t, a, time.Now())
	f.want(t, "once it works again", pathB)

	if st := a.Status().Jobs[0].State; st.Error != "" || st.Failures != 0 || st.LastSuccess.IsZero() || !st.RetryAt.IsZero() {
		t.Errorf("state after success: %+v", st)
	}
}

// One folder that never works must not stop the other from being saved each time.
func TestBrokenPathDoesNotBlockOthers(t *testing.T) {
	t.Setenv("SHADOWVAULT_HOME", t.TempDir())

	f := &fakeRepo{fail: map[string]error{pathB: errors.New("broken")}}
	a := newAgent(t, f)
	j := save(t, a, "two folders", schedule.Schedule{EveryHours: 1}, pathA, pathB)
	a.set(j.ID, func(s *JobState) { s.Covered = yesterday(0, 30, 0) })

	saves := 0

	for now := yesterday(0, 30, 0); now.Before(yesterday(6, 30, 0)); now = now.Add(tickInterval) {
		at(t, a, now)

		f.set(func() {
			if len(f.saved) > 1 || len(f.saved) == 1 && f.saved[0] != pathA {
				t.Errorf("saved %q at %s", f.saved, now)
			}
			saves += len(f.saved)
			f.saved = nil
		})
	}

	if saves != 6 {
		t.Errorf("the working folder was saved %d times in 6 hours, want 6", saves)
	}

	if f.pruned == 0 {
		t.Error("old snapshots were never removed")
	}
}

func TestPruneOnceADay(t *testing.T) {
	t.Setenv("SHADOWVAULT_HOME", t.TempDir())

	f := &fakeRepo{}
	a := newAgent(t, f)
	j := save(t, a, "by hand", schedule.Schedule{}, pathA)

	run := func(want int, what string) {
		t.Helper()

		if err := a.RunNow(t.Context(), j.ID); err != nil {
			t.Fatal(err)
		}

		a.wg.Wait()

		if f.pruned != want {
			t.Errorf("%s: pruned %d times in total, want %d", what, f.pruned, want)
		}
	}

	run(1, "first backup")
	run(1, "second backup")

	a.mu.Lock()
	a.state.LastPrune = time.Now().Add(-21 * time.Hour)
	a.mu.Unlock()
	run(2, "a day later")
}

func TestPruneWhenServerIsFull(t *testing.T) {
	t.Setenv("SHADOWVAULT_HOME", t.TempDir())

	f := &fakeRepo{}
	a := newAgent(t, f)
	j := save(t, a, "by hand", schedule.Schedule{}, pathA)

	for _, c := range []struct {
		err  error
		last time.Duration
		want int
	}{
		{errors.New("broken"), 21 * time.Hour, 0},
		{repo.ErrNoSpace, 5 * time.Hour, 0},
		{repo.ErrNoSpace, 7 * time.Hour, 1},
	} {
		f.set(func() { f.pruned, f.fail = 0, map[string]error{pathA: c.err} })
		a.mu.Lock()
		a.state.LastPrune = time.Now().Add(-c.last)
		a.mu.Unlock()

		if err := a.RunNow(t.Context(), j.ID); err != nil {
			t.Fatal(err)
		}

		a.wg.Wait()

		if f.pruned != c.want {
			t.Errorf("%v, last cleanup %s ago: pruned %d times, want %d", c.err, c.last, f.pruned, c.want)
		}

		if st := a.Status().Jobs[0].State; st.Error == "" {
			t.Errorf("%v: not reported", c.err)
		}
	}
}

func TestStopAndCancel(t *testing.T) {
	t.Setenv("SHADOWVAULT_HOME", t.TempDir())

	f := &fakeRepo{block: true}
	a := newAgent(t, f)
	j := save(t, a, "hourly", schedule.Schedule{EveryHours: 1}, pathA)

	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	running := func() bool { return a.Status().Running != nil }

	due := yesterday(1, 0, 0)
	a.set(j.ID, func(s *JobState) { s.Covered = due })

	if err := a.RunNow(ctx, j.ID); err != nil || !running() {
		t.Fatalf("not running (%v)", err)
	}

	if err := a.RunNow(ctx, j.ID); err == nil {
		t.Error("a running job could be started again")
	}

	if err := a.Cancel(); err != nil {
		t.Fatal(err)
	}

	a.wg.Wait()

	if st := a.Status().Jobs[0]; st.State.Error != "cancelled" || !st.Next.After(time.Now()) {
		t.Errorf("after cancelling: %+v; want it to wait for its next time", st)
	}

	if err := a.Cancel(); err == nil {
		t.Error("nothing was running, but could be cancelled")
	}

	// When the service stops, the backup stays due.
	a.set(j.ID, func(s *JobState) { s.Covered = due })

	if err := a.RunNow(ctx, j.ID); err != nil {
		t.Fatal(err)
	}

	stop()

	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the agent did not stop")
	}

	f.set(func() { f.block = false })

	again := newAgent(t, f)
	if st := again.Status().Jobs[0]; !st.State.Covered.Equal(due) || !strings.Contains(st.State.Error, "service stopped") {
		t.Errorf("after stopping the service: %+v", st)
	}

	if err := again.DeleteJob(j.ID); err != nil || len(newAgent(t, f).Status().Jobs) != 0 {
		t.Errorf("the job was not deleted (%v)", err)
	}
}

func TestInterruptedRunIsRepeated(t *testing.T) {
	for name, s := range map[string]schedule.Schedule{"by hand": {}, "daily": {At: "03:00"}} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SHADOWVAULT_HOME", t.TempDir())

			f := &fakeRepo{block: true}
			a := newAgent(t, f)
			j := save(t, a, "job", s, pathA)

			ctx, stop := context.WithCancel(t.Context())
			defer stop()

			// Not at a scheduled time.
			if err := a.RunNow(ctx, j.ID); err != nil {
				t.Fatal(err)
			}

			stop()
			a.wg.Wait()
			f.set(func() { f.block = false })

			a = newAgent(t, f)
			if next := a.Status().Jobs[0].Next; next.IsZero() || next.After(time.Now()) {
				t.Errorf("next = %s, want it to be due", next)
			}

			boot := time.Now()
			at(t, a, boot)
			at(t, a, boot.Add(50*time.Second))
			at(t, a, boot.Add(100*time.Second))
			f.want(t, "within two minutes of the start")

			at(t, a, boot.Add(2*time.Minute))
			f.want(t, "after two minutes", pathA)

			at(t, a, boot.Add(2*time.Minute+50*time.Second))
			f.want(t, "after it was repeated")
		})
	}
}

func TestSettingsFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SHADOWVAULT_HOME", home)

	f := &fakeRepo{}
	a := newAgent(t, f)
	j := save(t, a, "one", schedule.Schedule{}, pathA)

	for _, bad := range []config.Job{
		{Name: "ONE", Paths: []string{pathA}},
		{Name: " ", Paths: []string{pathA}},
		{Name: "none"},
		{Name: "relative", Paths: []string{"folder"}},
		{Name: "schedule", Paths: []string{pathA}, Schedule: schedule.Schedule{EveryHours: 5}},
		{ID: "gone", Name: "gone", Paths: []string{pathA}},
	} {
		if _, err := a.SaveJob(bad); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}

	j.Name = "renamed"
	if _, err := a.SaveJob(j); err != nil {
		t.Fatal(err)
	}

	// A damaged record of past runs is not worth stopping backups for.
	if err := os.WriteFile(filepath.Join(home, stateFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if jobs := newAgent(t, f).Status().Jobs; len(jobs) != 1 || jobs[0].Name != "renamed" {
		t.Errorf("jobs = %+v", jobs)
	}

	// Damaged jobs must not be mistaken for no jobs, and then overwritten.
	if err := os.WriteFile(filepath.Join(home, jobsFile), []byte("["), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := New(slog.New(slog.DiscardHandler), nil, nil); err == nil {
		t.Error("a damaged job file was accepted")
	}
}

func TestHangingJob(t *testing.T) {
	t.Setenv("SHADOWVAULT_HOME", t.TempDir())

	f := &fakeRepo{block: true}
	a := newAgent(t, f)
	gaveUp := 0
	a.giveUp = func() { gaveUp++ }
	j := save(t, a, "by hand", schedule.Schedule{}, pathA)

	begin := func() time.Time {
		t.Helper()

		if err := a.RunNow(t.Context(), j.ID); err != nil {
			t.Fatal(err)
		}

		return time.Now()
	}

	// tickUntil ticks as if this much time passed, without a jump.
	tickUntil := func(start time.Time, from, to time.Duration) {
		for d := from; d <= to; d += tickInterval {
			a.tick(t.Context(), start.Add(d))
		}
	}

	start := begin()
	tickUntil(start, 0, backupStall-time.Minute)

	if a.Status().Running == nil {
		t.Fatal("the job was stopped too early")
	}

	tickUntil(start, backupStall-time.Minute, backupStall+time.Minute)
	a.wg.Wait()

	if st := a.Status().Jobs[0].State; !strings.Contains(st.Error, "stopped answering") || st.Failures != 1 || gaveUp != 0 {
		t.Errorf("after hanging: %+v, gave up %d times", st, gaveUp)
	}

	// Being asleep is not hanging.
	a.mu.Lock()
	a.lastTick = time.Time{}
	a.mu.Unlock()

	start = begin()
	at := start.Add(8 * time.Hour)
	a.tick(t.Context(), at)
	a.tick(t.Context(), at.Add(tickInterval))

	if a.Status().Running == nil {
		t.Error("the job was stopped because the computer had been asleep")
	}

	// A job that ignores being cancelled.
	a.mu.Lock()
	a.cancel(errCancelled)
	a.mu.Unlock()
	a.wg.Wait()

	a.mu.Lock()
	a.lastTick = time.Time{}
	a.running, a.cancel = &Running{JobID: j.ID}, func(error) {}
	a.mu.Unlock()
	tickUntil(at, 0, backupStall+giveUpAfter+2*tickInterval)

	if gaveUp == 0 {
		t.Error("never gave up on a job that cannot be stopped")
	}
}
