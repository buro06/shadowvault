package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/restore"
	"github.com/kopia/kopia/snapshot/snapshotfs"

	"shadowvault/internal/ntfs"
)

// ErrTargetNotEmpty means the restore folder already has something in it.
var ErrTargetNotEmpty = errors.New("the restore folder must be empty or not exist yet")

// Snapshots lists every completed snapshot in the repository, oldest first.
func (r *Repo) Snapshots(ctx context.Context) ([]Snapshot, error) {
	mans, err := r.manifests(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]Snapshot, 0, len(mans))
	for _, m := range mans {
		out = append(out, toSnapshot(m))
	}

	return out, nil
}

// manifests returns completed snapshots, leaving out the checkpoints that Kopia
// saves during long uploads.
func (r *Repo) manifests(ctx context.Context) ([]*snapshot.Manifest, error) {
	if err := r.refresh(ctx); err != nil {
		return nil, err
	}

	ids, err := snapshot.ListSnapshotManifests(ctx, r.rep, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}

	all, err := snapshot.LoadSnapshots(ctx, r.rep, ids)
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}

	var done []*snapshot.Manifest

	for _, m := range snapshot.SortByTime(all, false) {
		if m.IncompleteReason == "" {
			done = append(done, m)
		}
	}

	return done, nil
}

// Refresh makes changes by others since the repository was opened visible.
func (r *Repo) Refresh(ctx context.Context) error { return r.rep.Refresh(ctx) }

// Item is a file or folder in a snapshot.
type Item struct {
	Name     string    `json:"name"`
	Folder   bool      `json:"folder,omitempty"`
	Size     int64     `json:"size"` // of the files in it, for a folder
	Modified time.Time `json:"modified"`
}

// List returns what is in a folder of a snapshot, folders first. For a snapshot
// of a single file, or if subpath is a file, it returns just that file. A system
// image holds a folder for each of its NTFS drives, such as "C:".
func (r *Repo) List(ctx context.Context, id, subpath string) ([]Item, error) {
	man, err := snapshot.LoadSnapshot(ctx, r.rep, manifest.ID(id))
	if err != nil {
		return nil, fmt.Errorf("load snapshot %s: %w", id, err)
	}

	if toSnapshot(man).Image {
		return r.listImage(ctx, man, subpath)
	}

	root, err := snapshotfs.SnapshotRoot(r.rep, man)
	if err != nil {
		return nil, err
	}

	e, err := child(ctx, root, dataEntry)
	if err != nil {
		return nil, fmt.Errorf("read snapshot %s: %w", id, err)
	}

	if e, _, err = find(ctx, e, subpath); err != nil {
		return nil, fmt.Errorf("find %s in snapshot: %w", subpath, err)
	}

	dir, ok := e.(fs.Directory)
	if !ok {
		name := e.Name()
		if subpath == "" {
			name = filepath.Base(man.Source.Path)
		}

		return []Item{{Name: name, Size: e.Size(), Modified: e.ModTime()}}, nil
	}

	entries, err := fs.GetAllEntries(ctx, dir)
	if err != nil {
		return nil, err
	}

	items := make([]Item, 0, len(entries))

	for _, e := range entries {
		i := Item{Name: e.Name(), Folder: e.IsDir(), Size: e.Size(), Modified: e.ModTime()}

		if d, ok := e.(fs.DirectoryWithSummary); ok {
			if sum, err := d.Summary(ctx); err == nil && sum != nil {
				i.Size = sum.TotalFileSize
			}
		}

		items = append(items, i)
	}

	sortItems(items)

	return items, nil
}

func sortItems(items []Item) {
	slices.SortFunc(items, func(a, b Item) int {
		if a.Folder != b.Folder {
			if a.Folder {
				return -1
			}

			return 1
		}

		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
}

// RestoreProgress is a running total.
type RestoreProgress struct {
	Files      int64 `json:"files"` // restored so far
	Bytes      int64 `json:"bytes"`
	TotalFiles int64 `json:"totalFiles"` // found so far, still growing at first
	TotalBytes int64 `json:"totalBytes"`
	// Checking means that all is written, and Bytes counts what was read back.
	Checking bool `json:"checking,omitempty"`
}

// Restore writes a snapshot, or the item at subpath within it, into the folder
// target, which must be empty or not exist. A folder's contents go directly
// into target; a single file keeps its name. The returned problems are items
// whose metadata could not be fully restored; a failure to restore any file's
// contents is an error. onProgress may be nil.
//
// For a system image without a subpath, target is instead a new virtual disk
// file. With one, problems include files that could not be restored at all.
func (r *Repo) Restore(ctx context.Context, id, subpath, target string, onProgress func(RestoreProgress)) ([]Problem, error) {
	ntfs.EnablePrivileges()

	target, err := filepath.Abs(target)
	if err != nil {
		return nil, err
	}

	man, err := snapshot.LoadSnapshot(ctx, r.rep, manifest.ID(id))
	if err != nil {
		return nil, fmt.Errorf("load snapshot %s: %w", id, err)
	}

	if toSnapshot(man).Image {
		if subpath != "" {
			return r.restoreImageFiles(ctx, man, subpath, target, onProgress)
		}

		return nil, r.restoreImage(ctx, man, target, onProgress)
	}

	root, err := snapshotfs.SnapshotRoot(r.rep, man)
	if err != nil {
		return nil, err
	}

	item, err := child(ctx, root, dataEntry)
	if err != nil {
		return nil, fmt.Errorf("read snapshot %s: %w", id, err)
	}

	item, base, err := find(ctx, item, subpath)
	if err != nil {
		return nil, fmt.Errorf("find %s in snapshot: %w", subpath, err)
	}

	existed, err := checkTarget(target)
	if err != nil {
		return nil, err
	}

	dst := target
	if _, isDir := item.(fs.Directory); !isDir {
		name := filepath.Base(base)
		if base == "" {
			name = filepath.Base(man.Source.Path)
		}

		if err := os.MkdirAll(target, 0o755); err != nil {
			return nil, err
		}

		dst, existed = filepath.Join(target, name), false
	}

	out := &restore.FilesystemOutput{
		TargetPath:           ntfs.LongPath(dst),
		OverwriteDirectories: true,
		SkipOwners:           true,
		// restoreMetadata sets these. Kopia knows only the read-only bit, and
		// fails the whole restore when setting times on a link to a folder.
		SkipPermissions: true,
		SkipTimes:       true,
	}
	if err := out.Init(ctx); err != nil {
		return nil, err
	}

	// The zero value of RestoreDirEntryAtDepth writes ".kopia-entry"
	// placeholders instead of file contents, and reports success.
	opts := restore.Options{RestoreDirEntryAtDepth: math.MaxInt32}

	if onProgress != nil {
		opts.ProgressCallback = func(_ context.Context, s restore.Stats) {
			onProgress(RestoreProgress{
				Files: int64(s.RestoredFileCount), Bytes: s.RestoredTotalFileSize,
				TotalFiles: int64(s.EnqueuedFileCount), TotalBytes: s.EnqueuedTotalFileSize,
			})
		}
	}

	cancel := make(chan struct{})
	opts.Cancel = cancel

	defer context.AfterFunc(ctx, func() { close(cancel) })()

	_, err = restore.Entry(ctx, r.rep, out, item, opts)
	if ctx.Err() != nil { // Kopia may call an interrupted restore a success
		return nil, ctx.Err()
	}

	if err != nil {
		return nil, fmt.Errorf("restore %s: %w", id, err)
	}

	problems, err := r.restoreMetadata(ctx, root, base, dst, existed, toSnapshot(man).ProblemCount > 0)
	if err != nil {
		return nil, fmt.Errorf("files were restored, but not their permissions and attributes: %w", err)
	}

	return problems, nil
}

func checkTarget(target string) (existed bool, err error) {
	entries, err := os.ReadDir(target)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	if len(entries) > 0 {
		return true, fmt.Errorf("%s: %w", target, ErrTargetNotEmpty)
	}

	return true, nil
}

// find walks to subpath, ignoring case unless an exact match exists. It returns
// the item and its path as recorded in the snapshot.
func find(ctx context.Context, e fs.Entry, subpath string) (fs.Entry, string, error) {
	found := ""

	for part := range strings.FieldsFuncSeq(subpath, func(c rune) bool { return c == '\\' || c == '/' }) {
		dir, ok := e.(fs.Directory)
		if !ok {
			return nil, "", fs.ErrEntryNotFound
		}

		next, err := dir.Child(ctx, part)
		if errors.Is(err, fs.ErrEntryNotFound) {
			var all []fs.Entry
			if all, err = fs.GetAllEntries(ctx, dir); err != nil {
				return nil, "", err
			}

			next, err = nil, fs.ErrEntryNotFound

			for _, c := range all {
				if strings.EqualFold(c.Name(), part) {
					next, err = c, nil
					break
				}
			}
		}

		if err != nil {
			return nil, "", err
		}

		e, found = next, filepath.Join(found, next.Name())
	}

	return e, found, nil
}

func (r *Repo) restoreMetadata(ctx context.Context, root fs.Entry, base, dst string, skipRoot, hadProblems bool) ([]Problem, error) {
	meta, err := child(ctx, root, metadataEntry)
	if err != nil {
		return nil, err
	}

	in, err := openEntry(ctx, meta)
	if err != nil {
		return nil, err
	}
	defer in.Close() //nolint:errcheck

	streams, err := child(ctx, root, streamsEntry)
	if err != nil {
		return nil, err
	}

	openStream := func(s ntfs.Stream) (io.ReadCloser, error) {
		e, err := child(ctx, streams, s.Key)
		if err != nil {
			return nil, err
		}

		return openEntry(ctx, e)
	}

	var problems []Problem

	dec := json.NewDecoder(in)

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		var rec ntfs.Record
		if err := dec.Decode(&rec); errors.Is(err, io.EOF) {
			return problems, nil
		} else if err != nil {
			return nil, err
		}

		rel, ok := within(rec.Path, base)
		if !ok || (rel == "" && skipRoot) {
			continue
		}

		if rel != "" && !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("unsafe path in snapshot: %q", rec.Path)
		}

		err := ntfs.Apply(filepath.Join(ntfs.LongPath(dst), rel), rec, openStream)

		// Items already reported as skipped by the backup cannot be here.
		if errors.Is(err, os.ErrNotExist) && hadProblems {
			continue
		}

		if err != nil {
			problems = append(problems, Problem{Path: rec.Path, Error: err.Error()})
		}
	}
}

// within returns path relative to base if it is base or inside it.
func within(path, base string) (string, bool) {
	if base == "" || path == base {
		return strings.TrimPrefix(path, base), true
	}

	return strings.CutPrefix(path, base+`\`)
}

func openEntry(ctx context.Context, e fs.Entry) (io.ReadCloser, error) {
	f, ok := e.(fs.File)
	if !ok {
		return nil, fmt.Errorf("%s is not a file", e.Name())
	}

	return f.Open(ctx)
}
