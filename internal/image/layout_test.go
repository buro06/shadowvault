package image

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"strings"
	"testing"
)

// memory is a disk; it is its own io.WriterAt.
type memory []byte

func (m memory) WriteAt(b []byte, at int64) (int, error) {
	if at+int64(len(b)) > int64(len(m)) {
		return 0, io.ErrShortWrite
	}

	return copy(m[at:], b), nil
}

const testSize = 200 << 20

// gptDisk returns a disk with an EFI partition and one other.
func gptDisk(sector int) memory {
	le := binary.LittleEndian
	d := make(memory, testSize)
	last := uint64(testSize/sector - 1)
	entrySectors := uint64(16384 / sector)

	d[510], d[511] = 0x55, 0xAA
	d[446+4] = 0xEE
	le.PutUint32(d[446+8:], 1)
	le.PutUint32(d[446+12:], uint32(last))

	entries := make([]byte, 16384)
	efi := []byte{0x28, 0x73, 0x2a, 0xc1, 0x1f, 0xf8, 0xd2, 0x11, 0xba, 0x4b, 0x00, 0xa0, 0xc9, 0x3e, 0xc9, 0x3b}
	entry := func(i int, kind []byte, from, to int64) {
		copy(entries[i*128:], kind)
		le.PutUint64(entries[i*128+32:], uint64(from/int64(sector)))
		le.PutUint64(entries[i*128+40:], uint64(to/int64(sector)-1))
		entries[i*128+56] = 'x'
	}
	entry(1, efi, 1<<20, 3<<20) // out of order on purpose
	entry(0, bytes.Repeat([]byte{7}, 16), 3<<20, 180<<20)

	header := func(at, other, table uint64) {
		h := d[at*uint64(sector):]
		copy(h, "EFI PART")
		le.PutUint32(h[8:], 0x10000)
		le.PutUint32(h[12:], 92)
		le.PutUint64(h[24:], at)
		le.PutUint64(h[32:], other)
		le.PutUint64(h[40:], 2+entrySectors)
		le.PutUint64(h[48:], last-entrySectors-1)
		le.PutUint64(h[72:], table)
		le.PutUint32(h[80:], 128)
		le.PutUint32(h[84:], 128)
		le.PutUint32(h[88:], crc32.ChecksumIEEE(entries))
		le.PutUint32(h[16:], checksum(h[:92]))
		copy(d[table*uint64(sector):], entries)
	}
	header(1, last, 2)
	header(last, 1, last-entrySectors)

	for i := range d[1<<20 : 180<<20] {
		d[1<<20+i] = byte(i >> 12)
	}

	return d
}

// imaged returns the disk's layout, with every segment in use, and its contents.
func imaged(t *testing.T, d memory, sector int) (*Layout, Opener) {
	t.Helper()

	l, err := parseLayout(bytes.NewReader(d), int64(len(d)), sector)
	if err != nil {
		t.Fatal(err)
	}

	for i := range l.Partitions {
		p := &l.Partitions[i]
		for s := 0; int64(s)*SegmentSize < p.Size; s++ {
			p.Segments = append(p.Segments, s)
		}
	}

	return l, func(_ context.Context, p, s int) (io.ReadCloser, error) {
		from := l.Partitions[p].Offset + int64(s)*SegmentSize
		return io.NopCloser(bytes.NewReader(d[from : from+l.Partitions[p].SegmentLen(s)])), nil
	}
}

func ignore(int64) {}

func TestRestoreGPT(t *testing.T) {
	for _, sector := range []int{512, 4096} {
		d := gptDisk(sector)
		l, open := imaged(t, d, sector)

		if len(l.Partitions) != 2 || !l.Partitions[0].Boot || l.Partitions[0].Name != "x" || l.Partitions[1].Offset != 3<<20 || l.Partitions[1].Size != 177<<20 {
			t.Fatalf("partitions: %+v", l.Partitions)
		}

		// On a disk of the same size the result is identical, backup table included.
		same := make(memory, testSize)
		if err := l.Restore(t.Context(), same, testSize, true, open, ignore); err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(same, d) {
			t.Error("the restored disk differs")
		}

		// A larger one, with old contents, gets a valid table of its own.
		larger := memory(bytes.Repeat([]byte{0xFF}, testSize+10<<20))
		if err := l.Restore(t.Context(), larger, int64(len(larger)), false, open, ignore); err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(larger[1<<20:180<<20], d[1<<20:180<<20]) {
			t.Error("the contents differ on a larger disk")
		}

		again, err := parseLayout(bytes.NewReader(larger), int64(len(larger)), sector)
		if err != nil || len(again.Partitions) != 2 {
			t.Fatalf("the larger disk: %v", err)
		}

		le := binary.LittleEndian
		h, last := larger[sector:], len(larger)/sector-1
		b := larger[last*sector:]

		if le.Uint64(h[32:]) != uint64(last) || !bytes.HasPrefix(b, []byte("EFI PART")) || checksum(b[:92]) != le.Uint32(b[16:]) ||
			le.Uint64(b[24:]) != uint64(last) || crc32.ChecksumIEEE(larger[le.Uint64(b[72:])*uint64(sector):][:16384]) != le.Uint32(b[88:]) {
			t.Error("the backup table of the larger disk is wrong")
		}

		if err := l.Restore(t.Context(), larger, 180<<20, true, open, ignore); err == nil || !strings.Contains(err.Error(), "too small") {
			t.Errorf("a disk without room for the backup table: %v", err)
		}
	}
}

func TestRestoreMBR(t *testing.T) {
	d := make(memory, testSize)
	copy(d, "boot code")
	copy(d[600:], "more boot code")
	d[510], d[511] = 0x55, 0xAA
	e := d[446:]
	e[0], e[4] = 0x80, 7
	binary.LittleEndian.PutUint32(e[8:], 2048)
	binary.LittleEndian.PutUint32(e[12:], 100<<11)
	copy(d[1<<20:], "data")

	l, open := imaged(t, d, 512)
	if len(l.Partitions) != 1 || !l.Partitions[0].Boot || l.Partitions[0].Size != 100<<20 {
		t.Fatalf("%+v", l.Partitions)
	}

	got := make(memory, testSize)
	if err := l.Restore(t.Context(), got, testSize, true, open, ignore); err != nil || !bytes.Equal(got, d) {
		t.Errorf("the restored disk differs (%v)", err)
	}
}

// An unfinished restore must not look like a disk that could be started from.
func TestInterruptedRestoreHasNoPartitionTable(t *testing.T) {
	d := gptDisk(512)
	l, open := imaged(t, d, 512)
	broken := errors.New("connection lost")

	for name, bad := range map[string]Opener{
		"error": func(ctx context.Context, p, s int) (io.ReadCloser, error) {
			if p == 1 && s == 2 {
				return nil, broken
			}

			return open(ctx, p, s)
		},
		"short": func(ctx context.Context, p, s int) (io.ReadCloser, error) {
			r, err := open(ctx, p, s)
			return io.NopCloser(io.LimitReader(r, 1<<20)), err
		},
		"long": func(ctx context.Context, p, s int) (io.ReadCloser, error) {
			r, err := open(ctx, p, s)
			return io.NopCloser(io.MultiReader(r, strings.NewReader("x"))), err
		},
	} {
		got := make(memory, testSize)
		if err := l.Restore(t.Context(), got, testSize, true, bad, ignore); err == nil {
			t.Errorf("%s: no error", name)
		}

		if !allZero(got[:1<<20]) || !allZero(got[testSize-1<<20:]) {
			t.Errorf("%s: a partition table was written", name)
		}
	}
}

func TestDamagedTables(t *testing.T) {
	for name, damage := range map[string]func(memory){
		"header":       func(d memory) { d[512+40]++ },
		"entries":      func(d memory) { d[1024+40]++ },
		"no signature": func(d memory) { d[510] = 0 },
	} {
		d := gptDisk(512)
		damage(d)

		if _, err := parseLayout(bytes.NewReader(d), testSize, 512); err == nil {
			t.Errorf("%s: no error", name)
		}
	}

	// What comes back from a repository decides where data is written.
	l, _ := imaged(t, gptDisk(512), 512)
	l.Partitions[1].Segments = append(l.Partitions[1].Segments, 3)

	if err := l.Validate(); err == nil {
		t.Error("a segment outside its partition was accepted")
	}

	l, _ = imaged(t, gptDisk(512), 512)
	l.Partitions[1].Offset += 512

	if err := l.Validate(); err == nil {
		t.Error("a partition that is not in the table was accepted")
	}
}
