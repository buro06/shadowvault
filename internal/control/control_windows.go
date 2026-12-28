// Package control answers the requests that reach the service over its pipe.
package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"shadowvault/internal/agent"
	"shadowvault/internal/config"
	"shadowvault/internal/ipc"
	"shadowvault/internal/repo"
)

const (
	// idleClose is how long the repository stays open for browsing after its
	// last use. Opening it takes seconds.
	idleClose = 2 * time.Minute
	keyFile   = "id_ed25519"
)

// Status is what user interfaces show.
type Status struct {
	agent.Status

	// Destination is nil until a repository has been set up.
	Destination *repo.SFTP `json:"destination,omitempty"`
	HasPassword bool       `json:"hasPassword"`
	// Restore is the last restore since the service started.
	Restore *RestoreStatus `json:"restore,omitempty"`
}

// RestoreStatus describes a restore that is running or has ended.
type RestoreStatus struct {
	Request  RestoreRequest       `json:"request"`
	Running  bool                 `json:"running"`
	Started  time.Time            `json:"started"`
	Ended    time.Time            `json:"ended"`
	Progress repo.RestoreProgress `json:"progress"`
	Error    string               `json:"error,omitempty"`
	// ProblemCount is how many items were restored incompletely. Problems lists
	// the first of them.
	ProblemCount int            `json:"problemCount,omitempty"`
	Problems     []repo.Problem `json:"problems,omitempty"`
}

// Key is an SSH key made for this computer.
type Key struct {
	File   string `json:"file"`
	Public string `json:"public"` // for the server's authorized_keys
}

// Host is an SSH server.
type Host struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// SetupRequest connects this computer to a repository.
type SetupRequest struct {
	Destination repo.SFTP `json:"destination"`
	Password    string    `json:"password"`
	Create      bool      `json:"create"` // a new repository, rather than an existing one
}

// Location is a file or folder in a snapshot; an empty path is all of it.
type Location struct {
	Snapshot string `json:"snapshot"`
	Path     string `json:"path"`
}

// RestoreRequest restores into Target, which must be empty or not exist. For a
// system image it is a new .vhdx file.
type RestoreRequest struct {
	Location

	Target string `json:"target"`
}

// Controller answers requests.
type Controller struct {
	ctx   context.Context // ends when the service stops
	agent *agent.Agent
	log   *slog.Logger
	wg    sync.WaitGroup

	setupMu sync.Mutex // one change of the connection at a time
	// connecting hides a connection that is not complete yet from the status.
	connecting atomic.Bool

	repoMu sync.Mutex // guards repo, and is held while using it
	repo   *repo.Repo
	idle   *time.Timer

	mu            sync.Mutex
	restore       *RestoreStatus
	cancelRestore context.CancelFunc
}

// New returns a controller that works until ctx ends.
func New(ctx context.Context, a *agent.Agent, log *slog.Logger) *Controller {
	return &Controller{ctx: ctx, agent: a, log: log}
}

// Close waits for a cancelled restore to end and closes the repository.
func (c *Controller) Close() {
	c.wg.Wait()
	c.closeRepo()
}

// OpenForJobs opens the repository with the stored password.
func OpenForJobs(ctx context.Context) (agent.Repository, error) {
	return open(ctx)
}

func open(ctx context.Context) (*repo.Repo, error) {
	password, err := config.Password()
	if err != nil {
		return nil, err
	}

	return openWith(ctx, password)
}

func openWith(ctx context.Context, password string) (*repo.Repo, error) {
	local, err := config.Existing()
	if err != nil {
		return nil, err
	}

	if err := repo.CheckDestination(ctx, local); err != nil {
		return nil, err
	}

	return repo.Open(ctx, local, password)
}

// withRepo uses a repository that stays open for the next request. Refreshing
// makes it notice what jobs have done since, over connections of their own.
func withRepo[T any](c *Controller, refresh bool, f func(*repo.Repo) (T, error)) (T, error) {
	c.repoMu.Lock()
	defer c.repoMu.Unlock()

	var zero T

	if c.repo != nil && refresh {
		if err := c.repo.Refresh(c.ctx); err != nil {
			return zero, err
		}
	}

	if c.repo == nil {
		r, err := open(c.ctx)
		if err != nil {
			return zero, err
		}

		c.repo = r
		c.idle = time.AfterFunc(idleClose, c.closeRepo)
	}

	defer c.idle.Reset(idleClose)

	return f(c.repo)
}

func (c *Controller) closeRepo() {
	c.repoMu.Lock()
	defer c.repoMu.Unlock()

	if c.repo != nil {
		c.idle.Stop()
		c.repo.Close(context.WithoutCancel(c.ctx)) //nolint:errcheck // it was only read
		c.repo = nil
	}
}

func decode[T any](params json.RawMessage) (T, error) {
	var v T
	if err := json.Unmarshal(params, &v); err != nil {
		return v, fmt.Errorf("bad request: %w", err)
	}

	return v, nil
}

// with decodes the parameters and calls f.
func with[P, R any](params json.RawMessage, f func(P) (R, error)) (any, error) {
	p, err := decode[P](params)
	if err != nil {
		return nil, err
	}

	return f(p)
}

type none struct{}

func only[P any](f func(P) error) func(P) (none, error) {
	return func(p P) (none, error) { return none{}, f(p) }
}

// Handle is an ipc.Handler.
func (c *Controller) Handle(_ context.Context, method string, params json.RawMessage) (any, error) {
	// Work goes on if the client leaves, but not if the service stops.
	ctx := c.ctx

	switch method {
	case ipc.Status:
		return c.status(), nil
	case ipc.SaveJob:
		return with(params, c.saveJob)
	case ipc.DeleteJob:
		return with(params, only(c.agent.DeleteJob))
	case ipc.RunJob:
		return with(params, only(func(id string) error { return c.agent.RunNow(ctx, id) }))
	case ipc.Cancel:
		return nil, c.agent.Cancel()
	case ipc.SetPassword:
		return with(params, only(c.setPassword))
	case ipc.CreateKey:
		return c.createKey()
	case ipc.ScanHost:
		return with(params, func(h Host) ([]repo.HostKey, error) { return repo.ScanHostKeys(ctx, h.Host, h.Port) })
	case ipc.Setup:
		return with(params, only(c.setup))
	case ipc.Disconnect:
		return nil, c.disconnect()
	case ipc.Snapshots:
		return withRepo(c, true, func(r *repo.Repo) ([]repo.Snapshot, error) { return r.Snapshots(ctx) })
	case ipc.Browse:
		return with(params, func(l Location) ([]repo.Item, error) {
			return withRepo(c, false, func(r *repo.Repo) ([]repo.Item, error) { return r.List(ctx, l.Snapshot, l.Path) })
		})
	case ipc.Restore:
		return with(params, only(c.startRestore))
	case ipc.CancelRestore:
		return nil, c.stopRestore()
	case ipc.Retention:
		return withRepo(c, true, func(r *repo.Repo) (repo.Retention, error) { return r.Retention(ctx) })
	case ipc.SetRetention:
		return with(params, func(p repo.Retention) (none, error) {
			return withRepo(c, true, func(r *repo.Repo) (none, error) { return none{}, r.SetRetention(ctx, p) })
		})
	case ipc.Usage:
		return usage(ctx)
	case ipc.RecoveryFile:
		return with(params, c.recoveryFile)
	default:
		return nil, fmt.Errorf("the service does not know %q; is it an older version?", method)
	}
}

// usage does not use the open repository: measuring a big one takes a while, and
// browsing should go on meanwhile.
func usage(ctx context.Context) (repo.Usage, error) {
	local, err := config.Existing()
	if err != nil {
		return repo.Usage{}, err
	}

	dst, err := repo.Destination(local)
	if err != nil {
		return repo.Usage{}, err
	}

	return dst.Usage(ctx)
}

func (c *Controller) status() Status {
	st := Status{Status: c.agent.Status()}

	if local, err := config.Existing(); err == nil && !c.connecting.Load() {
		if d, err := repo.Destination(local); err == nil {
			st.Destination = &d
		}
	}

	_, err := config.Password()
	st.HasPassword = err == nil

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.restore != nil {
		r := *c.restore
		st.Restore = &r
	}

	return st
}

func (c *Controller) saveJob(j config.Job) (config.Job, error) {
	saved, err := c.agent.SaveJob(j)
	if err == nil {
		c.log.Info("job saved", "job", saved.Name, "paths", saved.Paths, "schedule", saved.Schedule)
	}

	return saved, err
}

// setPassword stores the password after checking it, which beats finding out at
// the next backup.
func (c *Controller) setPassword(password string) error {
	r, err := openWith(c.ctx, password)
	if err != nil {
		return err
	}

	if err := errors.Join(r.Close(c.ctx), config.SavePassword(password)); err != nil {
		return err
	}

	c.log.Info("repository password stored")

	return nil
}

// recoveryFile asks for the password even though the service knows it, so that
// nobody finds out that they have lost it when they need the file.
func (c *Controller) recoveryFile(password string) ([]byte, error) {
	local, err := config.Existing()
	if err != nil {
		return nil, err
	}

	// The stored password has been checked against the repository.
	stored, err := config.Password()
	if err != nil {
		if err := c.setPassword(password); err != nil {
			return nil, err
		}
	} else if password != stored {
		return nil, repo.ErrWrongPassword
	}

	dst, err := repo.Destination(local)
	if err != nil {
		return nil, err
	}

	data, err := repo.NewRecoveryFile(dst, password)
	if err == nil {
		c.log.Info("recovery file made")
	}

	return data, err
}

func (c *Controller) createKey() (Key, error) {
	d, err := config.Dir()
	if err != nil {
		return Key{}, err
	}

	k := Key{File: filepath.Join(d, keyFile)}
	k.Public, err = repo.CreateKey(k.File)

	return k, err
}

func (c *Controller) setup(req SetupRequest) error {
	c.setupMu.Lock()
	defer c.setupMu.Unlock()

	local, err := config.Local()
	if err != nil {
		return err
	}

	if _, err := os.Stat(local.ConfigFile); err == nil {
		return errors.New("this computer is already connected to a repository; disconnect it first")
	}

	d := req.Destination

	switch {
	case d.Host == "" || d.User == "" || d.KeyFile == "":
		return errors.New("the server, user name and SSH key are required")
	case !strings.HasPrefix(d.Path, "/"):
		return errors.New("the folder on the server must start with /")
	case !filepath.IsAbs(d.KeyFile):
		return fmt.Errorf("%s is not a full path", d.KeyFile)
	}

	c.connecting.Store(true)
	defer c.connecting.Store(false)

	connect := repo.Connect
	if req.Create {
		connect = repo.Create
	}

	if err := connect(c.ctx, d, local, req.Password); err != nil {
		os.Remove(local.ConfigFile) //nolint:errcheck // so that setup can be tried again
		return err
	}

	c.log.Info("connected to a repository", "host", d.Host, "path", d.Path, "new", req.Create)

	return config.SavePassword(req.Password)
}

func (c *Controller) disconnect() error {
	c.setupMu.Lock()
	defer c.setupMu.Unlock()

	c.mu.Lock()
	restoring := c.restore != nil && c.restore.Running
	c.mu.Unlock()

	if restoring || c.agent.Status().Running != nil {
		return errors.New("wait for the running backup or restore, or cancel it")
	}

	c.closeRepo()

	if err := config.Forget(); err != nil {
		return err
	}

	c.log.Info("disconnected from the repository")

	return nil
}

const maxProblems = 100

func (c *Controller) startRestore(req RestoreRequest) error {
	if !filepath.IsAbs(req.Target) {
		return errors.New("choose a folder to restore to, or for a system image a new file")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.restore != nil && c.restore.Running {
		return errors.New("another restore is still running")
	}

	ctx, cancel := context.WithCancel(c.ctx)
	st := &RestoreStatus{Request: req, Running: true, Started: time.Now()}
	c.restore, c.cancelRestore = st, cancel

	c.wg.Go(func() {
		defer cancel()

		c.log.Info("restore started", "snapshot", req.Snapshot, "path", req.Path, "target", req.Target)

		problems, err := runRestore(ctx, req, func(p repo.RestoreProgress) {
			c.mu.Lock()
			st.Progress = p
			c.mu.Unlock()
		})

		c.mu.Lock()
		defer c.mu.Unlock()

		st.Running, st.Ended = false, time.Now()
		st.ProblemCount, st.Problems = len(problems), problems[:min(len(problems), maxProblems)]

		switch {
		case ctx.Err() != nil:
			st.Error = "cancelled; the files restored so far are still there"
			c.log.Info("restore cancelled")
		case err != nil:
			st.Error = err.Error()
			c.log.Error("restore failed", "error", err)
		default:
			c.log.Info("restore finished", "files", st.Progress.Files, "problems", len(problems))
		}
	})

	return nil
}

// runRestore uses its own connection, so that browsing goes on meanwhile.
func runRestore(ctx context.Context, req RestoreRequest, onProgress func(repo.RestoreProgress)) ([]repo.Problem, error) {
	r, err := open(ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close(context.WithoutCancel(ctx)) //nolint:errcheck // it was only read

	return r.Restore(ctx, req.Snapshot, req.Path, req.Target, onProgress)
}

func (c *Controller) stopRestore() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.restore == nil || !c.restore.Running {
		return errors.New("no restore is running")
	}

	c.cancelRestore()

	return nil
}
