package repo

import (
	"cmp"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kopia/kopia/snapshot"

	"shadowvault/internal/image"
	"shadowvault/internal/ntfs"
	"shadowvault/internal/ntfsread"
)

const (
	imageBlock    = 1 << 20 // as imageSplitter cuts them
	cachedBlocks  = 64
	blocksAhead   = 4
	maxFetches    = 8
	restoreAtOnce = 8

	// Only reads this large are of a file's contents, and worth reading ahead for.
	largeRead = 512 << 10
)

// imageFiles gives access to the files in a system image, downloading only the
// blocks that this takes.
type imageFiles struct {
	id     string // of the snapshot
	saved  time.Time
	drives []*imageDrive
	cancel context.CancelFunc
}

// imageDrive is an NTFS partition in an image.
type imageDrive struct {
	name   string
	used   int64
	blocks *blockReader

	mu     sync.Mutex
	volume *ntfsread.Volume // nil until needed
}

func (r *Repo) openImageFiles(ctx context.Context, man *snapshot.Manifest) (*imageFiles, error) {
	layout, open, err := r.openImage(ctx, man)
	if err != nil {
		return nil, err
	}

	if err := layout.Validate(); err != nil {
		return nil, err
	}

	f := newImageFiles(ctx, layout, open)
	f.id, f.saved = string(man.ID), man.StartTime.ToTime()

	return f, nil
}

func newImageFiles(ctx context.Context, layout *image.Layout, open image.Opener) *imageFiles {
	ctx, cancel := context.WithCancel(ctx)
	f := &imageFiles{cancel: cancel}

	for i, p := range layout.Partitions {
		if p.FileSystem != "NTFS" {
			continue
		}

		name := strings.TrimSuffix(p.Drive, `\`)
		if len(name) != 2 { // none, or it was a folder of another drive
			name = fmt.Sprintf("Partition %d", i+1)
		}

		f.drives = append(f.drives, &imageDrive{name: name, used: p.Used, blocks: newBlockReader(ctx, p, i, open)})
	}

	return f
}

// Close ends downloads that are still going on.
func (f *imageFiles) Close() {
	f.cancel()

	for _, d := range f.drives {
		d.blocks.wg.Wait()
	}
}

func (d *imageDrive) open() (*ntfsread.Volume, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.volume == nil {
		v, err := ntfsread.Open(d.blocks)
		if err != nil {
			return nil, fmt.Errorf("open %s in the image: %w", d.name, err)
		}

		d.volume = v
	}

	return d.volume, nil
}

// found is what a path in an image leads to.
type found struct {
	drive *imageDrive
	path  string // with the names as they are in the image
	top   bool   // the drive itself
	entry ntfsread.Entry
	file  *ntfsread.File
}

// find walks to a path that starts with the name of a drive. Like Windows it
// ignores case, unless there is an exact match.
func (f *imageFiles) find(path string) (found, error) {
	parts := strings.FieldsFunc(path, func(c rune) bool { return c == '\\' || c == '/' })
	if len(parts) == 0 {
		return found{}, os.ErrNotExist
	}

	i := slices.IndexFunc(f.drives, func(d *imageDrive) bool { return strings.EqualFold(d.name, parts[0]) })
	if i < 0 {
		return found{}, fmt.Errorf("%s: %w; a path in a system image starts with a drive, such as C:", parts[0], os.ErrNotExist)
	}

	at := found{drive: f.drives[i], path: f.drives[i].name, top: true}

	v, err := at.drive.open()
	if err != nil {
		return found{}, err
	}

	if at.file, err = v.Root(); err != nil {
		return found{}, err
	}

	for _, part := range parts[1:] {
		if !at.file.Dir {
			return found{}, os.ErrNotExist
		}

		entries, err := at.file.Entries()
		if err != nil {
			return found{}, err
		}

		i := slices.IndexFunc(entries, func(e ntfsread.Entry) bool { return e.Name == part })
		if i < 0 {
			i = slices.IndexFunc(entries, func(e ntfsread.Entry) bool { return strings.EqualFold(e.Name, part) })
		}

		if i < 0 {
			return found{}, fmt.Errorf("%s: %w", part, os.ErrNotExist)
		}

		at.entry, at.top, at.path = entries[i], false, at.path+`\`+entries[i].Name

		if at.file, err = v.File(at.entry.Ref); err != nil {
			return found{}, err
		}
	}

	return at, nil
}

// list is Repo.List for an image, whose top level is its drives.
func (f *imageFiles) list(path string) ([]Item, error) {
	if strings.Trim(path, `\/`) == "" {
		items := make([]Item, 0, len(f.drives))
		for _, d := range f.drives {
			items = append(items, Item{Name: d.name, Folder: true, Size: d.used, Modified: f.saved})
		}

		return items, nil
	}

	at, err := f.find(path)
	if err != nil {
		return nil, fmt.Errorf("find %s in the image: %w", path, err)
	}

	item := func(e ntfsread.Entry) Item {
		return Item{Name: e.Name, Folder: e.Dir, Size: e.Size, Modified: e.Modified}
	}

	if !at.file.Dir {
		return []Item{item(at.entry)}, nil
	}

	entries, err := at.file.Entries()
	if err != nil {
		return nil, fmt.Errorf("read %s in the image: %w", path, err)
	}

	items := make([]Item, 0, len(entries))
	for _, e := range entries {
		items = append(items, item(e))
	}

	sortItems(items)

	return items, nil
}

// listImage keeps the image open, as the user is likely to look further.
func (r *Repo) listImage(ctx context.Context, man *snapshot.Manifest, path string) ([]Item, error) {
	r.browsedMu.Lock()
	defer r.browsedMu.Unlock()

	if r.browsed == nil || r.browsed.id != string(man.ID) {
		r.closeBrowsed()

		f, err := r.openImageFiles(ctx, man)
		if err != nil {
			return nil, err
		}

		r.browsed = f
	}

	return r.browsed.list(path)
}

func (r *Repo) closeBrowsed() {
	if r.browsed != nil {
		r.browsed.Close()
		r.browsed = nil
	}
}

// restoreImageFiles is Restore for a part of an image. Files that cannot be
// restored on their own are reported, unless it is the only one asked for.
func (r *Repo) restoreImageFiles(ctx context.Context, man *snapshot.Manifest, path, target string, onProgress func(RestoreProgress)) ([]Problem, error) {
	f, err := r.openImageFiles(ctx, man)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return f.restore(ctx, path, target, onProgress)
}

func (f *imageFiles) restore(ctx context.Context, path, target string, onProgress func(RestoreProgress)) ([]Problem, error) {
	at, err := f.find(path)
	if err != nil {
		return nil, fmt.Errorf("find %s in the image: %w", path, err)
	}

	existed, err := checkTarget(target)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(target, 0o755); err != nil {
		return nil, err
	}

	v, err := at.drive.open()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	w := &imageRestore{ctx: ctx, volume: v, onProgress: onProgress}

	link, err := at.file.IsLink()
	if err != nil {
		return nil, err
	}

	if !at.file.Dir || link {
		w.expect(at.entry.Size)

		if err := w.item(imageItem{at.entry, at.path, filepath.Join(target, at.entry.Name), strings.Count(at.path, `\`) == 1}); err != nil {
			return nil, fmt.Errorf("restore %s: %w", at.path, err)
		}

		return w.problems, nil
	}

	jobs := make(chan imageItem)

	var wg sync.WaitGroup

	for range restoreAtOnce {
		wg.Go(func() {
			for i := range jobs {
				w.try(i, cancel)
			}
		})
	}

	// The folder itself gets its permissions only if it was made here, and those
	// of a whole drive are not meant for a folder.
	if !existed && !at.top {
		w.folders = append(w.folders, imageItem{entry: at.entry, path: at.path, target: target})
	}

	w.walk(at.file, at.path, target, at.top, jobs, cancel)
	close(jobs)
	wg.Wait()

	// Last, because adding to a folder changes its time, and its permissions may
	// not allow it. What is inside comes before what it is in.
	for _, d := range slices.Backward(w.folders) {
		if ctx.Err() != nil {
			break
		}

		w.finish(d, cancel)
	}

	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}

	slices.SortFunc(w.problems, func(a, b Problem) int { return cmp.Compare(a.Path, b.Path) })

	return w.problems, nil
}

type imageItem struct {
	entry  ntfsread.Entry
	path   string // in the image
	target string
	top    bool // directly on a drive
}

type imageRestore struct {
	ctx        context.Context
	volume     *ntfsread.Volume
	onProgress func(RestoreProgress)
	folders    []imageItem // used by one goroutine only

	mu       sync.Mutex
	progress RestoreProgress
	problems []Problem
}

func (w *imageRestore) update(f func(*RestoreProgress)) {
	w.mu.Lock()
	defer w.mu.Unlock()

	f(&w.progress)

	if w.onProgress != nil {
		w.onProgress(w.progress)
	}
}

func (w *imageRestore) expect(size int64) {
	w.update(func(p *RestoreProgress) { p.TotalFiles++; p.TotalBytes += size })
}

func (w *imageRestore) problem(path string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.problems = append(w.problems, Problem{Path: path, Error: err.Error()})
}

// errWrite is a failure of the drive that is restored to.
type errWrite struct{ error }

func (e errWrite) Unwrap() error { return e.error }

// failed reports an item, or stops everything if the others would fail as well.
func (w *imageRestore) failed(path string, err error, stop context.CancelCauseFunc) {
	var (
		read  *ntfsread.ReadError
		write errWrite
	)

	if w.ctx.Err() != nil || errors.As(err, &read) || errors.As(err, &write) {
		stop(fmt.Errorf("restore %s: %w", path, err))
		return
	}

	w.problem(path, err)
}

func (w *imageRestore) walk(dir *ntfsread.File, path, target string, top bool, jobs chan<- imageItem, stop context.CancelCauseFunc) {
	entries, err := dir.Entries()
	if err != nil {
		w.failed(path, err, stop)
		return
	}

	for _, e := range entries {
		if w.ctx.Err() != nil {
			return
		}

		i := imageItem{entry: e, path: path + `\` + e.Name, target: filepath.Join(ntfs.LongPath(target), e.Name), top: top}

		if err := checkName(e.Name); err != nil {
			w.failed(i.path, err, stop)
			continue
		}

		if e.Dir {
			f, err := w.volume.File(e.Ref)
			if err != nil {
				w.failed(i.path, err, stop)
				continue
			}

			link, err := f.IsLink()
			if err != nil {
				w.failed(i.path, err, stop)
				continue
			}

			if !link {
				if err := os.Mkdir(i.target, 0o755); errors.Is(err, os.ErrExist) {
					w.failed(i.path, errSameName, stop)
				} else if err != nil {
					w.failed(i.path, errWrite{err}, stop)
				} else {
					w.folders = append(w.folders, i)
					w.walk(f, i.path, i.target, false, jobs, stop)
				}

				continue
			}
		}

		w.expect(e.Size)

		select {
		case jobs <- i:
		case <-w.ctx.Done():
			return
		}
	}
}

var errSameName = errors.New("another item has the same name except for its case")

// checkName refuses names that only programs from outside Windows can make. A
// path made with one could lead elsewhere.
func checkName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `\/:*?"<>|`) || strings.IndexFunc(name, func(c rune) bool { return c < ' ' }) >= 0 {
		return errors.New("Windows does not allow its name")
	}

	return nil
}

func (w *imageRestore) try(i imageItem, stop context.CancelCauseFunc) {
	if w.ctx.Err() != nil {
		return
	}

	if err := w.item(i); err != nil {
		w.failed(i.path, err, stop)
	}
}

// item restores a file or link. What is wrong with its metadata alone becomes a
// problem.
func (w *imageRestore) item(i imageItem) error {
	if err := checkName(i.entry.Name); err != nil {
		return err
	}

	if i.top && slices.ContainsFunc(image.MemoryFiles, func(n string) bool { return strings.EqualFold(n, i.entry.Name) }) {
		return errors.New("system images do not include its contents")
	}

	f, err := w.volume.File(i.entry.Ref)
	if err != nil {
		return err
	}

	link, err := f.IsLink()
	if err != nil {
		return err
	}

	if !link {
		if err := w.contents(f, i.target); err != nil {
			return err
		}
	}

	if err := w.metadata(f, i.target); err != nil {
		var read *ntfsread.ReadError
		if errors.As(err, &read) || link {
			return err
		}

		w.problem(i.path, err)
	}

	w.update(func(p *RestoreProgress) { p.Files++ })

	return nil
}

func (w *imageRestore) finish(i imageItem, stop context.CancelCauseFunc) {
	f, err := w.volume.File(i.entry.Ref)
	if err == nil {
		err = w.metadata(f, i.target)
	}

	if err != nil {
		w.failed(i.path, err, stop)
	}
}

func (w *imageRestore) metadata(f *ntfsread.File, target string) error {
	rec, err := f.Record()
	if err != nil {
		return err
	}

	return ntfs.Apply(target, rec, func(s ntfs.Stream) (io.ReadCloser, error) {
		in, err := f.OpenStream(s.Key)
		if err != nil {
			return nil, err
		}

		return io.NopCloser(io.NewSectionReader(in, 0, in.Size())), nil
	})
}

func (w *imageRestore) contents(f *ntfsread.File, target string) (err error) {
	in, err := f.Open()
	if err != nil {
		return err
	}

	out, err := os.OpenFile(ntfs.LongPath(target), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return errSameName
	}

	if err != nil {
		return errWrite{err}
	}

	defer func() {
		if e := out.Close(); e != nil && err == nil {
			err = errWrite{e}
		}

		if err != nil { // half a file is worse than none
			os.Remove(out.Name()) //nolint:errcheck
		}
	}()

	buf := make([]byte, min(imageBlock, max(in.Size(), 1)))

	for at := int64(0); at < in.Size(); {
		if w.ctx.Err() != nil {
			return context.Cause(w.ctx)
		}

		b := buf[:min(int64(len(buf)), in.Size()-at)]
		if n, err := in.ReadAt(b, at); n < len(b) {
			return cmp.Or(err, io.ErrUnexpectedEOF)
		}

		if _, err := out.Write(b); err != nil {
			return errWrite{err}
		}

		at += int64(len(b))
		w.update(func(p *RestoreProgress) { p.Bytes += int64(len(b)) })
	}

	return nil
}

// blockReader reads a partition of an image. It keeps the blocks used last, and
// fetches some more ahead when a large file is read.
type blockReader struct {
	ctx       context.Context
	partition int
	size      int64
	saved     map[int64]bool // segments
	open      image.Opener
	fetches   chan struct{} // limits how many run at once
	wg        sync.WaitGroup

	mu     sync.Mutex
	blocks map[int64]*list.Element // of *imageBlockData
	recent *list.List              // the one used last is in front
	ends   []int64                 // of the latest large reads
}

type imageBlockData struct {
	number int64
	ready  chan struct{} // closed once data or err is set
	data   []byte
	err    error
}

func newBlockReader(ctx context.Context, p image.Partition, partition int, open image.Opener) *blockReader {
	r := &blockReader{
		ctx: ctx, partition: partition, size: p.Size, saved: map[int64]bool{}, open: open,
		fetches: make(chan struct{}, maxFetches), blocks: map[int64]*list.Element{}, recent: list.New(),
	}

	for _, s := range p.Segments {
		r.saved[int64(s)] = true
	}

	return r
}

func (r *blockReader) ReadAt(b []byte, at int64) (int, error) {
	if at < 0 || at+int64(len(b)) > r.size {
		return 0, errors.New("outside of the partition")
	}

	r.readAhead(at, int64(len(b)))

	done := 0
	for done < len(b) {
		pos := at + int64(done)

		data, err := r.block(pos / imageBlock)
		if err != nil {
			return done, err
		}

		done += copy(b[done:], data[pos%imageBlock:])
	}

	return done, nil
}

// readAhead starts fetching what follows a large read that goes on where an
// earlier one ended.
func (r *blockReader) readAhead(at, length int64) {
	if length < largeRead {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	i := slices.Index(r.ends, at)
	if i < 0 {
		if r.ends = append(r.ends, at+length); len(r.ends) > 2*restoreAtOnce {
			r.ends = r.ends[1:]
		}

		return
	}

	r.ends[i] = at + length

	first := at / imageBlock
	for n := first; n <= first+blocksAhead && n*imageBlock < r.size && r.saved[n*imageBlock/image.SegmentSize]; n++ {
		if r.blocks[n] == nil {
			r.start(n)
		}
	}
}

func (r *blockReader) block(n int64) ([]byte, error) {
	r.mu.Lock()

	e, ok := r.blocks[n]
	if ok {
		r.recent.MoveToFront(e)
	} else {
		e = r.start(n)
	}

	r.mu.Unlock()

	d := e.Value.(*imageBlockData)
	<-d.ready

	return d.data, d.err
}

// start fetches a block in the background. r.mu must be held.
func (r *blockReader) start(n int64) *list.Element {
	d := &imageBlockData{number: n, ready: make(chan struct{})}
	e := r.recent.PushFront(d)
	r.blocks[n] = e

	for r.recent.Len() > cachedBlocks { // whoever waits for it still gets it
		old := r.recent.Remove(r.recent.Back()).(*imageBlockData)
		delete(r.blocks, old.number)
	}

	r.wg.Go(func() {
		r.fetches <- struct{}{}
		d.data, d.err = r.fetch(n)
		<-r.fetches

		if d.err != nil { // so that it is tried again
			r.mu.Lock()
			if r.blocks[n] == e {
				r.recent.Remove(e)
				delete(r.blocks, n)
			}
			r.mu.Unlock()
		}

		close(d.ready)
	})

	return e
}

func (r *blockReader) fetch(n int64) ([]byte, error) {
	if r.ctx.Err() != nil {
		return nil, context.Cause(r.ctx)
	}

	at := n * imageBlock

	segment := at / image.SegmentSize
	if !r.saved[segment] {
		return nil, errors.New("the image has no data there")
	}

	in, err := r.open(r.ctx, r.partition, int(segment))
	if err != nil {
		return nil, err
	}
	defer in.Close() //nolint:errcheck

	s, ok := in.(io.Seeker)
	if !ok {
		return nil, errors.New("the image can only be read from the start")
	}

	if _, err := s.Seek(at%image.SegmentSize, io.SeekStart); err != nil {
		return nil, err
	}

	data := make([]byte, min(imageBlock, r.size-at))
	if _, err := io.ReadFull(in, data); err != nil {
		return nil, fmt.Errorf("read the image: %w", err)
	}

	return data, nil
}
