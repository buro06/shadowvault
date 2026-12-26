package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

const (
	ioctlQueryProperty  = 0x2D1400
	ioctlDiskLayout     = 0x70050
	ioctlDiskAttributes = 0x700F0
	ioctlSetAttributes  = 0x7C0F4
	ioctlUpdateDisk     = 0x70140

	maxDisks = 64
)

var (
	// ErrNotBlank means that a disk holds something.
	ErrNotBlank = errors.New("the disk is not blank")
	// ErrInUse means that this computer or this program runs from the disk.
	ErrInUse = errors.New("Windows or this program is running from this disk")
)

// Disk is a physical disk, or a virtual one that is attached.
type Disk struct {
	Number     int
	Name       string // maker and model
	Serial     string
	Bus        string
	Size       int64
	SectorSize int
	Style      string // of its partition table: "MBR", "GPT" or "none"
	Partitions int
	Offline    bool
	ReadOnly   bool
}

// Disks lists the disks of this computer.
func Disks() ([]Disk, error) {
	var (
		disks []Disk
		errs  []error
	)

	for n := range maxDisks {
		d, err := describeDisk(n)

		switch {
		case err == nil:
			disks = append(disks, d)
		case errors.Is(err, os.ErrNotExist):
		default:
			errs = append(errs, fmt.Errorf("disk %d: %w", n, err)) // such as an empty card reader
		}
	}

	return disks, errors.Join(errs...)
}

func diskPath(n int) string { return fmt.Sprintf(`\\.\PhysicalDrive%d`, n) }

func describeDisk(n int) (Disk, error) {
	d := Disk{Number: n}

	h, err := open(diskPath(n), 0)
	if err != nil {
		return d, err
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	if d.Size, d.SectorSize, err = geometry(h); err != nil {
		return d, err
	}

	// STORAGE_DEVICE_DESCRIPTOR
	out := make([]byte, 4096)
	if k, err := control(h, ioctlQueryProperty, make([]byte, 12), out); err == nil && k >= 32 {
		text := func(field int) string {
			at := int(binary.LittleEndian.Uint32(out[field:]))
			if at == 0 || at >= k {
				return ""
			}

			s, _, _ := bytes.Cut(out[at:k], []byte{0})

			return strings.TrimSpace(string(s))
		}

		d.Name = strings.TrimSpace(text(12) + " " + text(16))
		d.Serial = text(24)
		d.Bus = busName(binary.LittleEndian.Uint32(out[28:]))
	}

	// DRIVE_LAYOUT_INFORMATION_EX, with room for 256 partitions
	out = make([]byte, 48+144*256)
	if _, err := control(h, ioctlDiskLayout, nil, out); err != nil {
		return d, fmt.Errorf("read partition table: %w", err)
	}

	d.Style = "none"
	style, count := binary.LittleEndian.Uint32(out), int(binary.LittleEndian.Uint32(out[4:]))

	switch style {
	case 0:
		// Windows also reports a disk without any table as MBR, with signature 0.
		if binary.LittleEndian.Uint32(out[8:]) != 0 {
			d.Style = "MBR"
		}

		// It always lists four, or more, of which some are unused.

		for i := range min(count, 256) {
			if out[48+144*i+32] != 0 {
				d.Partitions++
			}
		}

		if d.Partitions > 0 {
			d.Style = "MBR"
		}
	case 1:
		d.Style, d.Partitions = "GPT", count
	}

	out = make([]byte, 16)
	if _, err := control(h, ioctlDiskAttributes, nil, out); err == nil {
		d.Offline, d.ReadOnly = out[8]&1 != 0, out[8]&2 != 0
	}

	return d, nil
}

func busName(t uint32) string {
	names := map[uint32]string{1: "SCSI", 3: "ATA", 7: "USB", 8: "RAID", 9: "iSCSI", 10: "SAS", 11: "SATA", 12: "SD", 13: "MMC", 14: "virtual", 15: "virtual disk file", 17: "NVMe"}
	if s, ok := names[t]; ok {
		return s
	}

	return fmt.Sprintf("bus type %d", t)
}

// Target is a disk opened for writing.
type Target struct {
	Disk

	h     windows.Handle
	taken bool // set offline by us
}

// Contents describes the drives on a disk, for the user to recognize it.
func Contents(n int) ([]string, error) {
	volumes, err := volumesOf(n)
	if err != nil {
		return nil, err
	}

	var found []string

	for _, at := range slices.Sorted(maps.Keys(volumes)) {
		v := volumes[at]
		name := make([]uint16, windows.MAX_PATH+1)
		label := ""

		if p, err := windows.UTF16PtrFromString(strings.TrimSuffix(v.name, `\`) + `\`); err == nil &&
			windows.GetVolumeInformation(p, &name[0], uint32(len(name)), nil, nil, nil, nil, 0) == nil {
			label = windows.UTF16ToString(name)
		}

		found = append(found, strings.Join(strings.Fields(fmt.Sprintf("%s %s %q", v.drive, v.fileSystem, label)), " "))
	}

	return found, nil
}

// inUse reports whether Windows or this program runs from a disk.
func inUse(n int) error {
	windowsDir, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return err
	}

	program, err := os.Executable()
	if err != nil {
		return err
	}

	for _, p := range []string{windowsDir, program} {
		if len(p) < 2 || p[1] != ':' {
			continue // on a network share
		}

		disk, _, err := volumePlace(`\\.\` + p[:2])
		if disk == n {
			return fmt.Errorf("disk %d: %w", n, ErrInUse)
		}

		// Installation media runs Windows from memory, as drive X, and this
		// program can be on a CD. Neither is on a disk.
		if err != nil && p == windowsDir && !strings.EqualFold(p[:2], "X:") {
			return fmt.Errorf("find the disk of Windows: %w", err)
		}
	}

	return nil
}

// OpenAny opens a disk for writing whatever is on it, which is lost. It takes
// the disk offline until Close, so that nothing else uses it.
func OpenAny(n int) (_ *Target, err error) {
	if err := inUse(n); err != nil {
		return nil, err
	}

	d, err := describeDisk(n)
	if err != nil {
		return nil, fmt.Errorf("disk %d: %w", n, err)
	}

	if d.ReadOnly {
		return nil, fmt.Errorf("disk %d is read-only", n)
	}

	h, err := open(diskPath(n), windows.GENERIC_READ|windows.GENERIC_WRITE)
	if err != nil {
		return nil, err
	}

	t := &Target{Disk: d, h: h}

	if d.Size < 2*blockSize {
		return nil, errors.Join(fmt.Errorf("disk %d is too small", n), windows.CloseHandle(h))
	}

	if !d.Offline {
		if err := t.setOffline(true); err != nil {
			return nil, errors.Join(fmt.Errorf("take disk %d offline: %w", n, err), windows.CloseHandle(h))
		}

		t.taken = true
	}

	return t, nil
}

func (t *Target) setOffline(offline bool) error {
	// SET_DISK_ATTRIBUTES
	in := make([]byte, 40)
	binary.LittleEndian.PutUint32(in, 40)
	in[16] = 1 // change only this attribute

	if offline {
		in[8] = 1
	}

	_, err := control(t.h, ioctlSetAttributes, in, nil)

	return err
}

// OpenBlank is OpenAny for a disk that has no partitions, and whose first and
// last megabyte, where partition tables are, read as zeros but for a signature.
func OpenBlank(n int) (*Target, error) {
	d, err := describeDisk(n)
	if err != nil {
		return nil, fmt.Errorf("disk %d: %w", n, err)
	}

	if d.Style != "none" || d.Partitions > 0 {
		return nil, fmt.Errorf("disk %d: %w: it has a partition table (%s)", n, ErrNotBlank, d.Style)
	}

	t, err := OpenAny(n)
	if err != nil {
		return nil, err
	}

	b := make([]byte, blockSize)

	for i, at := range t.ends() {
		if _, err := t.ReadAt(b, at); err != nil {
			return nil, errors.Join(fmt.Errorf("read disk %d: %w", n, err), t.Close())
		}

		// Windows labels a new disk with a signature, without partitioning it.
		if i == 0 {
			clear(b[440:444])
		}

		if !allZero(b) {
			return nil, errors.Join(fmt.Errorf("disk %d: %w: it has data at %d", n, ErrNotBlank, at), t.Close())
		}
	}

	return t, nil
}

// ends is where the first and the last megabyte are.
func (t *Target) ends() []int64 {
	sector := int64(t.SectorSize)
	return []int64{0, t.Size/sector*sector - blockSize}
}

// wipeEnds removes any partition table.
func (t *Target) wipeEnds() error {
	for _, at := range t.ends() {
		if _, err := t.WriteAt(zeros[:], at); err != nil {
			return fmt.Errorf("remove the partition table: %w", err)
		}
	}

	return t.Flush()
}

// recorder remembers what was written where.
type recorder struct {
	*Target

	mu   sync.Mutex
	sums map[int64]sum
}

type sum struct {
	size int
	hash [sha256.Size]byte
}

func (r *recorder) WriteAt(b []byte, at int64) (int, error) {
	s := sum{len(b), sha256.Sum256(b)}

	r.mu.Lock()
	r.sums[at] = s
	r.mu.Unlock()

	return r.Target.WriteAt(b, at)
}

// Restore replaces everything on the disk by an image, and then reads back all
// that was written. If it fails, the disk is left without a partition table, so
// that it cannot be mistaken for a complete one. onProgress gets the number of
// bytes just dealt with, from several goroutines, first written and then checked.
func (t *Target) Restore(ctx context.Context, l *Layout, open Opener, onProgress func(checking bool, n int64)) (err error) {
	if err := l.Fits(t.Size, t.SectorSize); err != nil {
		return err
	}

	// The old table goes first: the disk's contents are lost from here on.
	if err := t.wipeEnds(); err != nil {
		return err
	}

	defer func() {
		if err != nil {
			err = errors.Join(err, t.wipeEnds())
		}
	}()

	r := &recorder{Target: t, sums: map[int64]sum{}}

	// The disk is not known to be blank between its ends.
	if err := l.Restore(ctx, r, t.Size, false, retrying(open), func(n int64) { onProgress(false, n) }); err != nil {
		return err
	}

	if err := t.Flush(); err != nil {
		return err
	}

	buf := make([]byte, max(blockSize, maxHead))

	for _, at := range slices.Sorted(maps.Keys(r.sums)) {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		s := r.sums[at]
		if _, err := t.ReadAt(buf[:s.size], at); err != nil {
			return fmt.Errorf("read the disk back at %d: %w", at, err)
		}

		if sha256.Sum256(buf[:s.size]) != s.hash {
			return fmt.Errorf("the disk is unreliable: it does not hold at %d what was written there", at)
		}

		onProgress(true, int64(s.size))
	}

	return nil
}

var (
	_ io.ReaderAt = (*Target)(nil)
	_ io.WriterAt = (*Target)(nil)
)

// ReadAt reads whole sectors.
func (t *Target) ReadAt(b []byte, at int64) (int, error) { return handleIO(t.h).ReadAt(b, at) }

// WriteAt writes whole sectors.
func (t *Target) WriteAt(b []byte, at int64) (int, error) { return handleIO(t.h).WriteAt(b, at) }

// Flush makes sure that what was written is on the disk.
func (t *Target) Flush() error { return windows.FlushFileBuffers(t.h) }

// Close closes the disk, and has Windows look at what is on it now.
func (t *Target) Close() error {
	var err error

	if t.taken {
		_, err = control(t.h, ioctlUpdateDisk, nil, nil)
		err = errors.Join(err, t.setOffline(false))
	}

	return errors.Join(err, windows.CloseHandle(t.h))
}
