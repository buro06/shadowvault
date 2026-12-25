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
	"strings"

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

// Restore writes a snapshot, or the item at subpath within it, into the folder
// target, which must be empty or not exist. A folder's contents go directly
// into target; a single file keeps its name. The returned problems are items
// whose metadata could not be fully restored; a failure to restore any file's
// contents is an error.
func (r *Repo) Restore(ctx context.Context, id, subpath, target string) ([]Problem, error) {
	ntfs.EnablePrivileges()

	target, err := filepath.Abs(target)
	if err != nil {
		return nil, err
	}

	man, err := snapshot.LoadSnapshot(ctx, r.rep, manifest.ID(id))
	if err != nil {
		return nil, fmt.Errorf("load snapshot %s: %w", id, err)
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
	if _, err := restore.Entry(ctx, r.rep, out, item, opts); err != nil {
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
