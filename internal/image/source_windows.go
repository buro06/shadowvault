package image

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"shadowvault/internal/vss"
)

const (
	ioctlDiskGeometry  = 0x700A0
	ioctlVolumeExtents = 0x560000
	fsctlExtendedIO    = 0x90083
	fsctlNTFSData      = 0x90064
	fsctlVolumeBitmap  = 0x9006F
)

// ErrNoShadow means that a drive in use gave no shadow copy, without which an
// image of it would be inconsistent.
var ErrNoShadow = errors.New("no shadow copy")

// Source is a disk prepared for reading.
type Source struct {
	Layout Layout
	// Notes are remarks for the user.
	Notes []string

	disk    windows.Handle
	readers []*volumeReader
	shadow  *vss.Shadow
}

// volumeReader reads a partition. Free space reads as zeros.
type volumeReader struct {
	h       windows.Handle
	shadow  string // device, if read from a shadow copy
	base    int64  // of the partition within h
	cluster int64  // 0 if everything counts as used
	bitmap  []byte // of used clusters
	count   int64  // of clusters in the bitmap; what follows them counts as used

	locked bool
	copy   map[int64][]byte // if not nil, the blocks that are not zero, by offset
}

// SystemDisk returns the number of the disk that holds Windows.
func SystemDisk() (int, error) {
	dir, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return 0, err
	}

	disk, _, err := volumePlace(`\\.\` + dir[:2])
	if err != nil {
		return 0, fmt.Errorf("find the disk of %s: %w", dir[:2], err)
	}

	return disk, nil
}

// Open prepares a disk for reading. Drives in use are read from a shadow copy.
// Partitions without a drive letter are FAT32 or too full for a shadow copy, and
// are read directly. NTFS ones, such as for recovery, are locked meanwhile, since
// Windows writes to them now and then. It does not allow that for the EFI one,
// which is copied to memory instead, at a moment when nothing is being written.
func Open(ctx context.Context, number int) (_ *Source, err error) {
	name := fmt.Sprintf(`\\.\PhysicalDrive%d`, number)

	s := &Source{}
	if s.disk, err = open(name, windows.GENERIC_READ); err != nil {
		return nil, fmt.Errorf("open disk %d: %w", number, err)
	}

	defer func() {
		if err != nil {
			s.Close() //nolint:errcheck
		}
	}()

	size, sector, err := geometry(s.disk)
	if err != nil {
		return nil, fmt.Errorf("disk %d: %w", number, err)
	}

	l, err := parseLayout(handleIO(s.disk), size, sector)
	if err != nil {
		return nil, fmt.Errorf("disk %d: %w", number, err)
	}

	if len(l.Partitions) == 0 {
		return nil, fmt.Errorf("disk %d has no partitions", number)
	}

	s.Layout = *l

	volumes, err := volumesOf(number)
	if err != nil {
		return nil, err
	}

	boot := false

	var shadowed []int // partitions

	for i := range s.Layout.Partitions {
		p := &s.Layout.Partitions[i]
		boot = boot || p.Boot

		v, ok := volumes[p.Offset]
		if !ok { // reserved by Windows, or of another system
			s.readers = append(s.readers, &volumeReader{h: s.disk, base: p.Offset})
			continue
		}

		p.FileSystem, p.Drive = v.fileSystem, v.drive
		r := &volumeReader{}
		s.readers = append(s.readers, r)

		if v.drive != "" && (v.fileSystem == "NTFS" || v.fileSystem == "ReFS") {
			shadowed = append(shadowed, i)
			continue
		}

		if r.h, err = open(strings.TrimSuffix(v.name, `\`), windows.GENERIC_READ|windows.GENERIC_WRITE); err != nil {
			return nil, fmt.Errorf("open partition %d: %w", i+1, err)
		}

		switch {
		case v.drive == "" && v.fileSystem != "NTFS":
			if err := r.copyToMemory(ctx, p.Size); err != nil {
				return nil, fmt.Errorf("partition %d: %w", i+1, err)
			}
		case v.drive != "":
			s.Notes = append(s.Notes, fmt.Sprintf("%s (%s) does not support shadow copies, and was read while in use", v.drive, v.fileSystem))
		}
	}

	if !boot {
		s.Notes = append(s.Notes, "a computer cannot start from this disk alone: it has no boot partition")
	}

	if err := s.openShadows(ctx, shadowed, volumes); err != nil {
		return nil, err
	}

	for i, r := range s.readers {
		p := s.Layout.Partitions[i]
		if p.FileSystem == "NTFS" && p.Drive == "" && !r.lock(ctx) {
			s.Notes = append(s.Notes, fmt.Sprintf("partition %d was read while in use", i+1))
		}

		if err := s.findUsed(ctx, &s.Layout.Partitions[i], r); err != nil {
			return nil, fmt.Errorf("partition %d: %w", i+1, err)
		}
	}

	return s, nil
}

func (s *Source) openShadows(ctx context.Context, partitions []int, volumes map[int64]volume) (err error) {
	if len(partitions) == 0 {
		return nil
	}

	names := make([]string, len(partitions))
	for i, p := range partitions {
		names[i] = volumes[s.Layout.Partitions[p].Offset].name
	}

	if s.shadow, err = vss.CreateForImage(ctx, names); err != nil {
		return fmt.Errorf("%w: %w", ErrNoShadow, err)
	}

	s.Notes = append(s.Notes, s.shadow.Warnings...)

	for i, p := range partitions {
		s.readers[p].shadow = s.shadow.Devices[i]

		if s.readers[p].h, err = open(s.shadow.Devices[i], windows.GENERIC_READ); err != nil {
			return fmt.Errorf("open shadow copy of %s: %w", s.Layout.Partitions[p].Drive, err)
		}
	}

	return nil
}

// MemoryFiles hold contents of memory, which Windows recreates. Images include
// these files, but not what is in them.
var MemoryFiles = []string{"pagefile.sys", "swapfile.sys", "hiberfil.sys"}

// findUsed fills in p.Used and p.Segments, and what r needs to know free space.
func (s *Source) findUsed(ctx context.Context, p *Partition, r *volumeReader) error {
	if r.h != s.disk {
		// Allows reading the last sector, past the end of the file system.
		control(r.h, fsctlExtendedIO, nil, nil) //nolint:errcheck
	}

	// Of other file systems, everything is saved. Only NTFS is known to number
	// its clusters from the start of the partition. Of a locked one, Windows does
	// not tell which are used.
	if p.FileSystem == "NTFS" && !r.locked {
		if err := r.loadBitmap(); err != nil {
			return fmt.Errorf("find used space: %w", err)
		}

		if r.shadow != "" {
			for _, f := range MemoryFiles {
				r.exclude(r.shadow + `\` + f)
			}
		}
	}

	p.Used = p.Size
	if r.cluster > 0 {
		if r.count*r.cluster > p.Size {
			return errors.New("the file system is larger than its partition")
		}

		p.Used -= r.count * r.cluster
		for _, b := range r.bitmap {
			p.Used += int64(bits.OnesCount8(b)) * r.cluster
		}
	}

	for i := 0; int64(i)*SegmentSize < p.Size; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if from := int64(i) * SegmentSize; r.used(from, from+p.SegmentLen(i)) {
			p.Segments = append(p.Segments, i)
		}
	}

	return nil
}

const (
	maxInMemory = 1 << 30
	settleTime  = 2 * time.Second
	settleTries = 30
)

// copyToMemory reads a partition until two reads in a row give the same. Windows
// writes the boot configuration on the EFI partition in short bursts, one of
// which follows every shadow copy.
func (r *volumeReader) copyToMemory(ctx context.Context, size int64) error {
	blocks, buf := map[int64][]byte{}, make([]byte, blockSize)

	for range settleTries {
		windows.FlushFileBuffers(r.h) //nolint:errcheck // only makes it settle sooner

		changed, total := false, int64(0)

		for at := int64(0); at < size; at += blockSize {
			b := buf[:min(blockSize, size-at)]
			if _, err := handleIO(r.h).ReadAt(b, at); err != nil {
				return err
			}

			switch old, ok := blocks[at]; {
			case ok && bytes.Equal(old, b):
			case !ok && allZero(b):
				continue
			case allZero(b):
				changed = true
				delete(blocks, at)

				continue
			default:
				changed = true
				blocks[at] = bytes.Clone(b)
			}

			if total += int64(len(b)); total > maxInMemory {
				return errors.New("a partition without a drive letter is too large to save; give it a drive letter")
			}
		}

		if !changed {
			r.copy = blocks
			return nil
		}

		select {
		case <-time.After(settleTime):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return errors.New("it keeps changing")
}

// lock stops everything else from using the volume until its handle is closed,
// which Windows also does if this process dies.
func (r *volumeReader) lock(ctx context.Context) bool {
	const fsctlLockVolume = 0x90018

	for range 10 {
		if _, err := control(r.h, fsctlLockVolume, nil, nil); err == nil {
			r.locked = true
			return true
		}

		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return false
		}
	}

	return false
}

func (r *volumeReader) loadBitmap() error {
	data := make([]byte, 256)
	if _, err := control(r.h, fsctlNTFSData, nil, data); err != nil {
		return err
	}

	r.count = int64(binary.LittleEndian.Uint64(data[16:]))
	r.cluster = int64(binary.LittleEndian.Uint32(data[44:]))

	if r.count <= 0 || r.cluster < 512 {
		return errors.New("Windows gave no cluster size")
	}

	out := make([]byte, 16+(r.count+7)/8)
	if n, err := control(r.h, fsctlVolumeBitmap, make([]byte, 8), out); err != nil {
		return err
	} else if n < len(out) || int64(binary.LittleEndian.Uint64(out[8:])) < r.count {
		return errors.New("Windows gave an incomplete list of used space")
	}

	r.bitmap = out[16:]

	// Bits after the last cluster mean nothing.
	for c := r.count; c < int64(len(r.bitmap))*8; c++ {
		r.bitmap[c/8] &^= 1 << (c % 8)
	}

	return nil
}

// exclude treats the space of a file as free. If that fails it is just saved.
func (r *volumeReader) exclude(name string) {
	h, err := open(name, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	le := binary.LittleEndian
	in, out := make([]byte, 8), make([]byte, 64<<10)

	for {
		n, err := control(h, windows.FSCTL_GET_RETRIEVAL_POINTERS, in, out)
		more := errors.Is(err, windows.ERROR_MORE_DATA)

		if err != nil && !more || n < 16 {
			return
		}

		at := int64(le.Uint64(out[8:]))

		for i := range int(le.Uint32(out)) {
			e := out[16+16*i:]
			next, from := int64(le.Uint64(e)), int64(le.Uint64(e[8:]))

			for c := from; from >= 0 && c < from+next-at && c < r.count; c++ {
				r.bitmap[c/8] &^= 1 << (c % 8)
			}

			at = next
		}

		if !more {
			return
		}

		le.PutUint64(in, uint64(at))
	}
}

func (r *volumeReader) usedCluster(c int64) bool {
	return c >= r.count || r.bitmap[c/8]&(1<<(c%8)) != 0
}

// used reports whether there is data between two offsets.
func (r *volumeReader) used(from, to int64) bool {
	if r.cluster == 0 {
		return true
	}

	for c := from / r.cluster; c*r.cluster < to; c++ {
		if c%8 == 0 && c+8 <= r.count && r.bitmap[c/8] == 0 {
			c += 7
			continue
		}

		if r.usedCluster(c) {
			return true
		}
	}

	return false
}

// ReadAt reads one block, which starts at a multiple of blockSize.
func (r *volumeReader) ReadAt(b []byte, at int64) (int, error) {
	if r.copy != nil {
		clear(b[copy(b, r.copy[at]):])
		return len(b), nil
	}

	if !r.used(at, at+int64(len(b))) {
		clear(b)
		return len(b), nil
	}

	if n, err := handleIO(r.h).ReadAt(b, r.base+at); err != nil {
		return n, err
	}

	if r.cluster == 0 {
		return len(b), nil
	}

	// Free space holds remains of deleted files. Leaving them out saves room,
	// and keeps unchanged blocks the same.
	end := at + int64(len(b))
	for c := at / r.cluster; c*r.cluster < end; c++ {
		if !r.usedCluster(c) {
			clear(b[max(0, c*r.cluster-at) : min(end, (c+1)*r.cluster)-at])
		}
	}

	return len(b), nil
}

// Segment returns the contents of a segment.
func (s *Source) Segment(partition, segment int) io.ReadSeeker {
	p := s.Layout.Partitions[partition]

	return &segmentReader{r: s.readers[partition], start: int64(segment) * SegmentSize, size: p.SegmentLen(segment), at: -1}
}

type segmentReader struct {
	r           io.ReaderAt
	start, size int64
	pos         int64
	block       []byte
	at          int64 // position of block in the segment, or -1
}

func (s *segmentReader) Read(b []byte) (int, error) {
	if s.pos >= s.size {
		return 0, io.EOF
	}

	if at := s.pos / blockSize * blockSize; at != s.at {
		if s.block == nil {
			s.block = make([]byte, blockSize)
		}

		s.at, s.block = -1, s.block[:min(blockSize, s.size-at)]
		if _, err := s.r.ReadAt(s.block, s.start+at); err != nil {
			return 0, err
		}

		s.at = at
	}

	n := copy(b, s.block[s.pos-s.at:])
	s.pos += int64(n)

	return n, nil
}

func (s *segmentReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += s.pos
	case io.SeekEnd:
		offset += s.size
	}

	if offset < 0 {
		return 0, errors.New("negative position")
	}

	s.pos = offset

	return offset, nil
}

// Check reports an error if the shadow copy was lost, in which case some of what
// was read may be wrong.
func (s *Source) Check() error {
	if s.shadow == nil {
		return nil
	}

	return s.shadow.Check()
}

// Close releases the disk and deletes the shadow copy.
func (s *Source) Close() error {
	for _, r := range s.readers {
		if r.h != s.disk && r.h != 0 {
			windows.CloseHandle(r.h) //nolint:errcheck
		}
	}

	s.readers = nil
	windows.CloseHandle(s.disk) //nolint:errcheck

	if s.shadow == nil {
		return nil
	}

	return s.shadow.Close()
}

type volume struct{ name, fileSystem, drive string }

// volumesOf returns the volumes on a disk by offset.
func volumesOf(disk int) (map[int64]volume, error) {
	out := map[int64]volume{}
	buf := make([]uint16, windows.MAX_PATH)

	find, err := windows.FindFirstVolume(&buf[0], uint32(len(buf)))
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	defer windows.FindVolumeClose(find) //nolint:errcheck

	for {
		name := windows.UTF16ToString(buf)

		d, offset, err := volumePlace(strings.TrimSuffix(name, `\`))
		if d == disk && err != nil {
			return nil, err
		}

		if err == nil && d == disk {
			out[offset] = describe(name)
		}

		if err := windows.FindNextVolume(find, &buf[0], uint32(len(buf))); errors.Is(err, windows.ERROR_NO_MORE_FILES) {
			return out, nil
		} else if err != nil {
			return nil, fmt.Errorf("list volumes: %w", err)
		}
	}
}

func describe(name string) volume {
	v := volume{name: name}
	p, _ := windows.UTF16PtrFromString(name) //nolint:errcheck // comes from Windows
	buf := make([]uint16, 4096)

	if windows.GetVolumeInformation(p, nil, 0, nil, nil, nil, &buf[0], uint32(len(buf))) == nil {
		v.fileSystem = windows.UTF16ToString(buf)
	}

	var n uint32

	clear(buf)

	if windows.GetVolumePathNamesForVolumeName(p, &buf[0], uint32(len(buf)), &n) == nil {
		v.drive = windows.UTF16ToString(buf)
	}

	return v
}

// volumePlace returns the disk and offset of a volume. disk is -1 if unknown.
func volumePlace(name string) (disk int, offset int64, err error) {
	h, err := open(name, 0)
	if err != nil {
		return -1, 0, err
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	out := make([]byte, 8+24*32)
	if _, err := control(h, ioctlVolumeExtents, nil, out); err != nil {
		return -1, 0, err // such as a CD drive
	}

	disk, offset = int(binary.LittleEndian.Uint32(out[8:])), int64(binary.LittleEndian.Uint64(out[16:]))

	if binary.LittleEndian.Uint32(out) != 1 {
		return disk, offset, errors.New("drives that span several disks are not supported")
	}

	return disk, offset, nil
}

func geometry(disk windows.Handle) (size int64, sector int, err error) {
	out := make([]byte, 256)
	if _, err := control(disk, ioctlDiskGeometry, nil, out); err != nil {
		return 0, 0, err
	}

	return int64(binary.LittleEndian.Uint64(out[24:])), int(binary.LittleEndian.Uint32(out[20:])), nil
}

func open(name string, access uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}

	h, err := windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0, &os.PathError{Op: "open", Path: name, Err: err}
	}

	return h, nil
}

func control(h windows.Handle, code uint32, in, out []byte) (int, error) {
	var n uint32

	err := windows.DeviceIoControl(h, code, unsafe.SliceData(in), uint32(len(in)), unsafe.SliceData(out), uint32(len(out)), &n, nil)

	return int(n), err
}

// handleIO reads and writes at offsets, in whole sectors.
type handleIO windows.Handle

func (h handleIO) ReadAt(b []byte, at int64) (int, error) {
	return h.move(b, at, windows.ReadFile, io.ErrUnexpectedEOF)
}

func (h handleIO) WriteAt(b []byte, at int64) (int, error) {
	return h.move(b, at, windows.WriteFile, io.ErrShortWrite)
}

func (h handleIO) move(b []byte, at int64, f func(windows.Handle, []byte, *uint32, *windows.Overlapped) error, short error) (int, error) {
	var n uint32

	err := f(windows.Handle(h), b, &n, &windows.Overlapped{Offset: uint32(at), OffsetHigh: uint32(at >> 32)})
	if err == nil && int(n) != len(b) {
		err = short
	}

	return int(n), err
}
