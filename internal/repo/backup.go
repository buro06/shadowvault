package repo

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/localfs"
	"github.com/kopia/kopia/fs/virtualfs"
	kopia "github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/kopia/kopia/snapshot/upload"

	"shadowvault/internal/ntfs"
)

// Every snapshot's root is a folder holding these three entries. The metadata
// must be inside the tree: Kopia's garbage collection deletes anything that
// cannot be reached from a snapshot root. These names are part of the
// repository format.
const (
	dataEntry     = "data"          // the backed-up file or folder
	metadataEntry = "metadata.json" // one ntfs.Record per line, children before parents
	streamsEntry  = "streams"       // alternate data streams, named by Stream.Key
)

const (
	checkpointInterval = 10 * time.Minute // limits what a crash makes the next run repeat
	maxSavedProblems   = 100
	tempPrefix         = "metadata-"
)

// Snapshot describes one completed backup.
type Snapshot struct {
	ID         string
	Host       string
	Source     string
	Start, End time.Time
	Files      int64
	Bytes      int64
	// ProblemCount is how many items were not fully backed up. Problems lists
	// them; when read back from the repository it holds at most the first 100.
	ProblemCount int
	Problems     []Problem
	// Uploaded is the number of bytes this backup sent to the destination. It
	// is known only on the value returned by Backup.
	Uploaded int64
}

// Problem is an item that could not be fully backed up or restored.
type Problem struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// details is saved as JSON in the snapshot's description.
type details struct {
	Files        int64     `json:"files"`
	Bytes        int64     `json:"bytes"`
	ProblemCount int       `json:"problemCount,omitempty"`
	Problems     []Problem `json:"problems,omitempty"`
}

// Progress is a running total.
type Progress struct {
	Files    int64 // files finished, including unchanged ones
	Bytes    int64 // bytes in those files
	Uploaded int64 // bytes sent
}

// Backup saves a file or folder. Items that cannot be read are skipped and
// listed in the snapshot's Problems; Backup fails only if the source itself
// cannot be read or the snapshot cannot be saved. onProgress may be nil.
func (r *Repo) Backup(ctx context.Context, path string, onProgress func(Progress)) (Snapshot, error) {
	ntfs.EnablePrivileges()

	path, err := filepath.Abs(path)
	if err != nil {
		return Snapshot{}, err
	}

	src, err := r.source(ctx, path)
	if err != nil {
		return Snapshot{}, err
	}

	run := &backupRun{path: ntfs.LongPath(path), problems: map[string]string{}}

	stop := run.report(onProgress)
	defer stop()

	r.removeStaleTemp()

	temp, err := os.CreateTemp(r.dir, tempPrefix+"*")
	if err != nil {
		return Snapshot{}, err
	}

	// Deferred calls run in reverse: close, then remove. The file stays open
	// until then so that removeStaleTemp in another process cannot delete it.
	defer os.Remove(temp.Name()) //nolint:errcheck
	defer temp.Close()           //nolint:errcheck

	if err := run.captureMetadata(ctx, temp); err != nil {
		return Snapshot{}, fmt.Errorf("back up %s: %w", path, err)
	}

	root, err := run.root(temp.Name())
	if err != nil {
		return Snapshot{}, fmt.Errorf("back up %s: %w", path, err)
	}

	var man *snapshot.Manifest

	// FlushOnFailure keeps what an interrupted backup already uploaded, so the
	// next run does not send it again.
	err = kopia.WriteSession(context.WithoutCancel(ctx), r.rep, kopia.WriteSessionOptions{
		Purpose:        "backup",
		FlushOnFailure: true,
		OnUpload:       func(n int64) { run.uploaded.Add(n) },
	}, func(wctx context.Context, w kopia.RepositoryWriter) error {
		man, err = run.upload(ctx, wctx, w, root, src)
		return err
	})
	if err != nil {
		return Snapshot{}, fmt.Errorf("back up %s: %w", path, err)
	}

	s := toSnapshot(man)
	s.Problems = run.sortedProblems()
	s.Uploaded = run.uploaded.Load()

	return s, nil
}

// removeStaleTemp deletes files left by backups that were killed. Windows
// refuses to delete the files of backups that are still running.
func (r *Repo) removeStaleTemp() {
	stale, _ := filepath.Glob(filepath.Join(r.dir, tempPrefix+"*"))
	for _, f := range stale {
		os.Remove(f) //nolint:errcheck
	}
}

// source identifies path's history. Windows paths ignore case, so an existing
// history is reused even if the path is typed differently this time.
func (r *Repo) source(ctx context.Context, path string) (snapshot.SourceInfo, error) {
	opts := r.rep.ClientOptions()
	src := snapshot.SourceInfo{Host: opts.Hostname, UserName: opts.Username, Path: path}

	if err := r.refresh(ctx); err != nil {
		return src, err
	}

	known, err := snapshot.ListSources(ctx, r.rep)
	if err != nil {
		return src, fmt.Errorf("list sources: %w", err)
	}

	for _, k := range known {
		if k.Host == src.Host && k.UserName == src.UserName && strings.EqualFold(k.Path, path) {
			return k, nil
		}
	}

	return src, nil
}

type backupRun struct {
	upload.NullUploadProgress

	path    string // source, in long form
	streams []fs.Entry
	names   map[string]string // stream key -> path to show the user

	files, bytes, uploaded atomic.Int64

	mu       sync.Mutex
	problems map[string]string
}

func (b *backupRun) problem(rel string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Kopia and the metadata pass can both report an item; one entry is enough.
	b.problems[rel] = err.Error()
}

func (b *backupRun) sortedProblems() []Problem {
	b.mu.Lock()
	defer b.mu.Unlock()

	out := make([]Problem, 0, len(b.problems))
	for p, e := range b.problems {
		out = append(out, Problem{Path: p, Error: e})
	}

	slices.SortFunc(out, func(x, y Problem) int { return strings.Compare(x.Path, y.Path) })

	return out
}

// captureMetadata writes a record for every item under the source.
func (b *backupRun) captureMetadata(ctx context.Context, out io.Writer) error {
	buf := bufio.NewWriter(out)
	enc := json.NewEncoder(buf)
	b.names = map[string]string{}

	var walk func(rel string) error

	walk = func(rel string) error {
		if err := ctx.Err(); err != nil {
			return err
		}

		full := filepath.Join(b.path, rel)

		info, err := os.Lstat(full)
		if err != nil {
			if rel == "" {
				return err
			}

			b.problem(rel, err)

			return nil
		}

		capture := ntfs.Capture

		switch {
		case info.IsDir():
			entries, err := os.ReadDir(full)
			if err != nil {
				if rel == "" {
					return err
				}

				b.problem(rel, err)
			}

			for _, e := range entries {
				if err := walk(filepath.Join(rel, e.Name())); err != nil {
					return err
				}
			}
		case !info.Mode().IsRegular():
			capture = ntfs.CaptureLink
		}

		rec, err := capture(full)
		if err != nil {
			b.problem(rel, err)
			return nil
		}

		rec.Path = rel

		for i := range rec.Streams {
			b.addStream(full, rel, &rec.Streams[i])
		}

		return enc.Encode(rec)
	}

	if err := walk(""); err != nil {
		return err
	}

	return buf.Flush()
}

func (b *backupRun) addStream(full, rel string, s *ntfs.Stream) {
	name := strings.TrimSuffix(s.Name, ":$DATA")
	sum := sha256.Sum256([]byte(rel + s.Name))
	s.Key = hex.EncodeToString(sum[:])
	b.names[s.Key] = rel + name
	b.streams = append(b.streams, &streamFile{key: s.Key, path: full, stream: s.Name, now: time.Now()})
}

func (b *backupRun) root(metadataFile string) (fs.Directory, error) {
	data, err := localfs.NewEntry(b.path)
	if err != nil {
		return nil, err
	}

	if data, err = rename(data, dataEntry); err != nil {
		return nil, err
	}

	meta, err := localfs.NewEntry(metadataFile)
	if err != nil {
		return nil, err
	}

	if meta, err = rename(meta, metadataEntry); err != nil {
		return nil, err
	}

	return virtualfs.NewStaticDirectory("root", []fs.Entry{
		data, meta, virtualfs.NewStaticDirectory(streamsEntry, b.streams),
	}), nil
}

func (b *backupRun) upload(ctx, wctx context.Context, w kopia.RepositoryWriter, root fs.Directory, src snapshot.SourceInfo) (*snapshot.Manifest, error) {
	previous, err := snapshot.FindPreviousManifests(wctx, w, src, nil)
	if err != nil {
		return nil, err
	}

	tree, err := policy.TreeForSource(wctx, w, src)
	if err != nil {
		return nil, err
	}

	u := upload.NewUploader(w)
	u.Progress = b
	u.CheckpointInterval = checkpointInterval
	// Otherwise a .kopiaignore file would silently leave files out.
	u.DisableIgnoreRules = true

	defer context.AfterFunc(ctx, u.Cancel)()

	man, err := u.Upload(wctx, root, tree, src, previous...)
	if err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if man.IncompleteReason != "" {
		return nil, fmt.Errorf("incomplete: %s", man.IncompleteReason)
	}

	b.mu.Lock()
	rootProblem := b.problems[""]
	b.mu.Unlock()

	entry, err := snapshotfs.SnapshotRoot(w, man)
	if err != nil {
		return nil, err
	}

	data, err := child(wctx, entry, dataEntry)
	if errors.Is(err, fs.ErrEntryNotFound) {
		return nil, fmt.Errorf("the source could not be read: %s", rootProblem)
	}

	if err != nil {
		return nil, err
	}

	// Without this file the snapshot could not be restored faithfully.
	if _, err := child(wctx, entry, metadataEntry); err != nil {
		return nil, fmt.Errorf("save metadata: %w", err)
	}

	d := details{Files: 1, Bytes: data.Size(), Problems: b.sortedProblems()}
	if dir, ok := data.(fs.DirectoryWithSummary); ok {
		sum, err := dir.Summary(wctx)
		if err != nil {
			return nil, err
		}

		d.Files, d.Bytes = sum.TotalFileCount, sum.TotalFileSize
	}

	d.ProblemCount = len(d.Problems)
	d.Problems = d.Problems[:min(len(d.Problems), maxSavedProblems)]

	desc, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}

	man.Description = string(desc)

	if _, err := snapshot.SaveSnapshot(wctx, w, man); err != nil {
		return nil, err
	}

	return man, nil
}

// report calls f about once a second until the returned function is called.
func (b *backupRun) report(f func(Progress)) (stop func()) {
	if f == nil {
		return func() {}
	}

	done := make(chan struct{})

	var wg sync.WaitGroup

	wg.Go(func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()

		for {
			select {
			case <-t.C:
				f(Progress{Files: b.files.Load(), Bytes: b.bytes.Load(), Uploaded: b.uploaded.Load()})
			case <-done:
				return
			}
		}
	})

	return func() { close(done); wg.Wait() }
}

// CachedFile implements upload.Progress.
func (b *backupRun) CachedFile(_ string, size int64) { b.bytes.Add(size) }

// HashedBytes implements upload.Progress.
func (b *backupRun) HashedBytes(n int64) { b.bytes.Add(n) }

// FinishedFile implements upload.Progress.
func (b *backupRun) FinishedFile(string, error) { b.files.Add(1) }

// Error implements upload.Progress.
func (b *backupRun) Error(path string, err error, _ bool) {
	top, rest, _ := strings.Cut(filepath.ToSlash(path), "/")
	rel := filepath.FromSlash(rest)

	switch top {
	case dataEntry:
	case streamsEntry:
		rel = b.names[rest]
	default:
		rel = path
	}

	b.problem(rel, err)
}

func toSnapshot(m *snapshot.Manifest) Snapshot {
	var d details

	json.Unmarshal([]byte(m.Description), &d) //nolint:errcheck // counts are informational

	return Snapshot{
		ID:           string(m.ID),
		Host:         m.Source.Host,
		Source:       m.Source.Path,
		Start:        m.StartTime.ToTime(),
		End:          m.EndTime.ToTime(),
		Files:        d.Files,
		Bytes:        d.Bytes,
		ProblemCount: d.ProblemCount,
		Problems:     d.Problems,
	}
}

func child(ctx context.Context, e fs.Entry, name string) (fs.Entry, error) {
	dir, ok := e.(fs.Directory)
	if !ok {
		return nil, fs.ErrEntryNotFound
	}

	return dir.Child(ctx, name)
}

type (
	namedDir struct {
		fs.Directory
		name string
	}
	namedFile struct {
		fs.File
		name string
	}
	namedLink struct {
		fs.Symlink
		name string
	}
)

func (n namedDir) Name() string  { return n.name }
func (n namedFile) Name() string { return n.name }
func (n namedLink) Name() string { return n.name }

func rename(e fs.Entry, name string) (fs.Entry, error) {
	switch e := e.(type) {
	case fs.Directory:
		return namedDir{e, name}, nil
	case fs.File:
		return namedFile{e, name}, nil
	case fs.Symlink:
		return namedLink{e, name}, nil
	default:
		return nil, errors.New("not a file or folder")
	}
}

// streamFile is an alternate data stream as a Kopia fs.StreamingFile. Its
// modification time is always new, so Kopia never assumes it is unchanged.
type streamFile struct {
	key, path, stream string
	now               time.Time
}

func (s *streamFile) Name() string                { return s.key }
func (s *streamFile) Size() int64                 { return 0 }
func (s *streamFile) Mode() iofs.FileMode         { return 0o600 }
func (s *streamFile) ModTime() time.Time          { return s.now }
func (s *streamFile) IsDir() bool                 { return false }
func (s *streamFile) Sys() any                    { return nil }
func (s *streamFile) Owner() fs.OwnerInfo         { return fs.OwnerInfo{} }
func (s *streamFile) Device() fs.DeviceInfo       { return fs.DeviceInfo{} }
func (s *streamFile) LocalFilesystemPath() string { return "" }
func (s *streamFile) Close()                      {}

func (s *streamFile) GetReader(context.Context) (io.ReadCloser, error) {
	return ntfs.OpenStream(s.path, s.stream)
}
