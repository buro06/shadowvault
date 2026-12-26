// Package image reads whole disks for backup, and writes them back.
package image

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"slices"
	"sync"
)

const (
	// System is what a backup job lists, in place of a folder, to save the disk
	// that Windows starts from.
	System = "System image"

	// SegmentSize is how partitions are divided for backup. It is part of the
	// repository format.
	SegmentSize = 64 << 20

	blockSize  = 1 << 20 // of reads and writes
	maxHead    = 1 << 20
	formatV1   = 1
	gptHeader  = 92
	gptEntry   = 128
	workers    = 4
	efiType    = "C12A7328-F81F-11D2-BA4B-00A0C93EC93B"
	ldmMeta    = "5808C8AA-7E8F-42E0-85D2-E1E90434CFB3"
	ldmData    = "AF9B60A0-1431-4F62-BC68-3311714A69AD"
	spacesType = "E75CAF8F-F680-4CEE-AFA3-B001E56EFC2D"
)

// Layout describes a disk. It is saved as JSON with every image.
type Layout struct {
	Version    int         `json:"version"`
	Size       int64       `json:"size"`
	SectorSize int         `json:"sectorSize"`
	GPT        bool        `json:"gpt"`
	Head       []byte      `json:"head"` // the partition table and boot code, as on the disk
	Partitions []Partition `json:"partitions"`
}

// Partition is a part of the disk. Segments lists the ones that hold data; the
// others are free space, and are not saved.
type Partition struct {
	Offset     int64  `json:"offset"`
	Size       int64  `json:"size"`
	Type       string `json:"type"`
	Name       string `json:"name,omitempty"`
	Boot       bool   `json:"boot,omitempty"` // the computer's firmware starts from it
	FileSystem string `json:"fileSystem,omitempty"`
	Drive      string `json:"drive,omitempty"`
	Used       int64  `json:"used"`
	Segments   []int  `json:"segments"`
}

// SegmentLen is the length of a segment, which only for the last one is less
// than SegmentSize.
func (p Partition) SegmentLen(i int) int64 {
	return min(SegmentSize, p.Size-int64(i)*SegmentSize)
}

// Saved is how much of the disk is in the image: Used, and the free space around.
func (l *Layout) Saved() (n int64) {
	for _, p := range l.Partitions {
		for _, s := range p.Segments {
			n += p.SegmentLen(s)
		}
	}

	return n
}

// Fits reports whether the image can be restored to such a disk.
func (l *Layout) Fits(size int64, sector int) error {
	if err := l.Validate(); err != nil {
		return err
	}

	if len(l.Partitions) == 0 {
		return errors.New("the image is empty")
	}

	if sector != l.SectorSize {
		return fmt.Errorf("the disk has sectors of %d bytes, and the original had %d: Windows could not start from it", sector, l.SectorSize)
	}

	_, err := l.tables(size)

	return err
}

// Used is how much data the image holds.
func (l *Layout) Used() (n int64) {
	for _, p := range l.Partitions {
		n += p.Used
	}

	return n
}

// Validate checks a layout that was read back, since it decides where on a disk
// data gets written.
func (l *Layout) Validate() error {
	if l.Version != formatV1 {
		return fmt.Errorf("this image needs a newer version of ShadowVault (format %d)", l.Version)
	}

	again, err := parseLayout(bytes.NewReader(l.Head), l.Size, l.SectorSize)
	if err != nil {
		return err
	}

	if len(again.Partitions) != len(l.Partitions) {
		return errors.New("the image's partition table is damaged")
	}

	for i, p := range again.Partitions {
		q := l.Partitions[i]
		if p.Offset != q.Offset || p.Size != q.Size {
			return errors.New("the image's partition table is damaged")
		}

		for _, s := range q.Segments {
			if s < 0 || q.SegmentLen(s) <= 0 {
				return errors.New("the image's list of contents is damaged")
			}
		}
	}

	return nil
}

func guidString(b []byte) string {
	le := binary.LittleEndian
	return fmt.Sprintf("%08X-%04X-%04X-%X-%X", le.Uint32(b), le.Uint16(b[4:]), le.Uint16(b[6:]), b[8:10], b[10:16])
}

// parseLayout reads the partition table of a disk.
func parseLayout(disk io.ReaderAt, size int64, sector int) (*Layout, error) {
	if sector < 512 || sector > 4096 || sector&(sector-1) != 0 || size < maxHead {
		return nil, fmt.Errorf("unsupported disk: %d bytes in sectors of %d", size, sector)
	}

	first := make([]byte, 2*sector)
	if _, err := disk.ReadAt(first, 0); err != nil {
		return nil, fmt.Errorf("read partition table: %w", err)
	}

	if first[510] != 0x55 || first[511] != 0xAA {
		return nil, errors.New("the disk has no partition table")
	}

	l := &Layout{Version: formatV1, Size: size, SectorSize: sector, GPT: bytes.HasPrefix(first[sector:], []byte("EFI PART"))}

	parse := l.parseMBR
	if l.GPT {
		parse = l.parseGPT
	}

	if err := parse(disk, first); err != nil {
		return nil, err
	}

	slices.SortFunc(l.Partitions, func(a, b Partition) int { return int(min(1, max(-1, a.Offset-b.Offset))) })

	end := int64(len(l.Head))
	for _, p := range l.Partitions {
		if p.Offset < end || p.Size <= 0 || p.Size > size-p.Offset {
			return nil, errors.New("the partition table is damaged: partitions overlap or lie outside the disk")
		}

		end = p.Offset + p.Size
	}

	return l, nil
}

func (l *Layout) parseGPT(disk io.ReaderAt, first []byte) error {
	le := binary.LittleEndian
	h := first[l.SectorSize:]

	headerLen := int(le.Uint32(h[12:]))
	if headerLen < gptHeader || headerLen > l.SectorSize || checksum(h[:headerLen]) != le.Uint32(h[16:]) {
		return errors.New("the partition table is damaged; repair the disk first")
	}

	start, count, entrySize := int64(le.Uint64(h[72:])), int64(le.Uint32(h[80:])), int64(le.Uint32(h[84:]))
	if start < 2 || start > maxHead || count > 1024 || entrySize < gptEntry || entrySize > 4096 {
		return errors.New("unsupported partition table")
	}

	start *= int64(l.SectorSize)
	end := start + roundUp(count*entrySize, int64(l.SectorSize))

	if end > maxHead {
		return errors.New("unsupported partition table")
	}

	l.Head = make([]byte, end)
	if _, err := disk.ReadAt(l.Head, 0); err != nil {
		return fmt.Errorf("read partition table: %w", err)
	}

	entries := l.Head[start : start+count*entrySize]
	if crc32.ChecksumIEEE(entries) != le.Uint32(h[88:]) {
		return errors.New("the partition table is damaged; repair the disk first")
	}

	for e := range slices.Chunk(entries, int(entrySize)) {
		if bytes.Equal(e[:16], make([]byte, 16)) {
			continue
		}

		from, to := le.Uint64(e[32:]), le.Uint64(e[40:])
		if to < from || to >= uint64(l.Size)/uint64(l.SectorSize) {
			return errors.New("the partition table is damaged: a partition lies outside the disk")
		}

		p := Partition{Offset: int64(from) * int64(l.SectorSize), Size: int64(to-from+1) * int64(l.SectorSize), Type: guidString(e)}
		p.Boot = p.Type == efiType

		for i := 56; i < 128; i += 2 {
			if c := le.Uint16(e[i:]); c != 0 {
				p.Name += string(rune(c))
			}
		}

		if p.Type == ldmMeta || p.Type == ldmData || p.Type == spacesType {
			return errors.New("dynamic disks and Storage Spaces are not supported")
		}

		l.Partitions = append(l.Partitions, p)
	}

	return nil
}

func (l *Layout) parseMBR(disk io.ReaderAt, first []byte) error {
	le := binary.LittleEndian
	start := int64(maxHead)

	for e := range slices.Chunk(first[446:510], 16) {
		kind := e[4]

		switch kind {
		case 0:
			continue
		case 0x05, 0x0F, 0x85:
			return errors.New("old-style disks with extended partitions are not supported")
		case 0x42:
			return errors.New("dynamic disks are not supported")
		case 0xEE:
			return errors.New("the partition table is damaged; repair the disk first")
		}

		p := Partition{
			Offset: int64(le.Uint32(e[8:])) * int64(l.SectorSize), Size: int64(le.Uint32(e[12:])) * int64(l.SectorSize),
			Type: fmt.Sprintf("%02X", kind), Boot: e[0] == 0x80,
		}
		start = min(start, p.Offset)
		l.Partitions = append(l.Partitions, p)
	}

	if start < int64(l.SectorSize) {
		return errors.New("the partition table is damaged")
	}

	// Some boot loaders use the space between the table and the first partition.
	l.Head = make([]byte, start)

	if _, err := disk.ReadAt(l.Head, 0); err != nil {
		return fmt.Errorf("read partition table: %w", err)
	}

	return nil
}

// checksum of a GPT header, which covers itself as zero.
func checksum(header []byte) uint32 {
	h := bytes.Clone(header)
	clear(h[16:20])

	return crc32.ChecksumIEEE(h)
}

func roundUp(n, unit int64) int64 { return (n + unit - 1) / unit * unit }

type piece struct {
	offset int64
	data   []byte
}

// tables returns the partition table for a disk of the given size, in the order
// to write it. The last piece is what makes the disk's contents valid.
func (l *Layout) tables(size int64) ([]piece, error) {
	sector := int64(l.SectorSize)
	need := l.Partitions[len(l.Partitions)-1]
	head := bytes.Clone(l.Head)

	tooSmall := func(end int64) error {
		if need.Offset+need.Size > end {
			return fmt.Errorf("the disk is too small: the image needs %d bytes, and it has %d", need.Offset+need.Size+size-end, size)
		}

		return nil
	}

	if !l.GPT {
		return []piece{{sector, head[sector:]}, {0, head[:sector]}}, tooSmall(size)
	}

	le := binary.LittleEndian
	h := head[sector : 2*sector]
	headerLen := le.Uint32(h[12:])
	entries := head[int64(le.Uint64(h[72:]))*sector:]
	last := size/sector - 1
	backupEntries := last - int64(len(entries))/sector

	if err := tooSmall(backupEntries * sector); err != nil {
		return nil, err
	}

	// The backup table sits at the end of the disk, wherever that is now.
	le.PutUint64(h[32:], uint64(last))
	le.PutUint64(h[48:], uint64(backupEntries-1))
	le.PutUint32(h[16:], checksum(h[:headerLen]))

	b := bytes.Clone(h)
	le.PutUint64(b[24:], uint64(last))
	le.PutUint64(b[32:], 1)
	le.PutUint64(b[72:], uint64(backupEntries))
	le.PutUint32(b[16:], checksum(b[:headerLen]))

	for e := range slices.Chunk(head[446:510], 16) {
		// Windows always writes the highest number, which fits any size.
		if e[4] == 0xEE && le.Uint32(e[12:]) != 0xFFFFFFFF {
			le.PutUint32(e[12:], uint32(min(last, 0xFFFFFFFF)))
		}
	}

	return []piece{
		{backupEntries * sector, entries}, {last * sector, b},
		{2 * sector, head[2*sector:]}, {sector, h}, {0, head[:sector]},
	}, nil
}

// Opener returns the saved contents of a segment.
type Opener func(ctx context.Context, partition, segment int) (io.ReadCloser, error)

// Restore writes an image to a disk of the given size. The partition table comes
// last, so that an interrupted restore cannot be mistaken for a complete one.
// blank says that the disk reads as zeros, which then need not be written.
// onProgress gets the number of bytes just dealt with, from several goroutines.
func (l *Layout) Restore(ctx context.Context, disk io.WriterAt, size int64, blank bool, open Opener, onProgress func(int64)) error {
	if err := l.Validate(); err != nil {
		return err
	}

	if len(l.Partitions) == 0 {
		return errors.New("the image is empty")
	}

	tables, err := l.tables(size)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	type job struct{ partition, segment int }

	jobs := make(chan job)

	var wg sync.WaitGroup

	for range workers {
		wg.Go(func() {
			buf := make([]byte, blockSize)

			for j := range jobs {
				if err := l.restoreSegment(ctx, disk, blank, open, j.partition, j.segment, buf, onProgress); err != nil {
					cancel(fmt.Errorf("partition %d, segment %d: %w", j.partition+1, j.segment, err))
				}
			}
		})
	}

feed:
	for i, p := range l.Partitions {
		for _, s := range p.Segments {
			select {
			case jobs <- job{i, s}:
			case <-ctx.Done():
				break feed
			}
		}
	}

	close(jobs)
	wg.Wait()

	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	for _, t := range tables {
		if len(t.data) == 0 {
			continue
		}

		if _, err := disk.WriteAt(t.data, t.offset); err != nil {
			return fmt.Errorf("write partition table: %w", err)
		}
	}

	return nil
}

func (l *Layout) restoreSegment(ctx context.Context, disk io.WriterAt, blank bool, open Opener, partition, segment int, buf []byte, onProgress func(int64)) error {
	p := l.Partitions[partition]

	in, err := open(ctx, partition, segment)
	if err != nil {
		return err
	}
	defer in.Close() //nolint:errcheck

	at, left := p.Offset+int64(segment)*SegmentSize, p.SegmentLen(segment)

	for left > 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		b := buf[:min(left, blockSize)]
		if _, err := io.ReadFull(in, b); err != nil {
			return fmt.Errorf("read: %w", err)
		}

		if !blank || !allZero(b) {
			if _, err := disk.WriteAt(b, at); err != nil {
				return fmt.Errorf("write: %w", err)
			}
		}

		at, left = at+int64(len(b)), left-int64(len(b))
		onProgress(int64(len(b)))
	}

	if n, err := in.Read(buf[:1]); n != 0 || !errors.Is(err, io.EOF) {
		return errors.New("the saved data has the wrong length")
	}

	return nil
}

var zeros [blockSize]byte

func allZero(b []byte) bool { return bytes.Equal(b, zeros[:len(b)]) }
