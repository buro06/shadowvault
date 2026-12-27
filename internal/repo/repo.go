// Package repo is the only package that talks to Kopia. Kopia's Go API is not
// promised to be stable, so none of its types may appear in this package's
// exported API.
package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	kopia "github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob/sftp"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/format"

	"shadowvault/internal/vss"
)

var (
	// ErrWrongPassword means the repository exists but the password does not open it.
	ErrWrongPassword = errors.New("wrong repository password")
	// ErrAlreadyExists means Create was pointed at an existing repository.
	ErrAlreadyExists = errors.New("a repository already exists at this location")
	// ErrNotFound means there is no repository at the destination.
	ErrNotFound = errors.New("no repository at this location")
)

const (
	contentCacheBytes = 512 << 20

	// splitter cuts files into chunks of about 1 MiB. A small edit then uploads
	// about 2 MiB on average, against 8 MiB with Kopia's default of 4 MiB.
	// Changing this makes existing repositories stop matching their old data.
	splitter = "DYNAMIC-1M-BUZHASH"

	// userName replaces the Windows account name in snapshot ownership, so that
	// backups run by the service and by an administrator share one history.
	userName = "shadowvault"
)

// Local says where this machine keeps its connection file and cache. The
// connection file holds the destination but never the repository password.
type Local struct {
	ConfigFile string
	CacheDir   string // empty for no cache
}

// Repo is an open repository.
type Repo struct {
	rep kopia.Repository
	dir string // holds temporary files; protected like the connection file

	// shadow makes a shadow copy; tests replace it to simulate failures.
	shadow func(ctx context.Context, path string) (shadowCopy, error)

	browsedMu sync.Mutex
	browsed   *imageFiles // the image that was looked into last
}

// shadowCopy is a vss.Shadow that tests can interfere with.
type shadowCopy struct {
	path     string
	warnings []string
	check    func() error
	close    func() error
}

func makeShadow(ctx context.Context, path string) (shadowCopy, error) {
	s, err := vss.Create(ctx, path)
	if err != nil {
		return shadowCopy{}, err
	}

	return shadowCopy{s.Path, s.Warnings, s.Check, s.Close}, nil
}

// Create initializes a new, encrypted repository and connects this machine to it.
func Create(ctx context.Context, dst SFTP, local Local, password string) error {
	return connect(ctx, dst, local, password, true)
}

// Connect connects this machine to an existing repository.
func Connect(ctx context.Context, dst SFTP, local Local, password string) error {
	return connect(ctx, dst, local, password, false)
}

func connect(ctx context.Context, dst SFTP, local Local, password string, create bool) error {
	if password == "" {
		return errors.New("repository password must not be empty")
	}

	// Kopia retries every connection failure with backoff, including a host key
	// mismatch. Checking first gives an immediate, specific error.
	if err := dst.Check(ctx); err != nil {
		return err
	}

	st, err := sftp.New(ctx, dst.options(), create)
	if err != nil {
		return fmt.Errorf("open destination: %w", err)
	}
	defer st.Close(ctx) //nolint:errcheck // Open makes its own connection.

	if create {
		if err := kopia.Initialize(ctx, st, &kopia.NewRepositoryOptions{
			ObjectFormat: format.ObjectFormat{Splitter: splitter},
		}, password); err != nil {
			return fmt.Errorf("create repository: %w", translate(err))
		}
	}

	if err := os.MkdirAll(filepath.Dir(local.ConfigFile), 0o700); err != nil {
		return err
	}

	host, err := os.Hostname()
	if err != nil {
		return err
	}

	cache := int64(contentCacheBytes)
	if local.CacheDir == "" {
		cache = 0
	}

	err = kopia.Connect(ctx, local.ConfigFile, st, password, &kopia.ConnectOptions{
		ClientOptions: kopia.ClientOptions{Hostname: strings.ToLower(host), Username: userName},
		CachingOptions: content.CachingOptions{
			CacheDirectory:         local.CacheDir,
			ContentCacheSizeBytes:  cache,
			MetadataCacheSizeBytes: cache,
		},
	})
	if err != nil {
		return fmt.Errorf("connect to repository: %w", translate(err))
	}

	if create {
		r, err := Open(ctx, local, password)
		if err != nil {
			return err
		}

		return errors.Join(r.setDefaults(ctx), r.Close(ctx))
	}

	return nil
}

// Open opens the repository this machine was connected to.
func Open(ctx context.Context, local Local, password string) (*Repo, error) {
	rep, err := kopia.Open(ctx, local.ConfigFile, password, &kopia.Options{})
	if err != nil {
		return nil, fmt.Errorf("open repository: %w", translate(err))
	}

	return &Repo{rep: rep, dir: filepath.Dir(local.ConfigFile), shadow: makeShadow}, nil
}

// OpenOnce opens a repository without setting it up on this computer. Nothing
// stays on its disk, and there is no cache.
func OpenOnce(ctx context.Context, dst SFTP, password string) (_ *Repo, err error) {
	dir, err := os.MkdirTemp("", "shadowvault-")
	if err != nil {
		return nil, err
	}

	// The connection file holds the SSH password or key.
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()

	local := Local{ConfigFile: filepath.Join(dir, "repo.config")}
	if err := Connect(ctx, dst, local, password); err != nil {
		return nil, err
	}

	return Open(ctx, local, password)
}

// OpenUncached is Open without the local cache, so that everything read comes
// from the server. Full verification needs this to be meaningful.
func OpenUncached(ctx context.Context, local Local, password string) (*Repo, error) {
	cfg, err := kopia.LoadConfigFromFile(local.ConfigFile)
	if err != nil {
		return nil, fmt.Errorf("open repository: %w", err)
	}

	cfg.Caching = &content.CachingOptions{}

	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}

	dir, err := os.MkdirTemp(filepath.Dir(local.ConfigFile), "uncached-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir) //nolint:errcheck // read only while opening

	temp := Local{ConfigFile: filepath.Join(dir, "repo.config")}
	if err := os.WriteFile(temp.ConfigFile, data, 0o600); err != nil {
		return nil, err
	}

	return Open(ctx, temp, password)
}

// refresh makes changes by other processes and computers visible. Without it an
// open repository keeps showing what it saw earlier.
func (r *Repo) refresh(ctx context.Context) error {
	if err := r.rep.Refresh(ctx); err != nil {
		return fmt.Errorf("read repository: %w", err)
	}

	return nil
}

// Close releases the repository.
func (r *Repo) Close(ctx context.Context) error {
	r.browsedMu.Lock()
	r.closeBrowsed()
	r.browsedMu.Unlock()

	return r.rep.Close(ctx)
}

func translate(err error) error {
	switch {
	case errors.Is(err, kopia.ErrInvalidPassword):
		return ErrWrongPassword
	case errors.Is(err, kopia.ErrAlreadyInitialized):
		return ErrAlreadyExists
	case errors.Is(err, kopia.ErrRepositoryNotInitialized):
		return ErrNotFound
	default:
		return err
	}
}
