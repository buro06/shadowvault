// Package ntfsread reads files out of an NTFS file system without mounting it.
//
// It is meant for restoring, so it is strict: whatever it does not understand is
// an error, and never comes out as missing or empty data.
package ntfsread

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"

	"shadowvault/internal/ntfs"
)

// ErrDamaged means that the file system holds something that it should not.
var ErrDamaged = errors.New("the file system is damaged")

// ReadError is a failure of the reader below the file system, as opposed to a
// problem with a single file.
type ReadError struct{ Err error }

func (e *ReadError) Error() string { return e.Err.Error() }
func (e *ReadError) Unwrap() error { return e.Err }

func damaged(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrDamaged, fmt.Sprintf(format, args...))
}

// guard turns reading past the end of a structure, which only happens when its
// lengths and offsets are wrong, into an error.
func guard(err *error) {
	if p := recover(); p != nil {
		e, ok := p.(runtime.Error)
		if !ok {
			panic(p)
		}

		*err = damaged("%v", e)
	}
}

var le = binary.LittleEndian

const (
	typeStandard   = 0x10
	typeList       = 0x20
	typeSecurity   = 0x50
	typeData       = 0x80
	typeIndexRoot  = 0x90
	typeIndex      = 0xA0
	typeReparse    = 0xC0
	typeEnd        = 0xFFFFFFFF
	flagCompressed = 0x00FF
	flagEncrypted  = 0x4000

	recordMFT    = 0
	recordRoot   = 5
	recordSecure = 9
	firstUser    = 24 // lower records belong to the file system itself

	numberMask = 1<<48 - 1
	sector     = 512 // of the update sequence, whatever the disk's is
	maxDepth   = 32  // of an index
)

// Volume is an NTFS file system. It can be used from several goroutines if its
// reader can.
type Volume struct {
	r        io.ReaderAt
	cluster  int64
	clusters int64
	record   int64
	mft      *Stream

	mu       sync.Mutex
	security map[uint32]place // nil until needed
	sds      *Stream
}

type place struct {
	offset int64
	size   uint32
}

// Open reads the basics of the file system in r.
func Open(r io.ReaderAt) (_ *Volume, err error) {
	defer guard(&err)

	boot := make([]byte, 512)
	if err := readFull(r, boot, 0); err != nil {
		return nil, err
	}

	if string(boot[3:11]) != "NTFS    " {
		return nil, errors.New("not an NTFS file system")
	}

	// Large sizes are given as a negative power of two.
	power := func(b byte, unit int64) int64 {
		if n := int8(b); n < 0 {
			return 1 << min(-int(n), 40)
		}

		return int64(b) * unit
	}

	bytesPerSector := int64(le.Uint16(boot[11:]))
	v := &Volume{r: r, cluster: power(boot[13], 1) * bytesPerSector}

	if v.cluster < 512 || v.cluster > 2<<20 || v.cluster&(v.cluster-1) != 0 {
		return nil, damaged("cluster size %d", v.cluster)
	}

	v.clusters = int64(le.Uint64(boot[40:])) * bytesPerSector / v.cluster
	v.record = power(boot[64], v.cluster)

	if v.record < 512 || v.record > 64<<10 || v.record%sector != 0 {
		return nil, damaged("record size %d", v.record)
	}

	return v, v.openMFT(int64(le.Uint64(boot[48:])))
}

// openMFT opens the file table, which describes itself: when it is fragmented,
// the parts found so far lead to the next.
func (v *Volume) openMFT(cluster int64) error {
	if cluster <= 0 || cluster >= v.clusters {
		return damaged("position of the file table")
	}

	raw := make([]byte, v.record)
	if err := readFull(v.r, raw, cluster*v.cluster); err != nil {
		return err
	}

	base, err := v.parse(raw, recordMFT)
	if err != nil {
		return err
	}

	extents := base.parts(typeData, "")
	if v.mft, err = v.join(extents, true); err != nil {
		return err
	}

	refs, err := base.extensions()
	if err != nil {
		return err
	}

	for _, ref := range refs {
		f, err := v.readRecord(ref)
		if err != nil {
			return err
		}

		if more := f.parts(typeData, ""); len(more) > 0 {
			extents = append(extents, more...)
			if v.mft, err = v.join(extents, true); err != nil {
				return err
			}
		}
	}

	v.mft, err = v.join(extents, false)

	return err
}

func readFull(r io.ReaderAt, b []byte, at int64) error {
	n, err := r.ReadAt(b, at)
	if n == len(b) {
		return nil
	}

	if err == nil || errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}

	return &ReadError{err}
}

// fixup checks a structure's signature, and that all of its sectors were written
// together. The last two bytes of each hold a common number instead of their own.
func fixup(b []byte, magic string) error {
	if string(b[:4]) != magic {
		return damaged("%q instead of %s", b[:4], magic)
	}

	at, count := int(le.Uint16(b[4:])), int(le.Uint16(b[6:]))
	if count != len(b)/sector+1 {
		return damaged("%s has %d sectors", magic, count-1)
	}

	list := b[at : at+2*count]

	for i := 1; i < count; i++ {
		end := b[i*sector-2 : i*sector]
		if end[0] != list[0] || end[1] != list[1] {
			return damaged("%s was only partly written", magic)
		}

		copy(end, list[2*i:2*i+2])
	}

	return nil
}

// File is a file or folder.
type File struct {
	Dir bool

	v          *Volume
	number     uint64
	sequence   uint16
	base       uint64
	attributes []attribute
}

type attribute struct {
	kind     uint32
	name     string
	flags    uint16
	resident bool
	value    []byte

	first, last       int64 // clusters within the stream
	runs              []byte
	unit              uint16
	size, initialised int64
}

func text(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = le.Uint16(b[2*i:])
	}

	return string(utf16.Decode(u))
}

// readRecord reads one record of the file table. ref also holds how often the
// record has been reused.
func (v *Volume) readRecord(ref uint64) (*File, error) {
	number := ref & numberMask

	at := int64(number) * v.record
	if at/v.record != int64(number) || at+v.record > v.mft.size {
		return nil, damaged("file %d is not in the file table", number)
	}

	raw := make([]byte, v.record)
	if err := readFull(v.mft, raw, at); err != nil {
		return nil, err
	}

	f, err := v.parse(raw, number)
	if err != nil {
		return nil, err
	}

	if want := uint16(ref >> 48); want != 0 && f.sequence != want {
		return nil, damaged("file %d is another one than expected", number)
	}

	return f, nil
}

func (v *Volume) parse(raw []byte, number uint64) (*File, error) {
	if err := fixup(raw, "FILE"); err != nil {
		return nil, fmt.Errorf("file %d: %w", number, err)
	}

	flags := le.Uint16(raw[22:])
	if flags&1 == 0 {
		return nil, damaged("file %d is deleted", number)
	}

	f := &File{v: v, number: number, Dir: flags&2 != 0, sequence: le.Uint16(raw[16:]), base: le.Uint64(raw[32:]) & numberMask}
	used := raw[:le.Uint32(raw[24:])]

	for at := uint32(le.Uint16(raw[20:])); ; {
		if le.Uint32(used[at:]) == typeEnd {
			return f, nil
		}

		length := le.Uint32(used[at+4:])
		if length < 24 {
			return nil, damaged("file %d has an attribute of %d bytes", number, length)
		}

		b := used[at : at+length]
		at += length

		a := attribute{kind: le.Uint32(b), flags: le.Uint16(b[12:]), resident: b[8] == 0}
		nameAt := int(le.Uint16(b[10:]))
		a.name = text(b[nameAt : nameAt+2*int(b[9])])

		if a.resident {
			from, size := le.Uint16(b[20:]), le.Uint32(b[16:])
			a.value = b[from : uint32(from)+size]
		} else {
			a.first, a.last = int64(le.Uint64(b[16:])), int64(le.Uint64(b[24:]))
			a.runs, a.unit = b[le.Uint16(b[32:]):], le.Uint16(b[34:])
			a.size, a.initialised = int64(le.Uint64(b[48:])), int64(le.Uint64(b[56:]))
		}

		f.attributes = append(f.attributes, a)
	}
}

func (f *File) parts(kind uint32, name string) (out []attribute) {
	for _, a := range f.attributes {
		if a.kind == kind && a.name == name {
			out = append(out, a)
		}
	}

	return out
}

// extensions returns the other records that hold a part of the file, in the order
// in which the file lists them.
func (f *File) extensions() ([]uint64, error) {
	all := f.parts(typeList, "")
	if len(all) == 0 {
		return nil, nil
	}

	s, err := f.v.join(all, false)
	if err != nil {
		return nil, err
	}

	list, err := s.all(16 << 20)
	if err != nil {
		return nil, err
	}

	var refs []uint64

	for len(list) > 0 {
		length := le.Uint16(list[4:])
		if length < 26 {
			return nil, damaged("file %d has a bad attribute list", f.number)
		}

		if ref := le.Uint64(list[16:]); ref&numberMask != f.number && !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}

		list = list[length:]
	}

	return refs, nil
}

// file reads all of a file's records.
func (v *Volume) file(ref uint64) (*File, error) {
	f, err := v.readRecord(ref)
	if err != nil {
		return nil, err
	}

	if f.base != 0 {
		return nil, damaged("file %d is a part of another", f.number)
	}

	refs, err := f.extensions()
	if err != nil {
		return nil, err
	}

	for _, ref := range refs {
		part, err := v.readRecord(ref)
		if err != nil {
			return nil, err
		}

		if part.base != f.number {
			return nil, damaged("file %d has a part of file %d", f.number, part.base)
		}

		f.attributes = append(f.attributes, part.attributes...)
	}

	return f, nil
}

// Root returns the top folder.
func (v *Volume) Root() (*File, error) { return v.File(recordRoot) }

// File returns the file that an entry stands for.
func (v *Volume) File(ref uint64) (_ *File, err error) {
	defer guard(&err)
	return v.file(ref)
}

// stream opens an attribute, or returns os.ErrNotExist.
func (f *File) stream(kind uint32, name string) (*Stream, error) {
	all := f.parts(kind, name)
	if len(all) == 0 {
		return nil, os.ErrNotExist
	}

	return f.v.join(all, false)
}

func (f *File) value(kind uint32, limit int64) ([]byte, error) {
	s, err := f.stream(kind, "")
	if err != nil {
		return nil, err
	}

	return s.all(limit)
}

// Entry is something in a folder. Windows updates the size here late if a file
// has several names.
type Entry struct {
	Name     string
	Ref      uint64
	Dir      bool
	Attr     uint32
	Size     int64
	Modified time.Time
}

// Entries lists a folder, without the file system's own files.
func (f *File) Entries() (out []Entry, err error) {
	defer guard(&err)

	const (
		dosName   = 2 // a second, short name
		dirFlag   = 0x10000000
		nameStart = 66
	)

	return out, f.index("$I30", func(e []byte) error {
		ref, key := le.Uint64(e), e[16:16+int(le.Uint16(e[10:]))]
		if key[65] == dosName || ref&numberMask < firstUser {
			return nil
		}

		attr := le.Uint32(key[56:])
		out = append(out, Entry{
			Name: text(key[nameStart : nameStart+2*int(key[64])]), Ref: ref, Dir: attr&dirFlag != 0, Attr: attr,
			Size: int64(le.Uint64(key[48:])), Modified: fileTime(int64(le.Uint64(key[16:]))),
		})

		return nil
	})
}

func fileTime(t int64) time.Time {
	ft := windows.Filetime{LowDateTime: uint32(t), HighDateTime: uint32(t >> 32)}
	return time.Unix(0, ft.Nanoseconds())
}

// index visits all entries of an index, which is a tree of blocks.
func (f *File) index(name string, visit func(entry []byte) error) error {
	roots := f.parts(typeIndexRoot, name)
	if len(roots) != 1 || !roots[0].resident {
		return damaged("file %d has no index", f.number)
	}

	root := roots[0].value
	size := int64(le.Uint32(root[8:]))

	if size < sector || size > 1<<20 || size%sector != 0 {
		return damaged("file %d has index blocks of %d bytes", f.number, size)
	}

	// Positions count clusters, or sectors if a cluster is larger than a block.
	unit := f.v.cluster
	if size < unit {
		unit = sector
	}

	var blocks *Stream

	seen := map[int64]bool{}

	var node func(b []byte, depth int) error

	node = func(b []byte, depth int) error {
		const (
			hasChild = 1
			isLast   = 2
		)

		b = b[le.Uint32(b):le.Uint32(b[4:])]

		for {
			length, flags := le.Uint16(b[8:]), le.Uint32(b[12:])
			if length < 16 {
				return damaged("file %d has a bad index entry", f.number)
			}

			e := b[:length]

			if flags&hasChild != 0 {
				at := int64(le.Uint64(e[length-8:]))
				if seen[at] || depth >= maxDepth {
					return damaged("the index of file %d goes in circles", f.number)
				}

				seen[at] = true

				if blocks == nil {
					var err error
					if blocks, err = f.stream(typeIndex, name); err != nil {
						return damaged("file %d has an incomplete index: %v", f.number, err)
					}
				}

				block := make([]byte, size)
				if err := readFull(blocks, block, at*unit); err != nil {
					return err
				}

				if err := fixup(block, "INDX"); err != nil {
					return fmt.Errorf("index of file %d: %w", f.number, err)
				}

				if int64(le.Uint64(block[16:])) != at {
					return damaged("file %d has an index block in the wrong place", f.number)
				}

				if err := node(block[24:], depth+1); err != nil {
					return err
				}
			}

			if flags&isLast != 0 {
				return nil
			}

			if err := visit(e); err != nil {
				return err
			}

			b = b[length:]
		}
	}

	return node(root[16:], 0)
}

// descriptor returns the permissions with a number.
func (v *Volume) descriptor(id uint32) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.security == nil {
		f, err := v.file(recordSecure)
		if err != nil {
			return nil, err
		}

		sds, err := f.stream(typeData, "$SDS")
		if err != nil {
			return nil, err
		}

		all := map[uint32]place{}

		if err := f.index("$SII", func(e []byte) error {
			d := e[le.Uint16(e):]
			all[le.Uint32(e[16:])] = place{int64(le.Uint64(d[8:])), le.Uint32(d[16:])}

			return nil
		}); err != nil {
			return nil, err
		}

		v.sds, v.security = sds, all
	}

	const header = 20

	p, ok := v.security[id]
	if !ok || p.size < header || p.size > 1<<20 {
		return nil, damaged("permissions %d are missing", id)
	}

	b := make([]byte, p.size)
	if err := readFull(v.sds, b, p.offset); err != nil {
		return nil, err
	}

	if le.Uint32(b[4:]) != id {
		return nil, damaged("permissions %d are not where they should be", id)
	}

	return b[header:], nil
}

// Record returns the file's metadata, without its path. The key of a stream is
// what OpenStream takes.
func (f *File) Record() (r ntfs.Record, err error) {
	defer guard(&err)

	std, err := f.value(typeStandard, 1<<10)
	if err != nil {
		return r, damaged("file %d has no attributes: %v", f.number, err)
	}

	r = ntfs.Record{Dir: f.Dir, Created: int64(le.Uint64(std)), Modified: int64(le.Uint64(std[8:])), Attr: le.Uint32(std[32:])}

	if len(std) >= 72 && le.Uint32(std[52:]) != 0 {
		r.Security, err = f.v.descriptor(le.Uint32(std[52:]))
	} else {
		r.Security, err = f.value(typeSecurity, 1<<20)
	}

	if err != nil {
		return r, fmt.Errorf("permissions: %w", err)
	}

	reparse, tag, err := f.reparse()
	if err != nil {
		return r, err
	}

	if ntfs.IsLink(tag) {
		r.Reparse = reparse
	}

	for _, a := range f.attributes {
		internal := tag == tagWOF && a.name == wofStream || strings.HasPrefix(a.name, cloudStreams)
		if a.kind == typeData && a.name != "" && (a.resident || a.first == 0) && !internal {
			r.Streams = append(r.Streams, ntfs.Stream{Name: ":" + a.name + ":$DATA", Key: a.name})
		}
	}

	return r, nil
}

func (f *File) reparse() ([]byte, uint32, error) {
	b, err := f.value(typeReparse, 16<<10)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}

	if err != nil {
		return nil, 0, err
	}

	return b, le.Uint32(b), nil
}
