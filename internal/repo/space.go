package repo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	kopia "github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob/sftp"
	pkgsftp "github.com/pkg/sftp"
)

const (
	// minFree is left free on the server. Removing old snapshots has to write
	// too, so that a server without any space could not be cleaned up.
	minFree = 1 << 30
	// Below both of these, users are warned.
	lowShare = 10 // percent
	lowFree  = 50 << 30

	usageTimeout = 5 * time.Minute
	usageReaders = 16
)

// ErrNoSpace means that the server has no room for backups.
var ErrNoSpace = errors.New("the backup server is full")

// Space is the room on the server's file system, or in its quota for the folder
// if the server counts that. Total is 0 if the server does not tell.
type Space struct {
	Free  int64 `json:"free"`
	Total int64 `json:"total"`
}

func (s Space) full() bool { return s.Total > 0 && s.Free < minFree }

func (s Space) low() bool {
	return s.full() || s.Free < lowFree && s.Free < s.Total/100*lowShare
}

// Usage is what a repository takes up on its server.
type Usage struct {
	Space

	Stored int64 `json:"stored"` // by all computers that use the repository
	Low    bool  `json:"low"`    // the server is nearly full
}

// space asks for the free space. Kopia's own GetCapacity multiplies by the wrong
// block size, which on ZFS gives many times the real numbers.
func (s SFTP) space(c *pkgsftp.Client) (Space, error) {
	if _, ok := c.HasExtension("statvfs@openssh.com"); !ok {
		return Space{}, nil
	}

	st, err := c.StatVFS(s.Path)
	if errors.Is(err, pkgsftp.ErrSSHFxOpUnsupported) {
		return Space{}, nil
	}

	if err != nil {
		return Space{}, fmt.Errorf("read the server's free space: %w", err)
	}

	return Space{Free: int64(st.Bavail * st.Frsize), Total: int64(st.Blocks * st.Frsize)}, nil
}

// client logs in for a short task. The connection ends with ctx or the limit.
func (s SFTP) client(ctx context.Context, limit time.Duration) (_ *pkgsftp.Client, closeAll func(), err error) {
	conn, err := s.dial(ctx, limit)
	if err != nil {
		return nil, nil, err
	}

	stop := context.AfterFunc(ctx, func() { conn.Close() }) //nolint:errcheck

	c, err := pkgsftp.NewClient(conn)
	if err != nil {
		stop()
		conn.Close() //nolint:errcheck

		return nil, nil, err
	}

	return c, func() {
		stop()
		c.Close()    //nolint:errcheck
		conn.Close() //nolint:errcheck
	}, nil
}

// Usage measures the repository by listing its files, which needs no password.
func (s SFTP) Usage(ctx context.Context) (Usage, error) {
	c, done, err := s.client(ctx, usageTimeout)
	if err != nil {
		return Usage{}, err
	}
	defer done()

	var u Usage

	if u.Space, err = s.space(c); err != nil {
		return u, err
	}

	if u.Stored, err = folderSize(c, s.Path); err != nil {
		return u, fmt.Errorf("measure the repository: %w", err)
	}

	u.Low = u.low()

	return u, nil
}

// folderSize adds up all files. A repository has up to thousands of folders, so
// several are read at once. Hidden ones, such as a NAS's own snapshots, do not
// belong to it.
func folderSize(c *pkgsftp.Client, root string) (int64, error) {
	var (
		total atomic.Int64
		wg    sync.WaitGroup
		slots = make(chan struct{}, usageReaders)

		mu     sync.Mutex
		failed error
	)

	var visit func(dir string)

	visit = func(dir string) {
		slots <- struct{}{}
		entries, err := c.ReadDir(dir)
		<-slots

		// Cleaning up may remove a folder meanwhile.
		if err != nil && (dir == root || !errors.Is(err, fs.ErrNotExist)) {
			mu.Lock()
			failed = err
			mu.Unlock()
		}

		for _, e := range entries {
			switch {
			case e.Mode().IsRegular():
				total.Add(e.Size())
			case e.IsDir() && !strings.HasPrefix(e.Name(), "."):
				wg.Go(func() { visit(path.Join(dir, e.Name())) })
			}
		}
	}

	visit(root)
	wg.Wait()

	return total.Load(), failed
}

// checkSpace returns ErrNoSpace if the server is known to be full. Not finding
// out is no error: if the server cannot be reached, the backup itself says so.
func (r *Repo) checkSpace(ctx context.Context) error {
	direct, ok := r.rep.(kopia.DirectRepository)
	if !ok {
		return nil
	}

	o, ok := direct.BlobReader().ConnectionInfo().Config.(*sftp.Options)
	if !ok {
		return nil
	}

	dst := fromOptions(o)

	c, done, err := dst.client(ctx, dialTimeout)
	if err != nil {
		return nil
	}
	defer done()

	if s, err := dst.space(c); err == nil && s.full() {
		return fmt.Errorf("%w: only %.1f GB are free, and at least %d GB must be; free some space there, or keep fewer snapshots", ErrNoSpace, float64(s.Free)/(1<<30), minFree>>30)
	}

	return nil
}
