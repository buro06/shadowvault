package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/virtualfs"
	kopia "github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/kopia/kopia/snapshot/upload"

	"shadowvault/internal/image"
)

// The root of a system image's snapshot holds these. Below diskEntry is a folder
// for each partition, numbered from 0, with a file for each segment that is in
// use. The names are part of the repository format.
const (
	layoutEntry = "image.json"
	diskEntry   = "disk"
)

// imageSplitter suits disks, on which data does not shift: a changed block then
// uploads only itself. Partitions are cut from their start, so clusters line up.
const imageSplitter = "FIXED-1M"

// ErrImage means that an operation for files was used on a system image.
var ErrImage = errors.New("this snapshot is a system image, which can only be restored as a whole")

func (r *Repo) backupSystem(ctx context.Context, onProgress func(Progress)) (Snapshot, error) {
	n, err := image.SystemDisk()
	if err != nil {
		return Snapshot{}, err
	}

	return r.backupImage(ctx, n, image.System, onProgress)
}

// backupImage saves a whole disk. Unlike a backup of files it saves everything
// or fails, as a disk with holes in it would be of no use.
func (r *Repo) backupImage(ctx context.Context, disk int, name string, onProgress func(Progress)) (Snapshot, error) {
	id, err := r.source(ctx, name)
	if err != nil {
		return Snapshot{}, err
	}

	// Only for its progress and list of problems.
	run := &backupRun{path: name, live: name, problems: map[string]string{}}

	report := onProgress
	if report != nil {
		report = func(p Progress) {
			p.Files = 0 // Kopia counts segments
			onProgress(p)
		}
	}

	stop := run.report(report)
	defer stop()

	src, err := image.Open(ctx, disk)
	if err != nil {
		return Snapshot{}, fmt.Errorf("back up %s: %w", name, err)
	}
	defer src.Close() //nolint:errcheck // Windows deletes the shadow copy soon

	root, err := imageRoot(src)
	if err != nil {
		return Snapshot{}, err
	}

	var man *snapshot.Manifest

	err = kopia.WriteSession(context.WithoutCancel(ctx), r.rep, kopia.WriteSessionOptions{
		Purpose:        "backup",
		FlushOnFailure: true,
		OnUpload:       func(n int64) { run.uploaded.Add(n) },
	}, func(wctx context.Context, w kopia.RepositoryWriter) error {
		man, err = uploadImage(ctx, wctx, w, run, src, root, id)
		return err
	})
	if err != nil {
		return Snapshot{}, fmt.Errorf("back up %s: %w", name, err)
	}

	s := toSnapshot(man)
	s.Uploaded = run.uploaded.Load()

	return s, nil
}

func uploadImage(ctx, wctx context.Context, w kopia.RepositoryWriter, run *backupRun, src *image.Source, root fs.Directory, id snapshot.SourceInfo) (*snapshot.Manifest, error) {
	pol, _, _, err := policy.GetEffectivePolicy(wctx, w, id)
	if err != nil {
		return nil, err
	}

	pol.SplitterPolicy.Algorithm = imageSplitter

	u := upload.NewUploader(w)
	u.Progress = run
	u.CheckpointInterval = checkpointInterval
	u.DisableIgnoreRules = true
	u.FailFast = true

	defer context.AfterFunc(ctx, u.Cancel)()

	man, err := u.Upload(wctx, root, policy.BuildTree(nil, pol), id)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// The likely cause of any error, so it goes first.
	if err := src.Check(); err != nil {
		return nil, err
	}

	if p := run.sortedProblems(); len(p) > 0 {
		return nil, fmt.Errorf("read %s: %s", p[0].Path, p[0].Error)
	}

	if err != nil {
		return nil, err
	}

	if man.IncompleteReason != "" {
		return nil, fmt.Errorf("incomplete: %s", man.IncompleteReason)
	}

	if s := man.RootEntry.DirSummary; s == nil || s.FatalErrorCount+s.IgnoredErrorCount > 0 {
		return nil, errors.New("some of the disk could not be read")
	}

	desc, err := json.Marshal(details{Image: true, Bytes: src.Layout.Used(), Notes: src.Notes})
	if err != nil {
		return nil, err
	}

	man.Description = string(desc)

	if _, err := snapshot.SaveSnapshot(wctx, w, man); err != nil {
		return nil, err
	}

	return man, nil
}

func imageRoot(src *image.Source) (fs.Directory, error) {
	layout, err := json.Marshal(src.Layout)
	if err != nil {
		return nil, err
	}

	now := time.Now()

	var partitions []fs.Entry

	for i, p := range src.Layout.Partitions {
		var segments []fs.Entry

		for _, s := range p.Segments {
			segments = append(segments, &virtualFile{
				name: strconv.Itoa(s), size: p.SegmentLen(s), now: now,
				open: func() io.ReadSeeker { return src.Segment(i, s) },
			})
		}

		partitions = append(partitions, virtualfs.NewStaticDirectory(strconv.Itoa(i), segments))
	}

	return virtualfs.NewStaticDirectory("root", []fs.Entry{
		virtualfs.NewStaticDirectory(diskEntry, partitions),
		&virtualFile{name: layoutEntry, size: int64(len(layout)), now: now, open: func() io.ReadSeeker { return bytes.NewReader(layout) }},
	}), nil
}

// virtualFile is a file for Kopia that does not exist as one. Its time is always
// new, so that Kopia does not take it for unchanged and skip reading it.
type virtualFile struct {
	name string
	size int64
	now  time.Time
	open func() io.ReadSeeker
}

func (f *virtualFile) Name() string                { return f.name }
func (f *virtualFile) IsDir() bool                 { return false }
func (f *virtualFile) Mode() os.FileMode           { return 0o600 }
func (f *virtualFile) ModTime() time.Time          { return f.now }
func (f *virtualFile) Size() int64                 { return f.size }
func (f *virtualFile) Sys() any                    { return nil }
func (f *virtualFile) Owner() fs.OwnerInfo         { return fs.OwnerInfo{} }
func (f *virtualFile) Device() fs.DeviceInfo       { return fs.DeviceInfo{} }
func (f *virtualFile) LocalFilesystemPath() string { return "" }
func (f *virtualFile) Close()                      {}

func (f *virtualFile) Open(context.Context) (fs.Reader, error) {
	return virtualReader{f.open(), f}, nil
}

type virtualReader struct {
	io.ReadSeeker
	file *virtualFile
}

func (virtualReader) Close() error               { return nil }
func (r virtualReader) Entry() (fs.Entry, error) { return r.file, nil }

// restoreImage writes a system image to a new virtual disk file.
func (r *Repo) restoreImage(ctx context.Context, man *snapshot.Manifest, target string, onProgress func(RestoreProgress)) error {
	if !strings.EqualFold(filepath.Ext(target), ".vhdx") {
		return errors.New("a system image is restored to a new virtual disk: give a file name ending in .vhdx")
	}

	if _, err := os.Lstat(target); err == nil {
		return fmt.Errorf("%s already exists", target)
	}

	layout, open, err := r.openImage(ctx, man)
	if err != nil {
		return err
	}

	// Windows would otherwise report a full drive only near the end. A tenth is
	// for the parts of the virtual disk's blocks that stay empty.
	need := layout.Used() + layout.Used()/10

	free, err := image.FreeSpace(filepath.Dir(target))
	if err != nil {
		return err
	}

	if free < need {
		return fmt.Errorf("not enough free space for %s: the image needs about %.1f GB, and %.1f GB are free", target, float64(need)/(1<<30), float64(free)/(1<<30))
	}

	disk, err := image.CreateVHDX(target, layout.Size, layout.SectorSize)
	if err != nil {
		return err
	}

	var done atomic.Int64

	total := layout.Saved()

	if err := layout.Restore(ctx, disk, disk.Size, true, open, func(n int64) {
		if n := done.Add(n); onProgress != nil {
			onProgress(RestoreProgress{Bytes: n, TotalBytes: total})
		}
	}); err != nil {
		return errors.Join(err, disk.Discard())
	}

	return disk.Close()
}

// RestoreToDisk replaces everything on a disk by a system image, and reads it
// back to compare. If it fails, no partitions are left on the disk.
func RestoreToDisk(ctx context.Context, layout *image.Layout, open image.Opener, disk *image.Target, onProgress func(RestoreProgress)) error {
	var (
		mu sync.Mutex
		p  = RestoreProgress{TotalBytes: layout.Saved()}
	)

	return disk.Restore(ctx, layout, open, func(checking bool, n int64) {
		mu.Lock()
		defer mu.Unlock()

		if checking != p.Checking {
			p.Checking, p.Bytes = checking, 0
		}

		p.Bytes += n
		onProgress(p)
	})
}

// OpenImage returns the layout of a system image, and access to its contents.
func (r *Repo) OpenImage(ctx context.Context, id string) (*image.Layout, image.Opener, error) {
	man, err := snapshot.LoadSnapshot(ctx, r.rep, manifest.ID(id))
	if err != nil {
		return nil, nil, fmt.Errorf("load snapshot %s: %w", id, err)
	}

	if !toSnapshot(man).Image {
		return nil, nil, fmt.Errorf("snapshot %s is not a system image", id)
	}

	return r.openImage(ctx, man)
}

// openImage reads what a system image consists of.
func (r *Repo) openImage(ctx context.Context, man *snapshot.Manifest) (*image.Layout, image.Opener, error) {
	root, err := snapshotfs.SnapshotRoot(r.rep, man)
	if err != nil {
		return nil, nil, err
	}

	e, err := child(ctx, root, layoutEntry)
	if err != nil {
		return nil, nil, fmt.Errorf("read image: %w", err)
	}

	in, err := openEntry(ctx, e)
	if err != nil {
		return nil, nil, fmt.Errorf("read image: %w", err)
	}
	defer in.Close() //nolint:errcheck

	var layout image.Layout
	if err := json.NewDecoder(in).Decode(&layout); err != nil {
		return nil, nil, fmt.Errorf("read image: %w", err)
	}

	disk, err := child(ctx, root, diskEntry)
	if err != nil {
		return nil, nil, fmt.Errorf("read image: %w", err)
	}

	// Looking each segment up by name would read its folder again every time.
	files := make([]map[string]fs.Entry, len(layout.Partitions))

	for i := range layout.Partitions {
		p, err := child(ctx, disk, strconv.Itoa(i))
		if err != nil {
			return nil, nil, fmt.Errorf("read image: partition %d: %w", i+1, err)
		}

		dir, ok := p.(fs.Directory)
		if !ok {
			return nil, nil, fmt.Errorf("read image: partition %d is not a folder", i+1)
		}

		all, err := fs.GetAllEntries(ctx, dir)
		if err != nil {
			return nil, nil, fmt.Errorf("read image: partition %d: %w", i+1, err)
		}

		files[i] = make(map[string]fs.Entry, len(all))
		for _, e := range all {
			files[i][e.Name()] = e
		}
	}

	return &layout, func(ctx context.Context, partition, segment int) (io.ReadCloser, error) {
		e, ok := files[partition][strconv.Itoa(segment)]
		if !ok {
			return nil, errors.New("missing from the snapshot")
		}

		return openEntry(ctx, e)
	}, nil
}
