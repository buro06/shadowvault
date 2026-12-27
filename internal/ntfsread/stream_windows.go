package ntfsread

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"unsafe"

	"github.com/Microsoft/go-winio/wim/lzx"
	"golang.org/x/sys/windows"

	"shadowvault/internal/ntfs"
)

// Reasons why a file has no contents to restore.
var (
	ErrEncrypted   = errors.New("it is encrypted by Windows (EFS)")
	ErrOnline      = errors.New("its contents were only online, not on the disk")
	ErrUnsupported = errors.New("Windows stored it in a way that is not supported")
)

const (
	tagWOF    = 0x80000017 // files that Windows compressed with "compact /exe"
	wofStream = "WofCompressedData"

	tagCloud     = 0x9000001A
	tagCloudMask = 0xFFFF0FFF
	// Windows keeps notes of its own in streams that it does not show.
	cloudStreams = "${3D0CE612-FDEE-43f7-8ACA-957BEC0CCBA0}."
)

// Stream is the contents of a file. It must be used by one goroutine at a time,
// unless it is neither compressed nor cut into chunks.
type Stream struct {
	v          *Volume
	size       int64
	filled     int64 // after this it reads as zeros
	resident   []byte
	runs       []run
	encrypted  bool
	chunk      int64 // 0 if stored as it is
	decompress func(chunk int64, out []byte) error

	at     int64 // the chunk in buf, or -1
	buf    []byte
	packed []byte
}

// run is a piece on the disk. There is none for a hole.
type run struct{ first, count, cluster int64 }

const hole = -1

// Size returns the length of the contents.
func (s *Stream) Size() int64 { return s.size }

// join puts together the parts of an attribute. partial allows some at the end to
// be missing.
func (v *Volume) join(parts []attribute, partial bool) (*Stream, error) {
	if len(parts) == 0 {
		return nil, os.ErrNotExist
	}

	if parts[0].resident {
		if len(parts) != 1 {
			return nil, damaged("contents in several places")
		}

		n := int64(len(parts[0].value))

		return &Stream{v: v, size: n, filled: n, resident: parts[0].value, encrypted: parts[0].flags&flagEncrypted != 0, at: -1}, nil
	}

	parts = slices.Clone(parts)
	slices.SortFunc(parts, func(a, b attribute) int { return cmp.Compare(a.first, b.first) })

	head := parts[0]
	s := &Stream{v: v, size: head.size, filled: min(head.initialised, head.size), encrypted: head.flags&flagEncrypted != 0, at: -1}

	if s.size < 0 || s.filled < 0 {
		return nil, damaged("negative length")
	}

	next := int64(0)

	for _, p := range parts {
		if p.resident || p.first != next {
			return nil, damaged("a part of the contents is missing")
		}

		var cluster int64

		for b := p.runs; b[0] != 0; {
			nc, no := int(b[0]&15), int(b[0]>>4)
			count, move := number(b[1:1+nc]), number(b[1+nc:1+nc+no])
			b = b[1+nc+no:]

			r := run{next, count, hole}
			if no > 0 {
				cluster += move
				r.cluster = cluster

				if cluster < 0 || cluster+count > v.clusters {
					return nil, damaged("contents outside of the disk")
				}
			}

			if count <= 0 {
				return nil, damaged("a piece of %d clusters", count)
			}

			s.runs = append(s.runs, r)
			next += count
		}

		if next != p.last+1 {
			return nil, damaged("a piece of the contents is missing")
		}
	}

	if !partial && next*v.cluster < s.filled {
		return nil, damaged("the end of the contents is missing")
	}

	if head.flags&flagCompressed != 0 {
		if head.flags&flagCompressed != 1 || head.unit == 0 || head.unit > 8 {
			return nil, ErrUnsupported
		}

		s.chunk = v.cluster << head.unit
		s.decompress = s.lznt1
	}

	return s, nil
}

// number decodes a signed number of up to 8 bytes.
func number(b []byte) (n int64) {
	if len(b) > 0 && b[len(b)-1]&0x80 != 0 {
		n = -1
	}

	for i := len(b) - 1; i >= 0; i-- {
		n = n<<8 | int64(b[i])
	}

	return n
}

// all returns the whole contents, if not longer than limit.
func (s *Stream) all(limit int64) ([]byte, error) {
	if s.size > limit {
		return nil, damaged("%d bytes where at most %d are expected", s.size, limit)
	}

	b := make([]byte, s.size)
	if len(b) == 0 {
		return b, nil
	}

	return b, readFull(s, b, 0)
}

// ReadAt implements io.ReaderAt.
func (s *Stream) ReadAt(b []byte, at int64) (done int, err error) {
	defer guard(&err)

	if at < 0 {
		return 0, errors.New("negative position")
	}

	for done < len(b) {
		pos := at + int64(done)
		if pos >= s.size {
			return done, io.EOF
		}

		part := b[done:min(int64(len(b)), int64(done)+s.size-pos)]

		switch {
		case pos >= s.filled:
			clear(part)
		case s.resident != nil:
			part = part[:copy(part, s.resident[pos:])]
		case s.chunk > 0:
			if n := pos / s.chunk; n != s.at {
				s.at = -1
				s.buf = slices.Grow(s.buf[:0], int(s.chunk))[:min(s.chunk, s.filled-n*s.chunk)]

				if err := s.decompress(n, s.buf); err != nil {
					return done, err
				}

				s.at = n
			}

			part = part[:copy(part, s.buf[pos-s.at*s.chunk:])]
		default:
			part = part[:min(int64(len(part)), s.filled-pos)]

			n, err := s.raw(part, pos)
			if err != nil {
				return done, err
			}

			part = part[:n]
		}

		done += len(part)
	}

	return done, nil
}

// find returns the run that holds a cluster.
func (s *Stream) find(cluster int64) (run, error) {
	i := sort.Search(len(s.runs), func(i int) bool { return s.runs[i].first+s.runs[i].count > cluster })
	if i == len(s.runs) {
		return run{}, damaged("a piece of the contents is missing")
	}

	return s.runs[i], nil
}

// raw reads what one run has of b, as it is on the disk.
func (s *Stream) raw(b []byte, at int64) (int, error) {
	r, err := s.find(at / s.v.cluster)
	if err != nil {
		return 0, err
	}

	from := at - r.first*s.v.cluster
	b = b[:min(int64(len(b)), r.count*s.v.cluster-from)]

	if r.cluster == hole {
		clear(b)
		return len(b), nil
	}

	return len(b), readFull(s.v.r, b, r.cluster*s.v.cluster+from)
}

var (
	ntdll          = windows.NewLazySystemDLL("ntdll.dll")
	procWorkSpace  = ntdll.NewProc("RtlGetCompressionWorkSpaceSize")
	procDecompress = ntdll.NewProc("RtlDecompressBufferEx")
	errDecompress  = fmt.Errorf("%w: compressed data", ErrDamaged)
)

const (
	formatLZNT1      = 2
	formatXpressHuff = 4
)

// decompress has Windows unpack in, and returns how long the result is.
func decompress(format uintptr, out, in []byte) (int, error) {
	if len(in) == 0 || len(out) == 0 {
		return 0, errDecompress
	}

	var work, fragment, n uint32
	if r, _, _ := procWorkSpace.Call(format, uintptr(unsafe.Pointer(&work)), uintptr(unsafe.Pointer(&fragment))); r != 0 {
		return 0, fmt.Errorf("decompress: %w", windows.NTStatus(r))
	}

	space := make([]uint64, work/8+1)

	r, _, _ := procDecompress.Call(format, uintptr(unsafe.Pointer(&out[0])), uintptr(len(out)),
		uintptr(unsafe.Pointer(&in[0])), uintptr(len(in)), uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&space[0])))
	if r != 0 {
		return 0, fmt.Errorf("%w: %w", errDecompress, windows.NTStatus(r))
	}

	return int(n), nil
}

// lznt1 reads a unit of a file with the "compressed" attribute. One that is all
// on the disk is stored as it is, and one that is all hole is zeros.
func (s *Stream) lznt1(n int64, out []byte) error {
	clusters := s.chunk / s.v.cluster
	first, used, ended := n*clusters, int64(0), false

	for c := first; c < first+clusters; {
		r, err := s.find(c)
		if err != nil {
			return err
		}

		count := min(r.first+r.count, first+clusters) - c
		c += count

		switch {
		case r.cluster == hole:
			ended = true
		case ended:
			return damaged("a compressed file has data after a hole")
		default:
			used += count
		}
	}

	if used == 0 {
		clear(out)
		return nil
	}

	data := out
	if used < clusters {
		s.packed = slices.Grow(s.packed[:0], int(s.chunk))[:used*s.v.cluster]
		data = s.packed
	}

	for done := 0; done < len(data); {
		n, err := s.raw(data[done:], first*s.v.cluster+int64(done))
		if err != nil {
			return err
		}

		done += n
	}

	if used == clusters {
		return nil
	}

	// Windows leaves out zeros at the end. It needs room for a whole unit, even
	// if the file ends before that.
	whole := make([]byte, s.chunk)

	got, err := decompress(formatLZNT1, whole, data)
	if err != nil {
		return err
	}

	clear(whole[got:])
	copy(out, whole)

	return nil
}

// Open returns the contents of a file that is not a link.
func (f *File) Open() (_ *Stream, err error) {
	defer guard(&err)

	reparse, tag, err := f.reparse()
	if err != nil {
		return nil, err
	}

	s, err := f.stream(typeData, "")
	if errors.Is(err, os.ErrNotExist) {
		return nil, damaged("file %d has no contents", f.number)
	}

	if err != nil {
		return nil, err
	}

	if s.encrypted {
		return nil, ErrEncrypted
	}

	switch {
	case tag == 0:
		return s, nil
	case tag&tagCloudMask == tagCloud:
		// What OneDrive has not downloaded is a hole.
		if s.filled < s.size || slices.ContainsFunc(s.runs, func(r run) bool { return r.cluster == hole }) {
			return nil, ErrOnline
		}

		return s, nil
	case tag == tagWOF:
		return f.openWOF(reparse[8:], s.size)
	default:
		return nil, fmt.Errorf("%w (type %#x)", ErrUnsupported, tag)
	}
}

// OpenStream returns the contents of an alternate data stream.
func (f *File) OpenStream(name string) (_ *Stream, err error) {
	defer guard(&err)

	s, err := f.stream(typeData, name)
	if err == nil && s.encrypted {
		return nil, ErrEncrypted
	}

	return s, err
}

// IsLink reports whether the file is a link that can be restored as such.
func (f *File) IsLink() (_ bool, err error) {
	defer guard(&err)

	_, tag, err := f.reparse()

	return ntfs.IsLink(tag), err
}

// openWOF opens a file whose contents Windows keeps, compressed in chunks, in a
// stream. It starts with the positions of all chunks but the first.
func (f *File) openWOF(info []byte, size int64) (*Stream, error) {
	const (
		version      = 1
		providerFile = 2
		lzxFormat    = 1
	)

	if le.Uint32(info) != version || le.Uint32(info[4:]) != providerFile || le.Uint32(info[8:]) != version {
		return nil, ErrUnsupported
	}

	format := le.Uint32(info[12:])

	chunk, ok := map[uint32]int64{0: 4 << 10, lzxFormat: 32 << 10, 2: 8 << 10, 3: 16 << 10}[format]
	if !ok {
		return nil, ErrUnsupported
	}

	packed, err := f.stream(typeData, wofStream)
	if err != nil {
		return nil, damaged("file %d has lost its compressed contents: %v", f.number, err)
	}

	if packed.encrypted {
		return nil, ErrEncrypted
	}

	width := int64(4)
	if size >= 1<<32 {
		width = 8
	}

	chunks := (size + chunk - 1) / chunk
	table := max(0, chunks-1) * width

	// position returns where a chunk starts.
	position := func(n int64) (int64, error) {
		switch n {
		case 0:
			return table, nil
		case chunks:
			return packed.size, nil
		}

		b := make([]byte, 8)
		if err := readFull(packed, b[:width], (n-1)*width); err != nil {
			return 0, err
		}

		return table + int64(le.Uint64(b)), nil
	}

	s := &Stream{v: f.v, size: size, filled: size, chunk: chunk, at: -1}
	s.decompress = func(n int64, out []byte) error {
		from, err := position(n)
		if err != nil {
			return err
		}

		to, err := position(n + 1)
		if err != nil {
			return err
		}

		if from < table || to <= from || to-from > int64(len(out)) || to > packed.size {
			return errDecompress
		}

		if to-from == int64(len(out)) { // did not get smaller
			return readFull(packed, out, from)
		}

		in := make([]byte, to-from)
		if err := readFull(packed, in, from); err != nil {
			return err
		}

		if format != lzxFormat {
			got, err := decompress(formatXpressHuff, out, in)
			if err == nil && got != len(out) {
				err = fmt.Errorf("%w ends early", errDecompress)
			}

			return err
		}

		r, err := lzx.NewReader(bytes.NewReader(in), len(out))
		if err != nil {
			return fmt.Errorf("%w: %w", errDecompress, err)
		}
		defer r.Close() //nolint:errcheck

		if _, err := io.ReadFull(r, out); err != nil {
			return fmt.Errorf("%w: %w", errDecompress, err)
		}

		return nil
	}

	return s, nil
}
