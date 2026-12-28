// Package agent runs backup jobs: on schedule, after a missed time, on request,
// and again after failures.
package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"shadowvault/internal/config"
	"shadowvault/internal/repo"
)

const (
	jobsFile  = "jobs.json"
	stateFile = "state.json"

	tickInterval = 10 * time.Second
	// A longer pause than this between ticks means the computer was asleep.
	asleepAfter = time.Minute
	// settleTime lets the network and logins come up after a start or wake-up.
	settleTime = 2 * time.Minute
	// pruneInterval is under a day, so that a daily backup finishing slightly
	// earlier than yesterday's still prunes.
	pruneInterval = 20 * time.Hour
	// Freeing space takes two cleanups some hours apart, so a full server gets
	// them more often.
	pruneIntervalFull = 6 * time.Hour

	// A server that stops answering without closing the connection could block
	// a job, and with it all others, forever. A job is cancelled when nothing
	// has moved for this long, and if even that has no effect, given up on.
	// Removing old snapshots reports no progress, so it gets longer.
	backupStall = time.Hour
	pruneStall  = 12 * time.Hour
	giveUpAfter = 5 * time.Minute
)

const pruning = "removing old snapshots"

// retryDelays are the pauses after consecutive failures; the last one repeats.
var retryDelays = []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour}

var (
	errStopping  = errors.New("the service is stopping")
	errCancelled = errors.New("cancelled")
	errStalled   = errors.New("stopped because nothing had happened for a long time; the server may have stopped answering")
)

// Repository is what jobs need from an open repository.
type Repository interface {
	Backup(ctx context.Context, path string, onProgress func(repo.Progress)) (repo.Snapshot, error)
	Prune(ctx context.Context, dryRun bool) (repo.PruneResult, error)
	Close(ctx context.Context) error
}

// JobState is what is remembered about a job. Times are zero if it never happened.
type JobState struct {
	// Covered is the time up to which scheduled runs have been dealt with. The
	// job is due once its schedule has a time between Covered and now.
	Covered time.Time `json:"covered"`
	// Done lists the paths already saved by a run that is being retried, which
	// began at DoneSince. It is dropped at the next scheduled time, so that one
	// path that keeps failing does not stop the others from being saved again.
	Done      []string  `json:"done,omitempty"`
	DoneSince time.Time `json:"doneSince"`

	LastStart   time.Time `json:"lastStart"`
	LastEnd     time.Time `json:"lastEnd"`
	LastSuccess time.Time `json:"lastSuccess"`
	// Error is why the last run failed; empty if it did not.
	Error string `json:"error,omitempty"`
	// Skipped is how many items the last run could not back up.
	Skipped  int       `json:"skipped,omitempty"`
	Failures int       `json:"failures,omitempty"` // in a row
	RetryAt  time.Time `json:"retryAt"`
	// Interrupted means that the service stopped during the last run, which is
	// repeated even if it was not a scheduled one.
	Interrupted bool `json:"interrupted,omitempty"`
}

type state struct {
	Jobs      map[string]*JobState `json:"jobs"`
	LastPrune time.Time            `json:"lastPrune"`
	// PruneError is why the last cleanup failed; empty if it did not.
	PruneError string `json:"pruneError,omitempty"`
}

// JobStatus describes a job and what happens to it next.
type JobStatus struct {
	config.Job

	State JobState `json:"state"`
	// Next is when it will run next, or zero if only by hand. A time in the past
	// means that it is waiting for its turn.
	Next time.Time `json:"next"`
}

// Running describes the job in progress.
type Running struct {
	JobID    string        `json:"jobId"`
	Activity string        `json:"activity"`
	Started  time.Time     `json:"started"`
	Progress repo.Progress `json:"progress"`
}

// Status is a summary for user interfaces.
type Status struct {
	Jobs       []JobStatus `json:"jobs"`
	Running    *Running    `json:"running,omitempty"`
	LastPrune  time.Time   `json:"lastPrune"`
	PruneError string      `json:"pruneError,omitempty"`
}

// Agent runs jobs, one at a time.
type Agent struct {
	log  *slog.Logger
	open func(context.Context) (Repository, error)
	// giveUp ends the process, which Windows then starts again.
	giveUp func()

	wg sync.WaitGroup

	mu        sync.Mutex
	jobs      []config.Job
	state     state
	requested []string // IDs of jobs to run regardless of schedule
	running   *Running
	moved     time.Time               // when running last made progress
	cancel    context.CancelCauseFunc // stops running
	lastTick  time.Time
	notBefore time.Time // scheduled jobs wait until then
}

// New loads the jobs and their state from the settings folder. giveUp is called
// if a job hangs and cannot be stopped; it must end the process.
func New(log *slog.Logger, open func(context.Context) (Repository, error), giveUp func()) (*Agent, error) {
	a := &Agent{log: log, open: open, giveUp: giveUp}

	if err := config.ReadFile(jobsFile, &a.jobs); err != nil {
		return nil, err
	}

	// Losing the state only makes jobs run once more than needed.
	if err := config.ReadFile(stateFile, &a.state); err != nil {
		log.Error("starting without a record of earlier runs", "error", err)
		a.state = state{}
	}

	if a.state.Jobs == nil {
		a.state.Jobs = map[string]*JobState{}
	}

	return a, nil
}

// Run starts jobs as they become due, until ctx ends and the current job stops.
func (a *Agent) Run(ctx context.Context) {
	t := time.NewTicker(tickInterval)
	defer t.Stop()

	for {
		a.tick(ctx, time.Now())

		select {
		case <-t.C:
		case <-ctx.Done():
			a.wg.Wait()

			return
		}
	}
}

// tick starts a job if one is due and none is running.
func (a *Agent) tick(ctx context.Context, now time.Time) {
	now = now.Round(0) // compare wall clocks, which keep going during sleep

	a.mu.Lock()
	defer a.mu.Unlock()

	if a.lastTick.IsZero() || now.Sub(a.lastTick) > asleepAfter {
		a.notBefore = now.Add(settleTime)
		a.moved = now // nothing could move while asleep
	} else if now.Before(a.lastTick) { // the clock was set back
		a.notBefore = now
	}

	a.lastTick = now

	if a.running != nil {
		a.checkStalled(now)
		return
	}

	if ctx.Err() != nil {
		return
	}

	for len(a.requested) > 0 {
		id := a.requested[0]
		a.requested = a.requested[1:]

		if i := a.find(id); i >= 0 {
			a.jobState(id, now).Done = nil // the user expects everything to be saved
			a.start(ctx, a.jobs[i], now)

			return
		}
	}

	if now.Before(a.notBefore) {
		return
	}

	var (
		due  config.Job
		slot time.Time
	)

	for _, j := range a.jobs {
		st := a.jobState(j.ID, now)

		next := j.Schedule.Next(st.Covered)
		if st.Interrupted {
			next = st.LastStart
		} else if next.IsZero() || next.After(now) {
			continue
		} else if st.RetryAt.After(now) && j.Schedule.Next(st.LastStart).After(now) {
			// Between retries, but a scheduled time is always worth a try.
			continue
		}

		if slot.IsZero() || next.Before(slot) {
			due, slot = j, next
		}
	}

	if !slot.IsZero() {
		if late := now.Sub(slot); late > settleTime {
			a.log.Info("running a missed or delayed backup", "job", due.Name, "scheduled", slot.Format(time.DateTime))
		}

		a.start(ctx, due, now)
	}
}

func (a *Agent) checkStalled(now time.Time) {
	limit := backupStall
	if a.running.Activity == pruning {
		limit = pruneStall
	}

	switch still := now.Sub(a.moved); {
	case still > limit+giveUpAfter:
		a.log.Error("a job hangs and cannot be stopped; restarting the service", "activity", a.running.Activity)
		a.giveUp()
	case still > limit:
		a.cancel(errStalled)
	}
}

// jobState returns the job's state, corrected for clocks that ran ahead.
func (a *Agent) jobState(id string, now time.Time) *JobState {
	st := a.state.Jobs[id]
	if st == nil {
		st = &JobState{Covered: now}
		a.state.Jobs[id] = st
	}

	if st.Covered.After(now) {
		st.Covered = now
	}

	if longest := now.Add(retryDelays[len(retryDelays)-1]); st.RetryAt.After(longest) {
		st.RetryAt = longest
	}

	return st
}

func (a *Agent) find(id string) int {
	return slices.IndexFunc(a.jobs, func(j config.Job) bool { return j.ID == id })
}

func (a *Agent) start(service context.Context, j config.Job, now time.Time) {
	ctx, cancel := context.WithCancelCause(service)
	a.cancel = cancel
	a.running = &Running{JobID: j.ID, Activity: "starting", Started: now}
	a.moved = now

	st := a.jobState(j.ID, now)
	st.LastStart = now

	if next := j.Schedule.Next(st.DoneSince); len(st.Done) == 0 || next.IsZero() || !next.After(now) {
		st.Done, st.DoneSince, st.Skipped = nil, now, 0
	}

	before := result{done: slices.Clone(st.Done), skipped: st.Skipped}

	a.wg.Go(func() {
		stayAwake := keepAwake()
		defer stayAwake()

		a.log.Info("backup started", "job", j.Name)

		res := a.backup(ctx, j, before)

		if ctx.Err() != nil && res.err != nil {
			res.err = context.Cause(ctx)

			if service.Err() != nil {
				res.err = errStopping
			}
		}

		cancel(nil)
		a.finish(j, now, res)
	})
}

type result struct {
	done    []string // paths saved, including those of earlier attempts
	skipped int
	err     error

	pruned   bool
	pruneErr error
}

// backup saves the job's paths, leaving out those already done, and then prunes
// if that is due. It adds to res, the result of earlier attempts.
func (a *Agent) backup(ctx context.Context, j config.Job, res result) result {
	saved := false

	r, err := a.open(ctx)
	if err != nil {
		res.err = err
		return res
	}

	// Everything is on the server by the time Backup returns.
	defer r.Close(context.WithoutCancel(ctx)) //nolint:errcheck

	var errs []error

	for _, p := range j.Paths {
		if slices.Contains(res.done, p) {
			continue
		}

		a.setActivity("backing up "+p, repo.Progress{})

		s, err := r.Backup(ctx, p, func(p repo.Progress) { a.setActivity("", p) })
		if err != nil && ctx.Err() != nil {
			res.err = err
			return res
		}

		// One missing folder must not keep the others from being saved.
		if err != nil {
			a.log.Error("backup failed", "job", j.Name, "path", p, "error", err)
			errs = append(errs, err)

			continue
		}

		a.log.Info("backup saved", "job", j.Name, "path", p, "snapshot", s.ID, "files", s.Files, "bytes", s.Bytes, "uploaded", s.Uploaded, "skipped", s.ProblemCount)

		for _, n := range s.Notes {
			a.log.Warn("note", "job", j.Name, "path", p, "note", n)
		}

		for _, q := range s.Problems[:min(len(s.Problems), 20)] {
			a.log.Warn("not backed up", "job", j.Name, "path", p, "item", q.Path, "error", q.Error)
		}

		saved = true
		res.done = append(res.done, p)
		res.skipped += s.ProblemCount
	}

	res.err = errors.Join(errs...)

	// Without a new backup there is nothing new to remove, but a full server
	// would stay full if cleaning up waited for one.
	full, interval := errors.Is(res.err, repo.ErrNoSpace), pruneInterval
	if full {
		interval = pruneIntervalFull
	}

	a.mu.Lock()
	due := time.Since(a.state.LastPrune) > interval || a.state.LastPrune.After(time.Now())
	a.mu.Unlock()

	if !due || !saved && !full || ctx.Err() != nil {
		return res
	}

	a.setActivity(pruning, repo.Progress{})

	p, err := r.Prune(ctx, false)
	if err != nil && ctx.Err() != nil {
		return res // tried again after the next backup
	}

	res.pruned, res.pruneErr = true, err

	if err != nil {
		a.log.Error("removing old snapshots failed", "error", err)
		return res
	}

	a.log.Info("removed old snapshots", "count", len(p.Expired))

	if p.CleanupOwner != "" {
		a.log.Info("space is freed only by another computer", "computer", p.CleanupOwner)
	}

	return res
}

func (a *Agent) setActivity(text string, p repo.Progress) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.running == nil {
		return
	}

	if text != "" {
		a.running.Activity = text
	}

	if text != "" || p != a.running.Progress {
		a.moved = time.Now().Round(0)
	}

	a.running.Progress = p
}

func (a *Agent) finish(j config.Job, started time.Time, res result) {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := time.Now().Round(0)
	a.running, a.cancel = nil, nil

	st := a.state.Jobs[j.ID]
	if st == nil { // the job was deleted meanwhile
		return
	}

	st.LastEnd, st.Done, st.Skipped = now, res.done, res.skipped
	st.Interrupted = errors.Is(res.err, errStopping)

	switch {
	case errors.Is(res.err, errStopping):
		// It runs again after the next start.
		st.Error = "interrupted because the service stopped"
		a.log.Info("backup interrupted", "job", j.Name)
	case errors.Is(res.err, errCancelled):
		st.Covered, st.Done, st.Failures, st.RetryAt = started, nil, 0, time.Time{}
		st.Error = errCancelled.Error()
		a.log.Info("backup cancelled", "job", j.Name)
	case res.err != nil:
		delay := retryDelays[min(st.Failures, len(retryDelays)-1)]
		st.Failures++
		st.RetryAt, st.Error = now.Add(delay), res.err.Error()
		a.log.Error("backup did not finish", "job", j.Name, "error", res.err, "failures", st.Failures, "retry in", delay)
	default:
		st.Covered, st.Done, st.Failures, st.RetryAt = started, nil, 0, time.Time{}
		st.LastSuccess, st.Error = now, ""
		a.log.Info("backup finished", "job", j.Name, "skipped", res.skipped)
	}

	if res.pruned {
		a.state.PruneError = ""
		if res.pruneErr != nil {
			a.state.PruneError = res.pruneErr.Error()
		} else {
			a.state.LastPrune = now
		}
	}

	a.saveState()
}

func (a *Agent) saveState() {
	if err := config.WriteFile(stateFile, a.state); err != nil {
		a.log.Error("could not record what ran", "error", err)
	}
}

// Status describes all jobs.
func (a *Agent) Status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := time.Now().Round(0)
	out := Status{Jobs: []JobStatus{}, LastPrune: a.state.LastPrune, PruneError: a.state.PruneError}

	if a.running != nil {
		r := *a.running
		out.Running = &r
	}

	for _, j := range a.jobs {
		st := *a.jobState(j.ID, now)

		next := j.Schedule.Next(st.Covered)
		if !next.IsZero() && next.Before(st.RetryAt) {
			next = st.RetryAt
		}

		if st.Interrupted {
			next = st.LastStart
		}

		out.Jobs = append(out.Jobs, JobStatus{Job: j, State: st, Next: next})
	}

	return out
}

// SaveJob adds the job, or replaces the one with the same ID. It returns the
// saved job, whose ID is new if j had none.
func (a *Agent) SaveJob(j config.Job) (config.Job, error) {
	if err := j.Validate(); err != nil {
		return j, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	jobs := slices.Clone(a.jobs)

	for _, other := range jobs {
		if other.ID != j.ID && strings.EqualFold(other.Name, j.Name) {
			return j, fmt.Errorf("there is already a job named %s", other.Name)
		}
	}

	if j.ID == "" {
		j.ID = rand.Text()
		jobs = append(jobs, j)
	} else if i := a.find(j.ID); i >= 0 {
		jobs[i] = j
	} else {
		return j, errors.New("this job no longer exists")
	}

	if err := config.WriteFile(jobsFile, jobs); err != nil {
		return j, err
	}

	a.jobs = jobs

	// A new schedule counts from now: times that already passed were not missed.
	st := a.jobState(j.ID, time.Now().Round(0))
	st.Covered, st.Done, st.Failures, st.RetryAt, st.Interrupted = time.Now().Round(0), nil, 0, time.Time{}, false
	a.saveState()

	return j, nil
}

// DeleteJob forgets a job, stopping it if it is running. Its snapshots stay.
func (a *Agent) DeleteJob(id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	i := a.find(id)
	if i < 0 {
		return errors.New("this job no longer exists")
	}

	jobs := slices.Delete(slices.Clone(a.jobs), i, i+1)
	if err := config.WriteFile(jobsFile, jobs); err != nil {
		return err
	}

	a.jobs = jobs
	delete(a.state.Jobs, id)
	a.saveState()

	if a.running != nil && a.running.JobID == id {
		a.cancel(errCancelled)
	}

	return nil
}

// RunNow starts a job as soon as no other is running.
func (a *Agent) RunNow(ctx context.Context, id string) error {
	a.mu.Lock()

	if a.find(id) < 0 {
		a.mu.Unlock()
		return errors.New("this job no longer exists")
	}

	if a.running != nil && a.running.JobID == id {
		a.mu.Unlock()
		return errors.New("this job is already running")
	}

	if !slices.Contains(a.requested, id) {
		a.requested = append(a.requested, id)
	}

	a.mu.Unlock()
	a.tick(ctx, time.Now())

	return nil
}

// Cancel stops the running job and forgets requested ones. A scheduled job runs
// again at its next time.
func (a *Agent) Cancel() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.running == nil {
		return errors.New("no backup is running")
	}

	a.requested = nil
	a.cancel(errCancelled)

	return nil
}
